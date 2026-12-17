/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sandboxmanager

import (
	"context"
	"fmt"
	"net"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
)

const (
	// DefaultHeartbeatInterval is the periodic interval for refreshing SandboxNode.status.lastReportedAt.
	DefaultHeartbeatInterval = 10 * time.Second

	// ConditionTypeReady indicates whether this SandboxNode's placeholder reservation is accounted and ready.
	ConditionTypeReady = "Ready"

	// ReasonPlaceholderAccounted indicates the Mirror Pod is bound to this node with matching requests.
	ReasonPlaceholderAccounted = "PlaceholderAccounted"
	// ReasonPlaceholderPending indicates the Mirror Pod has not yet been observed in the API server.
	ReasonPlaceholderPending = "PlaceholderPending"
	// ReasonPlaceholderMismatch indicates the Mirror Pod exists but its node or requests do not match spec.resources.
	ReasonPlaceholderMismatch = "PlaceholderMismatch"
	// ReasonInvalidSpec indicates SandboxNode.spec.resources is invalid.
	ReasonInvalidSpec = "InvalidSpec"
)

// CommittedResourcesProvider samples the local sandbox ledger for resources committed to sandboxes.
type CommittedResourcesProvider interface {
	GetCommittedResources(ctx context.Context) corev1.ResourceList
}

// AllocatableUpdater receives updates to the local SandboxNode's effective allocatable quota and node IP.
type AllocatableUpdater interface {
	SetAllocatable(cpuMilli, memBytes int64, ready bool)
	SetNodeIP(nodeIP string)
}

// ZeroCommittedResourcesProvider is a placeholder implementation that always reports 0 CPU and 0 memory committed.
type ZeroCommittedResourcesProvider struct{}

// GetCommittedResources returns zero CPU and memory usage.
func (ZeroCommittedResourcesProvider) GetCommittedResources(_ context.Context) corev1.ResourceList {
	return zeroResourceList()
}

// Reconciler reconciles the local node's SandboxNode, manages its placeholder static Pod manifest,
// verifies Mirror Pod accounting, and periodically refreshes SandboxNode.status.
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// NodeName is the name of the physical Kubernetes Node this sandbox-manager runs on.
	NodeName string

	// Placeholder configures the static placeholder Pod manifest and Mirror Pod naming.
	Placeholder PlaceholderConfig

	// HeartbeatInterval controls how often SandboxNode.status.lastReportedAt is refreshed.
	// Defaults to DefaultHeartbeatInterval (10s).
	HeartbeatInterval time.Duration

	// CommittedProvider samples local committed sandbox resources.
	// Defaults to ZeroCommittedResourcesProvider.
	CommittedProvider CommittedResourcesProvider

	// AllocatableUpdater receives the local node's effective allocatable quota and node IP on each reconcile.
	AllocatableUpdater AllocatableUpdater
}

func (r *Reconciler) notifyAllocatable(cpuMilli, memBytes int64, ready bool) {
	if r.AllocatableUpdater != nil {
		r.AllocatableUpdater.SetAllocatable(cpuMilli, memBytes, ready)
	}
}

func (r *Reconciler) notifyNodeIP(nodeIP string) {
	if r.AllocatableUpdater != nil && nodeIP != "" {
		r.AllocatableUpdater.SetNodeIP(nodeIP)
	}
}

func (r *Reconciler) heartbeatInterval() time.Duration {
	if r.HeartbeatInterval <= 0 {
		return DefaultHeartbeatInterval
	}
	return r.HeartbeatInterval
}

func (r *Reconciler) committedResources(ctx context.Context) corev1.ResourceList {
	if r.CommittedProvider == nil {
		return zeroResourceList()
	}
	rl := r.CommittedProvider.GetCommittedResources(ctx)
	if len(rl) == 0 {
		return zeroResourceList()
	}
	return rl.DeepCopy()
}

func (r *Reconciler) placeholderConfig() PlaceholderConfig {
	cfg := r.Placeholder
	cfg.applyDefaults()
	return cfg
}

