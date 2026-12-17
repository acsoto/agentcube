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
	"net/http"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
)

// handleE2BSandboxCreate handles POST /v1/e2b/sandboxes.
// It resolves the target CodeInterpreter template and dispatches to either
// the VM pool track (when spec.sandboxPoolName == "default") or the K8s Pod track.
func (s *Server) handleE2BSandboxCreate(c *gin.Context) {
	var req types.CreateE2BSandboxRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}
	if err := req.Validate(); err != nil {
		respondError(c, http.StatusBadRequest, err.Error())
		return
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = s.defaultNamespace()
	}

	ci, err := s.informers.CodeInterpreterLister.CodeInterpreters(namespace).Get(req.TemplateID)
	if err != nil {
		if apierrors.IsNotFound(err) {
			respondError(c, http.StatusNotFound, fmt.Sprintf("CodeInterpreter %s/%s not found", namespace, req.TemplateID))
			return
		}
		klog.Errorf("get CodeInterpreter %s/%s failed: %v", namespace, req.TemplateID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	if ci.Spec.SandboxPoolName == runtimev1alpha1.SandboxPoolNameDefault {
		sb, err := s.createVMPoolSandbox(c.Request.Context(), ci, vmCreateOptions{
			TemplateID:           req.TemplateID,
			OwnerID:              types.E2BDefaultOwnerID,
			RequestedTTL:         req.RequestedTTL(),
			RequestedIdleTimeout: req.RequestedIdleTimeout(),
			EnvVars:              req.EnvVars,
			Metadata:             req.Metadata,
			InitEnvd:             true,
		})
		if err != nil {
			s.respondE2BCreateError(c, err)
			return
		}
		respondJSON(c, http.StatusOK, toCreateE2BSandboxResponse(sb))
		return
	}

	if ci.Spec.SandboxPoolName != "" {
		respondError(c, http.StatusBadRequest, fmt.Sprintf("unsupported sandboxPoolName %q", ci.Spec.SandboxPoolName))
		return
	}

	// Pod track E2B creation.
	sb, err := s.createE2BPodSandbox(c, namespace, &req)
	if err != nil {
		s.respondE2BCreateError(c, err)
		return
	}
	respondJSON(c, http.StatusOK, toCreateE2BSandboxResponse(sb))
}

func (s *Server) createE2BPodSandbox(c *gin.Context, namespace string, req *types.CreateE2BSandboxRequest) (*types.SandboxInfo, error) {
	if s.envdClient == nil {
		return nil, fmt.Errorf("envd client is not configured")
	}

	sandboxReq := &types.CreateSandboxRequest{
		Kind:        types.CodeInterpreterKind,
		Name:        req.TemplateID,
		Namespace:   namespace,
		TTL:         req.TTL,
		IdleTimeout: req.IdleTimeout,
		Metadata:    req.Metadata,
	}

	sandbox, sandboxClaim, sandboxEntry, err := s.buildSandboxResources(sandboxReq, types.E2BDefaultOwnerID)
	if err != nil {
		return nil, err
	}
	sandboxEntry.OwnerID = types.E2BDefaultOwnerID
	if len(req.Metadata) > 0 {
		sandboxEntry.Metadata = maps.Clone(req.Metadata)
	}

	dynamicClient := s.k8sClient.dynamicClient

	var resultChan <-chan SandboxStatusUpdate
	if sandboxClaim == nil {
		resultChan = s.sandboxController.WatchSandboxOnce(c.Request.Context(), sandbox.Namespace, sandbox.Name)
		defer s.sandboxController.UnWatchSandbox(sandbox.Namespace, sandbox.Name)
	}

	placeholder := buildSandboxPlaceHolder(sandbox, sandboxEntry)
	placeholder.TemplateID = req.TemplateID
	placeholder.Backend = types.SandboxBackendK8s
	if err := s.storeClient.StoreSandbox(c.Request.Context(), placeholder); err != nil {
		return nil, fmt.Errorf("store sandbox placeholder: %w", err)
	}

	needRollback := true
	defer func() {
		if needRollback {
			s.rollbackSandboxCreation(dynamicClient, sandbox, sandboxClaim, sandboxEntry.SessionID)
		}
	}()

	if err := s.createK8sResources(c.Request.Context(), dynamicClient, sandbox, sandboxClaim); err != nil {
		return nil, err
	}

	createdSandbox, err := s.waitForCreatedSandbox(c.Request.Context(), dynamicClient, sandbox, sandboxClaim, resultChan)
	if err != nil {
		return nil, err
	}
	if len(createdSandbox.Status.PodIPs) == 0 {
		return nil, fmt.Errorf("sandbox %s/%s has no pod IP", createdSandbox.Namespace, createdSandbox.Name)
	}
	podIP := createdSandbox.Status.PodIPs[0]

	token, err := generateEnvdAccessToken()
	if err != nil {
		return nil, err
	}
	envdVersion, err := s.envdClient.Init(c.Request.Context(), podIP, sandboxEntry.SessionID, token, req.EnvVars, false)
	if err != nil {
		return nil, fmt.Errorf("envd init failed for pod sandbox %s/%s: %w", createdSandbox.Namespace, createdSandbox.Name, err)
	}

	storeInfo := buildSandboxInfo(createdSandbox, podIP, sandboxEntry)
	if sandboxClaim != nil {
		storeInfo.Name = sandboxClaim.Name
		storeInfo.SandboxNamespace = sandboxClaim.Namespace
		storeInfo.ExpiresAt = placeholder.ExpiresAt
		storeInfo.CreatedAt = placeholder.CreatedAt
	}
	storeInfo.TemplateID = req.TemplateID
	storeInfo.EnvdVersion = envdVersion
	storeInfo.EnvdAccessToken = token
	storeInfo.Backend = types.SandboxBackendK8s

	if err := s.markSandboxAsReady(c.Request.Context(), storeInfo); err != nil {
		return nil, err
	}

	needRollback = false
	return storeInfo, nil
}

func (s *Server) respondE2BCreateError(c *gin.Context, err error) {
	if errors.Is(err, context.Canceled) {
		c.AbortWithStatus(499)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSandboxCreationTimeout) {
		respondError(c, http.StatusGatewayTimeout, "request timed out")
		return
	}
	if errors.Is(err, errNoAvailableSandboxNode) {
		respondError(c, http.StatusServiceUnavailable, err.Error())
		return
	}
	var smErr *SandboxManagerError
	if errors.As(err, &smErr) && smErr.IsBadRequest() {
		respondError(c, http.StatusBadRequest, smErr.Message)
		return
	}
	klog.Errorf("E2B create sandbox failed: %v", err)
	respondError(c, http.StatusInternalServerError, "internal server error")
}

// handleE2BUpdateSessionTTL handles PATCH /v1/e2b/sandboxes/:sessionId/ttl.
func (s *Server) handleE2BUpdateSessionTTL(c *gin.Context) {
	s.updateSessionTTLForOwner(c, types.E2BDefaultOwnerID)
}

// handleE2BDeleteSandbox handles DELETE /v1/e2b/sandboxes/:sessionId.
func (s *Server) handleE2BDeleteSandbox(c *gin.Context) {
	s.deleteSandboxByKindAndOwner(c, types.CodeInterpreterKind, types.E2BDefaultOwnerID, true)
}

func toCreateE2BSandboxResponse(sb *types.SandboxInfo) types.CreateE2BSandboxResponse {
	return types.CreateE2BSandboxResponse{
		SessionID:       sb.SessionID,
		SandboxID:       sb.SessionID,
		TemplateID:      sb.TemplateID,
		EnvdVersion:     sb.EnvdVersion,
		EnvdAccessToken: sb.EnvdAccessToken,
		EntryPoints:     sb.EntryPoints,
		CreatedAt:       sb.CreatedAt.UTC(),
		ExpiresAt:       sb.ExpiresAt.UTC(),
		Metadata:        sb.Metadata,
	}
}
