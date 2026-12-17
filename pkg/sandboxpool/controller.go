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

package sandboxpool

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
)

// Reconciler reconciles the singleton SandboxPool and splits its
// resource budget into per-node SandboxNode objects (Day 1).
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// Reconcile processes the singleton SandboxPool and allocates budget to eligible physical nodes.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	pool := &runtimev1alpha1.SandboxPool{}
	if err := r.Get(ctx, req.NamespacedName, pool); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !pool.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	if pool.Name != runtimev1alpha1.DefaultSandboxPoolName {
		msg := fmt.Sprintf("unsupported SandboxPool name %q: only %q is allowed", pool.Name, runtimev1alpha1.DefaultSandboxPoolName)
		if err := r.setPoolCondition(ctx, pool, metav1.ConditionFalse, ReasonInvalidName, msg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	cfg, err := validatePoolSpec(&pool.Spec)
	if err != nil {
		if statusErr := r.setPoolCondition(ctx, pool, metav1.ConditionFalse, ReasonInvalidSpec, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, nil
	}

	// Resume any in-flight allocation before making new allocation decisions.
	if pool.Status.PendingAllocation != nil {
		if err := r.reconcilePendingAllocation(ctx, pool); err != nil {
			logger.Error(err, "failed to reconcile pending allocation")
			return ctrl.Result{}, err
		}
	}

	// Clean up SandboxNodes whose physical Node was deleted, replaced, or no longer matches spec.nodeSelector,
	// and reconcile allocatedResources before making new allocations.
	if err := r.reclaimStaleSandboxNodes(ctx, pool); err != nil {
		logger.Error(err, "failed to reclaim stale SandboxNodes")
		return ctrl.Result{}, err
	}

	if err := r.allocateToEligibleNodes(ctx, pool, cfg); err != nil {
		logger.Error(err, "failed to allocate budget to nodes")
		return ctrl.Result{}, err
	}

	if err := r.setPoolCondition(ctx, pool, metav1.ConditionTrue, ReasonReconciled, "sandbox pool reconciled"); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) reconcilePendingAllocation(ctx context.Context, pool *runtimev1alpha1.SandboxPool) error {
	pending := pool.Status.PendingAllocation.DeepCopy()

	existing := &runtimev1alpha1.SandboxNode{}
	err := r.Get(ctx, types.NamespacedName{Name: pending.SandboxNodeName}, existing)
	if err == nil {
		if existing.Spec.NodeRef.UID == pending.NodeRef.UID {
			// SandboxNode was already created before a restart; clear the pending record.
			pool.Status.PendingAllocation = nil
			return r.Status().Update(ctx, pool)
		}
		// Existing SandboxNode belongs to a different physical Node UID; roll back booked budget.
		return r.rollbackPendingAllocation(ctx, pool)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: pending.NodeRef.Name}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return r.rollbackPendingAllocation(ctx, pool)
		}
		return err
	}
	if node.UID != pending.NodeRef.UID || !node.DeletionTimestamp.IsZero() {
		return r.rollbackPendingAllocation(ctx, pool)
	}

	if err := r.createSandboxNode(ctx, pool, pending); err != nil {
		return err
	}

	pool.Status.PendingAllocation = nil
	return r.Status().Update(ctx, pool)
}

func (r *Reconciler) rollbackPendingAllocation(ctx context.Context, pool *runtimev1alpha1.SandboxPool) error {
	pending := pool.Status.PendingAllocation
	pool.Status.AllocatedResources = subResourcesNonNegative(pool.Status.AllocatedResources, pending.Resources)
	pool.Status.PendingAllocation = nil
	return r.Status().Update(ctx, pool)
}

