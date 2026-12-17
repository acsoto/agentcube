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

package workloadmanager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"strconv"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

const (
	defaultSandboxProxyPort = 10443
	vmCreationDeadline      = 2 * time.Minute
	vmDeleteRetryBackoff    = 30 * time.Second
	defaultVMPoolCPUs       = 1.0
	defaultVMPoolMemory     = "512Mi"
)

var (
	errNoAvailableSandboxNode = errors.New("no available sandbox node with sufficient capacity")
)

type vmPoolSandboxSpec struct {
	image       string
	cpus        float64
	memory      string
	reqCPU      resource.Quantity
	reqMem      resource.Quantity
	ttl         time.Duration
	maxDuration time.Duration
	idleTimeout time.Duration
}

type vmCreateOptions struct {
	TemplateID           string
	OwnerID              string
	RequestedTTL         time.Duration
	RequestedIdleTimeout time.Duration
	EnvVars              map[string]string
	Metadata             map[string]string
	InitEnvd             bool
}

func resolveVMPoolSpec(ci *runtimev1alpha1.CodeInterpreter, requestedTTL, requestedIdleTimeout time.Duration) vmPoolSandboxSpec {
	maxDuration := DefaultSandboxTTL
	if ci.Spec.MaxSessionDuration != nil && ci.Spec.MaxSessionDuration.Duration > 0 {
		maxDuration = ci.Spec.MaxSessionDuration.Duration
	}

	ttl := maxDuration
	if requestedTTL > 0 {
		ttl = min(requestedTTL, maxDuration)
	}

	idleTimeout := DefaultSandboxIdleTimeout
	if ci.Spec.SessionTimeout != nil && ci.Spec.SessionTimeout.Duration > 0 {
		idleTimeout = ci.Spec.SessionTimeout.Duration
	}
	if requestedIdleTimeout > 0 {
		idleTimeout = min(requestedIdleTimeout, maxDuration)
	}

	reqCPU := resource.MustParse("1")
	reqMem := resource.MustParse(defaultVMPoolMemory)
	var image string
	if ci.Spec.Template != nil {
		image = ci.Spec.Template.Image
		res := ci.Spec.Template.Resources
		if q, ok := res.Limits[corev1.ResourceCPU]; ok && !q.IsZero() {
			reqCPU = q.DeepCopy()
		} else if q, ok := res.Requests[corev1.ResourceCPU]; ok && !q.IsZero() {
			reqCPU = q.DeepCopy()
		}
		if q, ok := res.Limits[corev1.ResourceMemory]; ok && !q.IsZero() {
			reqMem = q.DeepCopy()
		} else if q, ok := res.Requests[corev1.ResourceMemory]; ok && !q.IsZero() {
			reqMem = q.DeepCopy()
		}
	}

	cpus := float64(reqCPU.MilliValue()) / 1000.0
	if cpus <= 0 {
		cpus = defaultVMPoolCPUs
	}

	return vmPoolSandboxSpec{
		image:       image,
		cpus:        cpus,
		memory:      reqMem.String(),
		reqCPU:      reqCPU,
		reqMem:      reqMem,
		ttl:         ttl,
		maxDuration: maxDuration,
		idleTimeout: idleTimeout,
	}
}

func (s *Server) sandboxProxyPort() int {
	if s.config != nil && s.config.SandboxProxyPort > 0 {
		return s.config.SandboxProxyPort
	}
	return defaultSandboxProxyPort
}

func (s *Server) sandboxNodeStaleTimeout() time.Duration {
	if s.config != nil && s.config.SandboxNodeStaleTimeout > 0 {
		return s.config.SandboxNodeStaleTimeout
	}
	return defaultSandboxNodeStaleTimeout
}

func (s *Server) defaultNamespace() string {
	if s.config != nil && s.config.DefaultNamespace != "" {
		return s.config.DefaultNamespace
	}
	return "default"
}