// Reconcile synchronizes the local placeholder static Pod and SandboxNode status for r.NodeName.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != r.NodeName {
		return ctrl.Result{}, nil
	}

	cfg := r.placeholderConfig()

	sn := &runtimev1alpha1.SandboxNode{}
	if err := r.Get(ctx, types.NamespacedName{Name: r.NodeName}, sn); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.cleanupLocalManifest(ctx, cfg, "SandboxNode was deleted")
		}
		return ctrl.Result{}, err
	}

	if !sn.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.cleanupLocalManifest(ctx, cfg, "SandboxNode is terminating")
	}

	nodeUID, nodeIP, owned, err := r.verifyNodeOwnership(ctx, cfg, sn)
	if err != nil || !owned {
		return ctrl.Result{}, err
	}

	if err := r.reconcilePlaceholder(ctx, cfg, sn, nodeUID, nodeIP); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: r.heartbeatInterval()}, nil
}

func (r *Reconciler) cleanupLocalManifest(ctx context.Context, cfg PlaceholderConfig, reason string) error {
	r.notifyAllocatable(0, 0, false)
	removed, err := RemoveManifest(cfg)
	if err != nil {
		return err
	}
	if removed {
		log.FromContext(ctx).Info("Removed placeholder static pod manifest", "reason", reason, "path", cfg.ManifestPath())
	}
	return nil
}

func (r *Reconciler) verifyNodeOwnership(
	ctx context.Context,
	cfg PlaceholderConfig,
	sn *runtimev1alpha1.SandboxNode,
) (types.UID, string, bool, error) {
	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: r.NodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", false, r.cleanupLocalManifest(ctx, cfg, "local Node not found")
		}
		return "", "", false, fmt.Errorf("failed to get local Node %s: %w", r.NodeName, err)
	}

	if sn.Spec.NodeRef.Name != r.NodeName || sn.Spec.NodeRef.UID != node.UID {
		log.FromContext(ctx).Info("SandboxNode nodeRef does not match local Node UID; cleaning up local manifest",
			"sandboxNode", sn.Name,
			"specNodeRefName", sn.Spec.NodeRef.Name,
			"specNodeRefUID", sn.Spec.NodeRef.UID,
			"localNodeUID", node.UID,
		)
		return "", "", false, r.cleanupLocalManifest(ctx, cfg, "nodeRef UID mismatch")
	}
	return node.UID, extractNodeIP(node), true, nil
}

func extractNodeIP(node *corev1.Node) string {
	var fallbackInternal, ipv4External, fallbackExternal string
	for _, addr := range node.Status.Addresses {
		if addr.Address == "" {
			continue
		}
		isIPv4 := false
		if ip := net.ParseIP(addr.Address); ip != nil && ip.To4() != nil {
			isIPv4 = true
		}
		switch addr.Type {
		case corev1.NodeInternalIP:
			if isIPv4 {
				return addr.Address
			}
			if fallbackInternal == "" {
				fallbackInternal = addr.Address
			}
		case corev1.NodeExternalIP:
			if isIPv4 && ipv4External == "" {
				ipv4External = addr.Address
			}
			if fallbackExternal == "" {
				fallbackExternal = addr.Address
			}
		}
	}
	if fallbackInternal != "" {
		return fallbackInternal
	}
	if ipv4External != "" {
		return ipv4External
	}
	return fallbackExternal
}

func (r *Reconciler) reconcilePlaceholder(
	ctx context.Context,
	cfg PlaceholderConfig,
	sn *runtimev1alpha1.SandboxNode,
	nodeUID types.UID,
	nodeIP string,
) error {
	cpuMilli, memBytes := cpuAndMemValues(sn.Spec.Resources)
	if cpuMilli <= 0 || memBytes <= 0 {
		return r.updateStatus(ctx, sn, nodeIP, nil, false, ReasonInvalidSpec, "spec.resources must specify positive cpu and memory")
	}

	updated, err := EnsureManifest(cfg, r.NodeName, nodeUID, sn.Spec.Resources)
	if err != nil {
		return err
	}
	if updated {
		log.FromContext(ctx).Info("Wrote placeholder static pod manifest",
			"path", cfg.ManifestPath(),
			"cpu", sn.Spec.Resources.Cpu().String(),
			"memory", sn.Spec.Resources.Memory().String(),
		)
	}

	mirrorPodKey := types.NamespacedName{
		Namespace: cfg.Namespace,
		Name:      cfg.MirrorPodName(r.NodeName),
	}
	mirrorPod := &corev1.Pod{}
	if err := r.Get(ctx, mirrorPodKey, mirrorPod); err != nil {
		if apierrors.IsNotFound(err) {
			return r.updateStatus(
				ctx, sn, nodeIP, nil, false, ReasonPlaceholderPending,
				fmt.Sprintf("waiting for mirror pod %s/%s", mirrorPodKey.Namespace, mirrorPodKey.Name),
			)
		}
		return fmt.Errorf("failed to get mirror pod %s/%s: %w", mirrorPodKey.Namespace, mirrorPodKey.Name, err)
	}

	if !IsMirrorPodAccounted(mirrorPod, r.NodeName, sn.Spec.Resources) {
		return r.updateStatus(
			ctx, sn, nodeIP, mirrorPod, false, ReasonPlaceholderMismatch,
			fmt.Sprintf("mirror pod %s/%s requests or nodeName do not yet match spec.resources", mirrorPod.Namespace, mirrorPod.Name),
		)
	}

	return r.updateStatus(
		ctx, sn, nodeIP, mirrorPod, true, ReasonPlaceholderAccounted,
		"placeholder mirror pod is bound and accounted",
	)
}