func (r *Reconciler) reclaimStaleSandboxNodes(ctx context.Context, pool *runtimev1alpha1.SandboxPool) error {
	selector := labels.Everything()
	if pool.Spec.NodeSelector != nil {
		var err error
		selector, err = metav1.LabelSelectorAsSelector(pool.Spec.NodeSelector)
		if err != nil {
			return fmt.Errorf("invalid spec.nodeSelector: %w", err)
		}
	}

	snList := &runtimev1alpha1.SandboxNodeList{}
	if err := r.List(ctx, snList); err != nil {
		return fmt.Errorf("failed to list SandboxNodes: %w", err)
	}

	logger := log.FromContext(ctx)
	var activeCPU, activeMem int64

	for i := range snList.Items {
		sn := &snList.Items[i]
		stale, reason, err := r.isSandboxNodeStale(ctx, sn, selector)
		if err != nil {
			return err
		}
		if stale {
			if sn.DeletionTimestamp.IsZero() {
				logger.Info("Deleting stale SandboxNode to reclaim budget", "sandboxNode", sn.Name, "reason", reason)
				if err := r.Delete(ctx, sn); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("failed to delete stale SandboxNode %s: %w", sn.Name, err)
				}
			}
			// Only release the budget once the SandboxNode is actually gone (no remaining finalizers).
			if len(sn.Finalizers) > 0 {
				snCPU, snMem := cpuAndMemValues(sn.Spec.Resources)
				activeCPU += snCPU
				activeMem += snMem
			}
			continue
		}

		snCPU, snMem := cpuAndMemValues(sn.Spec.Resources)
		activeCPU += snCPU
		activeMem += snMem
	}

	curCPU, curMem := cpuAndMemValues(pool.Status.AllocatedResources)
	if curCPU != activeCPU || curMem != activeMem {
		pool.Status.AllocatedResources = resourceListFromMilliAndBytes(activeCPU, activeMem)
		if err := r.Status().Update(ctx, pool); err != nil {
			return fmt.Errorf("failed to update allocatedResources after reclamation: %w", err)
		}
	}
	return nil
}

func (r *Reconciler) isSandboxNodeStale(
	ctx context.Context,
	sn *runtimev1alpha1.SandboxNode,
	selector labels.Selector,
) (bool, string, error) {
	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: sn.Spec.NodeRef.Name}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return true, "physical node not found", nil
		}
		return false, "", fmt.Errorf("failed to get physical Node %s: %w", sn.Spec.NodeRef.Name, err)
	}
	if !node.DeletionTimestamp.IsZero() {
		return true, "physical node is terminating", nil
	}
	if node.UID != sn.Spec.NodeRef.UID {
		return true, "physical node UID mismatch", nil
	}
	if !selector.Matches(labels.Set(node.Labels)) {
		return true, "physical node no longer matches spec.nodeSelector", nil
	}
	return false, "", nil
}

func (r *Reconciler) allocateToEligibleNodes(
	ctx context.Context,
	pool *runtimev1alpha1.SandboxPool,
	cfg *validatedPoolConfig,
) error {
	allocCPU, allocMem := cpuAndMemValues(pool.Status.AllocatedResources)
	remCPU := max(0, cfg.totalCPU-allocCPU)
	remMem := max(0, cfg.totalMem-allocMem)
	if remCPU < cfg.minNodeCPU || remMem < cfg.minNodeMem {
		return nil
	}

	candidates, err := r.listEligibleNodes(ctx, pool)
	if err != nil {
		return err
	}

	for i := range candidates {
		if remCPU < cfg.minNodeCPU || remMem < cfg.minNodeMem {
			break
		}

		node := &candidates[i]
		usedCPU, usedMem, err := r.sumBoundPodRequests(ctx, node.Name)
		if err != nil {
			return err
		}

		alloc, ok := calculateNodeAllocation(node.Status.Allocatable, usedCPU, usedMem, remCPU, remMem, cfg)
		if !ok {
			continue
		}

		if err := r.commitAndCreateSandboxNode(ctx, pool, node, alloc); err != nil {
			return err
		}

		deltaCPU, deltaMem := cpuAndMemValues(alloc)
		remCPU = max(0, remCPU-deltaCPU)
		remMem = max(0, remMem-deltaMem)
	}
	return nil
}

func (r *Reconciler) commitAndCreateSandboxNode(
	ctx context.Context,
	pool *runtimev1alpha1.SandboxPool,
	node *corev1.Node,
	alloc corev1.ResourceList,
) error {
	pending := &runtimev1alpha1.PendingAllocation{
		NodeRef: runtimev1alpha1.NodeRef{
			Name: node.Name,
			UID:  node.UID,
		},
		SandboxNodeName: node.Name,
		Resources:       alloc.DeepCopy(),
	}

	// Step 1: persist budget deduction and pending allocation atomically in SandboxPool.status.
	pool.Status.AllocatedResources = addResources(pool.Status.AllocatedResources, alloc)
	pool.Status.PendingAllocation = pending
	if err := r.Status().Update(ctx, pool); err != nil {
		return fmt.Errorf("failed to book budget for node %s: %w", node.Name, err)
	}

	// Step 2: create the SandboxNode with deterministic name.
	if err := r.createSandboxNode(ctx, pool, pending); err != nil {
		return err
	}

	// Step 3: clear pending allocation once creation is confirmed.
	pool.Status.PendingAllocation = nil
	if err := r.Status().Update(ctx, pool); err != nil {
		return fmt.Errorf("failed to clear pending allocation for node %s: %w", node.Name, err)
	}
	return nil
}