func (s *Server) createVMPoolSandbox(ctx context.Context, ci *runtimev1alpha1.CodeInterpreter, opts vmCreateOptions) (*types.SandboxInfo, error) {
	if s.sandboxNodeLister == nil {
		return nil, fmt.Errorf("sandbox node lister is not configured")
	}
	if s.sandboxManagerClient == nil {
		return nil, fmt.Errorf("sandbox-manager client is not configured")
	}

	spec := resolveVMPoolSpec(ci, opts.RequestedTTL, opts.RequestedIdleTimeout)
	now := time.Now().UTC()

	nodes, err := s.sandboxNodeLister.List()
	if err != nil {
		return nil, fmt.Errorf("list sandbox nodes: %w", err)
	}
	candidates := selectCandidateSandboxNodes(nodes, spec.reqCPU, spec.reqMem, s.sandboxNodeStaleTimeout(), now)
	if len(candidates) == 0 {
		return nil, errNoAvailableSandboxNode
	}

	sessionID := uuid.NewString()
	boundNode := candidates[0]

	var metadata map[string]string
	if len(opts.Metadata) > 0 {
		metadata = maps.Clone(opts.Metadata)
	}

	creatingInfo := &types.SandboxInfo{
		Kind:             types.SandboxKind,
		WorkloadKind:     types.CodeInterpreterKind,
		SandboxID:        sessionID,
		SessionID:        sessionID,
		Name:             sessionID,
		SandboxNamespace: ci.Namespace,
		OwnerID:          opts.OwnerID,
		TemplateID:       opts.TemplateID,
		Metadata:         metadata,
		CreatedAt:        now,
		ExpiresAt:        now.Add(vmCreationDeadline),
		MaxExpiresAt:     now.Add(spec.maxDuration),
		IdleTimeout:      metav1.Duration{Duration: spec.idleTimeout},
		Status:           types.SandboxStatusCreating,
		Backend:          types.SandboxBackendVMPool,
		NodeName:         boundNode.Name,
		NodeIP:           boundNode.Status.NodeIP,
		SandboxNodeUID:   string(boundNode.UID),
	}

	if err := s.storeClient.StoreSandbox(ctx, creatingInfo); err != nil {
		return nil, fmt.Errorf("store creating vm sandbox placeholder: %w", err)
	}

	var createResp *SandboxManagerCreateResponse
	for i, candidate := range candidates {
		if i > 0 {
			if err := s.storeClient.RebindCreatingSandbox(
				ctx,
				sessionID,
				boundNode.Name,
				string(boundNode.UID),
				candidate.Name,
				candidate.Status.NodeIP,
				string(candidate.UID),
			); err != nil {
				s.deleteStorePlaceholderDetached(sessionID)
				return nil, fmt.Errorf("rebind creating sandbox %s to node %s: %w", sessionID, candidate.Name, err)
			}
			boundNode = candidate
		}

		resp, err := s.sandboxManagerClient.CreateSandbox(ctx, boundNode.Status.NodeIP, &SandboxManagerCreateRequest{
			SandboxID: sessionID,
			Image:     spec.image,
			CPUs:      spec.cpus,
			Memory:    spec.memory,
		})
		if err == nil {
			createResp = resp
			break
		}

		var smErr *SandboxManagerError
		if errors.As(err, &smErr) {
			if smErr.IsRetryableCandidateError() {
				klog.V(2).Infof("sandbox-manager on node %s rejected sandbox %s with HTTP %d, trying next candidate",
					boundNode.Name, sessionID, smErr.StatusCode)
				continue
			}
			if smErr.IsBadRequest() {
				s.deleteStorePlaceholderDetached(sessionID)
				return nil, smErr
			}
		}

		// Unknown outcome (timeout, network error, 500, or canceled context):
		// never switch to another node; mark deleting and clean up the bound node.
		s.cleanupVMSandboxDetached(&types.SandboxInfo{
			SessionID:      sessionID,
			SandboxID:      sessionID,
			Backend:        types.SandboxBackendVMPool,
			NodeName:       boundNode.Name,
			NodeIP:         boundNode.Status.NodeIP,
			SandboxNodeUID: string(boundNode.UID),
		})
		return nil, err
	}

	if createResp == nil {
		s.deleteStorePlaceholderDetached(sessionID)
		return nil, errNoAvailableSandboxNode
	}

	proxyAddr := net.JoinHostPort(createResp.Entrypoint, strconv.Itoa(s.sandboxProxyPort()))

	var envdAccessToken, envdVersion string
	if opts.InitEnvd {
		if s.envdClient == nil {
			s.cleanupVMSandboxDetached(&types.SandboxInfo{
				SessionID:      sessionID,
				SandboxID:      sessionID,
				Backend:        types.SandboxBackendVMPool,
				NodeName:       boundNode.Name,
				NodeIP:         boundNode.Status.NodeIP,
				SandboxNodeUID: string(boundNode.UID),
			})
			return nil, fmt.Errorf("envd client is not configured")
		}
		token, err := generateEnvdAccessToken()
		if err != nil {
			s.cleanupVMSandboxDetached(&types.SandboxInfo{
				SessionID:      sessionID,
				SandboxID:      sessionID,
				Backend:        types.SandboxBackendVMPool,
				NodeName:       boundNode.Name,
				NodeIP:         boundNode.Status.NodeIP,
				SandboxNodeUID: string(boundNode.UID),
			})
			return nil, err
		}
		version, err := s.envdClient.Init(ctx, proxyAddr, sessionID, token, opts.EnvVars, true)
		if err != nil {
			s.cleanupVMSandboxDetached(&types.SandboxInfo{
				SessionID:      sessionID,
				SandboxID:      sessionID,
				Backend:        types.SandboxBackendVMPool,
				NodeName:       boundNode.Name,
				NodeIP:         boundNode.Status.NodeIP,
				SandboxNodeUID: string(boundNode.UID),
			})
			return nil, fmt.Errorf("envd init failed for vm sandbox %s: %w", sessionID, err)
		}
		envdAccessToken = token
		envdVersion = version
	}

	activateNow := time.Now().UTC()
	maxExpiresAt := now.Add(spec.maxDuration)
	expiresAt := activateNow.Add(spec.ttl)
	if expiresAt.After(maxExpiresAt) {
		expiresAt = maxExpiresAt
	}
	runningInfo := &types.SandboxInfo{
		Kind:             types.SandboxKind,
		WorkloadKind:     types.CodeInterpreterKind,
		SandboxID:        sessionID,
		SessionID:        sessionID,
		Name:             sessionID,
		SandboxNamespace: ci.Namespace,
		OwnerID:          opts.OwnerID,
		TemplateID:       opts.TemplateID,
		EnvdVersion:      envdVersion,
		EnvdAccessToken:  envdAccessToken,
		Metadata:         metadata,
		EntryPoints: []types.SandboxEntryPoint{
			{
				Path:     "/",
				Protocol: "HTTP",
				Endpoint: proxyAddr,
			},
		},
		CreatedAt:      now,
		ExpiresAt:      expiresAt,
		MaxExpiresAt:   maxExpiresAt,
		IdleTimeout:    metav1.Duration{Duration: spec.idleTimeout},
		Status:         types.SandboxStatusRunning,
		Backend:        types.SandboxBackendVMPool,
		NodeName:       boundNode.Name,
		NodeIP:         boundNode.Status.NodeIP,
		SandboxNodeUID: string(boundNode.UID),
	}

	if err := s.storeClient.ActivateSandbox(ctx, sessionID, boundNode.Name, string(boundNode.UID), runningInfo, activateNow); err != nil {
		s.cleanupVMSandboxDetached(runningInfo)
		return nil, fmt.Errorf("activate vm sandbox %s: %w", sessionID, err)
	}

	return runningInfo, nil
}