func (r *Reconciler) updateStatus(
	ctx context.Context,
	sn *runtimev1alpha1.SandboxNode,
	nodeIP string,
	mirrorPod *corev1.Pod,
	accounted bool,
	reason, message string,
) error {
	now := metav1.Now()
	sn.Status.NodeIP = nodeIP
	r.notifyNodeIP(nodeIP)
	sn.Status.CommittedResources = r.committedResources(ctx)
	sn.Status.LastReportedAt = &now

	if mirrorPod != nil {
		sn.Status.PlaceholderPodRef = &runtimev1alpha1.PlaceholderPodRef{
			Namespace: mirrorPod.Namespace,
			Name:      mirrorPod.Name,
			UID:       mirrorPod.UID,
		}
	} else {
		sn.Status.PlaceholderPodRef = nil
	}

	condStatus := metav1.ConditionFalse
	if accounted {
		condStatus = metav1.ConditionTrue
		sn.Status.Allocatable = corev1.ResourceList{
			corev1.ResourceCPU:    sn.Spec.Resources[corev1.ResourceCPU].DeepCopy(),
			corev1.ResourceMemory: sn.Spec.Resources[corev1.ResourceMemory].DeepCopy(),
		}
		cpuMilli, memBytes := cpuAndMemValues(sn.Status.Allocatable)
		r.notifyAllocatable(cpuMilli, memBytes, true)
	} else {
		r.notifyAllocatable(0, 0, false)
	}

	apimeta.SetStatusCondition(&sn.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             condStatus,
		ObservedGeneration: sn.Generation,
		Reason:             reason,
		Message:            message,
	})

	if err := r.Status().Update(ctx, sn); err != nil {
		return fmt.Errorf("failed to update SandboxNode %s status: %w", sn.Name, err)
	}
	return nil
}

// SetupWithManager registers the sandbox-manager reconciler with the controller-runtime Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.NodeName == "" {
		return fmt.Errorf("NodeName is required")
	}

	cfg := r.placeholderConfig()
	mirrorPodName := cfg.MirrorPodName(r.NodeName)

	snPredicate := predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return e.Object.GetName() == r.NodeName },
		UpdateFunc:  func(e event.UpdateEvent) bool { return e.ObjectNew.GetName() == r.NodeName },
		DeleteFunc:  func(e event.DeleteEvent) bool { return e.Object.GetName() == r.NodeName },
		GenericFunc: func(e event.GenericEvent) bool { return e.Object.GetName() == r.NodeName },
	}

	podPredicate := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return e.Object.GetNamespace() == cfg.Namespace && e.Object.GetName() == mirrorPodName
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectNew.GetNamespace() == cfg.Namespace && e.ObjectNew.GetName() == mirrorPodName
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object.GetNamespace() == cfg.Namespace && e.Object.GetName() == mirrorPodName
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return e.Object.GetNamespace() == cfg.Namespace && e.Object.GetName() == mirrorPodName
		},
	}

	mapToLocalSandboxNode := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: r.NodeName}}}
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&runtimev1alpha1.SandboxNode{}, builder.WithPredicates(snPredicate)).
		Watches(&corev1.Pod{}, mapToLocalSandboxNode, builder.WithPredicates(podPredicate)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