func (r *Reconciler) createSandboxNode(
	ctx context.Context,
	pool *runtimev1alpha1.SandboxPool,
	pending *runtimev1alpha1.PendingAllocation,
) error {
	sn := &runtimev1alpha1.SandboxNode{
		ObjectMeta: metav1.ObjectMeta{
			Name: pending.SandboxNodeName,
		},
		Spec: runtimev1alpha1.SandboxNodeSpec{
			NodeRef:   pending.NodeRef,
			Resources: pending.Resources.DeepCopy(),
		},
	}
	if r.Scheme != nil {
		if err := controllerutil.SetControllerReference(pool, sn, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference on SandboxNode %s: %w", sn.Name, err)
		}
	}

	err := r.Create(ctx, sn)
	if err == nil {
		return nil
	}
	if apierrors.IsAlreadyExists(err) {
		existing := &runtimev1alpha1.SandboxNode{}
		if getErr := r.Get(ctx, types.NamespacedName{Name: sn.Name}, existing); getErr != nil {
			return fmt.Errorf("failed to fetch existing SandboxNode %s: %w", sn.Name, getErr)
		}
		if existing.Spec.NodeRef.UID == pending.NodeRef.UID {
			return nil
		}
		return fmt.Errorf("SandboxNode %s already exists for a different node UID %s", sn.Name, existing.Spec.NodeRef.UID)
	}
	return fmt.Errorf("failed to create SandboxNode %s: %w", sn.Name, err)
}

func (r *Reconciler) listEligibleNodes(ctx context.Context, pool *runtimev1alpha1.SandboxPool) ([]corev1.Node, error) {
	selector := labels.Everything()
	if pool.Spec.NodeSelector != nil {
		var err error
		selector, err = metav1.LabelSelectorAsSelector(pool.Spec.NodeSelector)
		if err != nil {
			return nil, fmt.Errorf("invalid spec.nodeSelector: %w", err)
		}
	}

	existingSNList := &runtimev1alpha1.SandboxNodeList{}
	if err := r.List(ctx, existingSNList); err != nil {
		return nil, fmt.Errorf("failed to list SandboxNodes: %w", err)
	}
	allocatedNodes := make(map[string]struct{}, len(existingSNList.Items))
	for i := range existingSNList.Items {
		allocatedNodes[existingSNList.Items[i].Spec.NodeRef.Name] = struct{}{}
	}

	nodeList := &corev1.NodeList{}
	if err := r.List(ctx, nodeList); err != nil {
		return nil, fmt.Errorf("failed to list physical Nodes: %w", err)
	}

	candidates := make([]corev1.Node, 0, len(nodeList.Items))
	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		if _, exists := allocatedNodes[node.Name]; exists {
			continue
		}
		if !node.DeletionTimestamp.IsZero() || node.Spec.Unschedulable || !isNodeReady(node) {
			continue
		}
		if !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		candidates = append(candidates, *node)
	}

	slices.SortFunc(candidates, func(a, b corev1.Node) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return candidates, nil
}

func (r *Reconciler) sumBoundPodRequests(ctx context.Context, nodeName string) (int64, int64, error) {
	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, client.MatchingFields{PodNodeNameField: nodeName}); err != nil {
		return 0, 0, fmt.Errorf("failed to list pods on node %s: %w", nodeName, err)
	}

	var totalCPU, totalMem int64
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.Spec.NodeName != nodeName {
			continue
		}
		cpuMilli, memBytes := effectivePodRequests(pod)
		totalCPU += cpuMilli
		totalMem += memBytes
	}
	return totalCPU, totalMem, nil
}