func (s *Server) deleteStorePlaceholderDetached(sessionID string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), storeCleanupTimeout)
	defer cancel()
	if err := s.storeClient.DeleteSandboxBySessionID(cleanupCtx, sessionID); err != nil {
		klog.Warningf("failed to delete creating placeholder for session %s: %v", sessionID, err)
	}
}

func (s *Server) cleanupVMSandboxDetached(sandbox *types.SandboxInfo) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), storeCleanupTimeout)
	defer cancel()
	if err := deleteVMSandbox(cleanupCtx, s.storeClient, s.sandboxNodeLister, s.sandboxManagerClient, sandbox, false); err != nil {
		klog.Warningf("deferred vm sandbox cleanup for session %s failed (GC will retry): %v", sandbox.SessionID, err)
	}
}

// deleteVMSandbox transitions a VM-pool sandbox to deleting, verifies SandboxNode
// UID ownership via the local informer, invokes sandbox-manager DELETE, and
// removes the Redis record only after confirmed deletion (or node rebuild).
func deleteVMSandbox(
	ctx context.Context,
	storeClient store.Store,
	nodeLister SandboxNodeLister,
	smClient SandboxManagerClient,
	sandbox *types.SandboxInfo,
	fromGC bool,
) error {
	now := time.Now().UTC()
	delInfo, err := storeClient.BeginSandboxDeletion(ctx, sandbox.SessionID, store.BeginDeleteOptions{
		Now:           now,
		RetryAt:       now.Add(vmDeleteRetryBackoff),
		OnlyIfExpired: fromGC,
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if fromGC && errors.Is(err, store.ErrConflict) {
			return nil
		}
		return fmt.Errorf("begin vm sandbox deletion for %s: %w", sandbox.SessionID, err)
	}

	// Fail-closed UID verification: require a live SandboxNodeLister and bound
	// NodeName + SandboxNodeUID before issuing node DELETE so misconfigured
	// replicas or partial records never send DELETE to a recreated node.
	if nodeLister == nil {
		return fmt.Errorf("sandbox node lister unavailable; deferring vm sandbox %s deletion", delInfo.SessionID)
	}
	if delInfo.NodeName == "" || delInfo.SandboxNodeUID == "" {
		return fmt.Errorf("vm sandbox %s missing node binding (nodeName=%q, uid=%q); deferring deletion",
			delInfo.SessionID, delInfo.NodeName, delInfo.SandboxNodeUID)
	}

	shouldCallNode := true
	targetNodeIP := delInfo.NodeIP
	sn, getErr := nodeLister.Get(delInfo.NodeName)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			klog.Infof("SandboxNode %s no longer exists; skipping node DELETE for session %s", delInfo.NodeName, delInfo.SessionID)
			shouldCallNode = false
		} else {
			return fmt.Errorf("lookup SandboxNode %s for session %s: %w", delInfo.NodeName, delInfo.SessionID, getErr)
		}
	} else if string(sn.UID) != delInfo.SandboxNodeUID {
		klog.Infof("SandboxNode %s UID changed (%s -> %s); skipping node DELETE for session %s",
			delInfo.NodeName, delInfo.SandboxNodeUID, sn.UID, delInfo.SessionID)
		shouldCallNode = false
	} else if sn.Status.NodeIP != "" {
		targetNodeIP = sn.Status.NodeIP
	}

	if shouldCallNode {
		if smClient == nil {
			return fmt.Errorf("sandbox-manager client is not configured for vm sandbox %s", delInfo.SessionID)
		}
		if targetNodeIP == "" {
			return fmt.Errorf("vm sandbox %s has empty nodeIP", delInfo.SessionID)
		}
		sandboxID := delInfo.SandboxID
		if sandboxID == "" {
			sandboxID = delInfo.SessionID
		}
		if err := smClient.DeleteSandbox(ctx, targetNodeIP, sandboxID); err != nil {
			// Leave deleting record in Redis; session:expiry was already advanced to RetryAt.
			return fmt.Errorf("delete vm sandbox %s on node %s (%s): %w", sandboxID, delInfo.NodeName, targetNodeIP, err)
		}
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), storeCleanupTimeout)
	defer cancel()
	if err := storeClient.DeleteSandboxBySessionID(cleanupCtx, delInfo.SessionID); err != nil {
		return fmt.Errorf("remove store record for vm sandbox %s: %w", delInfo.SessionID, err)
	}
	return nil
}