func (r *Reconciler) setPoolCondition(
	ctx context.Context,
	pool *runtimev1alpha1.SandboxPool,
	status metav1.ConditionStatus,
	reason, message string,
) error {
	pool.Status.ObservedGeneration = pool.Generation
	if pool.Status.AllocatedResources == nil {
		pool.Status.AllocatedResources = resourceListFromMilliAndBytes(0, 0)
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             status,
		ObservedGeneration: pool.Generation,
		Reason:             reason,
		Message:            message,
	})
	return r.Status().Update(ctx, pool)
}

// SetupWithManager registers the Pod nodeName field index and sets up the SandboxPool controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, PodNodeNameField, func(obj client.Object) []string {
		pod, ok := obj.(*corev1.Pod)
		if !ok || pod.Spec.NodeName == "" {
			return nil
		}
		return []string{pod.Spec.NodeName}
	}); err != nil {
		return fmt.Errorf("failed to index Pod by %s: %w", PodNodeNameField, err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&runtimev1alpha1.SandboxPool{}).
		Owns(&runtimev1alpha1.SandboxNode{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.enqueueDefaultPoolForNode), builder.WithPredicates(nodeEligibilityPredicate())).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

func (r *Reconciler) enqueueDefaultPoolForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}

	pool := &runtimev1alpha1.SandboxPool{}
	if err := r.Get(ctx, types.NamespacedName{Name: runtimev1alpha1.DefaultSandboxPoolName}, pool); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		log.FromContext(ctx).Error(err, "failed to get default SandboxPool while handling Node event; enqueuing anyway", "node", node.Name)
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: runtimev1alpha1.DefaultSandboxPoolName},
		}}
	}

	if !pool.DeletionTimestamp.IsZero() {
		return nil
	}

	// Always enqueue if this node has an in-flight pending allocation so it can be resumed or rolled back.
	if pool.Status.PendingAllocation != nil && pool.Status.PendingAllocation.NodeRef.Name == node.Name {
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: runtimev1alpha1.DefaultSandboxPoolName},
		}}
	}

	// Always enqueue if a SandboxNode exists for this node so deletion or label changes trigger reclamation.
	existingSN := &runtimev1alpha1.SandboxNode{}
	if err := r.Get(ctx, types.NamespacedName{Name: node.Name}, existingSN); err == nil {
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: runtimev1alpha1.DefaultSandboxPoolName},
		}}
	} else if !apierrors.IsNotFound(err) {
		log.FromContext(ctx).Error(err, "failed to get SandboxNode while handling Node event; enqueuing anyway", "node", node.Name)
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: runtimev1alpha1.DefaultSandboxPoolName},
		}}
	}

	if pool.Spec.NodeSelector != nil {
		selector, err := metav1.LabelSelectorAsSelector(pool.Spec.NodeSelector)
		if err != nil {
			log.FromContext(ctx).Error(err, "invalid SandboxPool spec.nodeSelector while handling Node event", "node", node.Name)
			return nil
		}
		if !selector.Matches(labels.Set(node.Labels)) {
			return nil
		}
	}

	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: runtimev1alpha1.DefaultSandboxPoolName},
	}}
}

// nodeEligibilityPredicate triggers SandboxPool reconciliation when a Node joins or
// changes in a way that affects allocation eligibility (labels, Ready, uncordon, allocatable),
// while filtering out routine kubelet heartbeat status updates.
func nodeEligibilityPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(_ event.CreateEvent) bool { return true },
		DeleteFunc: func(_ event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, okOld := e.ObjectOld.(*corev1.Node)
			newNode, okNew := e.ObjectNew.(*corev1.Node)
			if !okOld || !okNew {
				return false
			}
			if !maps.Equal(oldNode.Labels, newNode.Labels) {
				return true
			}
			if oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable {
				return true
			}
			if isNodeReady(oldNode) != isNodeReady(newNode) {
				return true
			}
			if oldNode.DeletionTimestamp.IsZero() != newNode.DeletionTimestamp.IsZero() {
				return true
			}
			oldCPU, oldMem := cpuAndMemValues(oldNode.Status.Allocatable)
			newCPU, newMem := cpuAndMemValues(newNode.Status.Allocatable)
			return oldCPU != newCPU || oldMem != newMem
		},
		GenericFunc: func(_ event.GenericEvent) bool { return false },
	}
}
