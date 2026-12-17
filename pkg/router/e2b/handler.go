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

package e2b

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

const (
	defaultClientID             = "agentcube"
	sandboxStateRunning         = "running"
	defaultConnectTimeoutSec    = int64(300)
	idleTimeoutMetadataKey      = "agentcube.io/idle-timeout"
	defaultListSandboxesLimit   = 100
	maxListSandboxesLimit       = 1000
	nextTokenHeader             = "X-Next-Token"
)

// ErrorResponse matches the E2B OpenAPI Error schema.
type ErrorResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// CreateSandboxRequest matches the E2B POST /v2/sandboxes request schema.
type CreateSandboxRequest struct {
	TemplateID string            `json:"templateID"`
	Timeout    *int64            `json:"timeout,omitempty"`
	EnvVars    map[string]string `json:"envVars,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// TimeoutRequest matches POST /sandboxes/:id/timeout and POST /v2/sandboxes/:id/connect.
type TimeoutRequest struct {
	Timeout *int64 `json:"timeout,omitempty"`
}

// SandboxDetail matches the E2B OpenAPI SandboxDetail schema.
type SandboxDetail struct {
	TemplateID             string            `json:"templateID"`
	SandboxID              string            `json:"sandboxID"`
	ClientID               string            `json:"clientID"`
	StartedAt              time.Time         `json:"startedAt"`
	EndAt                  time.Time         `json:"endAt"`
	CPUCount               int               `json:"cpuCount"`
	MemoryMB               int               `json:"memoryMB"`
	DiskSizeMB             int               `json:"diskSizeMB"`
	State                  string            `json:"state"`
	EnvdVersion            string            `json:"envdVersion"`
	EnvdAccessToken        string            `json:"envdAccessToken,omitempty"`
	Metadata               map[string]string `json:"metadata,omitempty"`
	PausedRetentionSeconds *int              `json:"pausedRetentionSeconds"`
	ExpiresAt              *time.Time        `json:"expiresAt"`
}

// Handler serves the E2B control-plane HTTP API.
type Handler struct {
	storeClient store.Store
	wmClient    WorkloadManagerClient
	nowFunc     func() time.Time
}

// NewHandler creates a new read-only E2B control-plane handler.
func NewHandler(storeClient store.Store) *Handler {
	return NewHandlerWithClient(storeClient, nil)
}

// NewHandlerWithClient creates an E2B control-plane handler backed by Store and WorkloadManager.
func NewHandlerWithClient(storeClient store.Store, wmClient WorkloadManagerClient) *Handler {
	return &Handler{
		storeClient: storeClient,
		wmClient:    wmClient,
		nowFunc:     time.Now,
	}
}

// RegisterRoutes attaches E2B control-plane routes onto the Router Gin engine.
func (h *Handler) RegisterRoutes(engine *gin.Engine) {
	engine.GET("/health", h.handleHealth)

	sandboxes := engine.Group("/sandboxes")
	sandboxes.Use(gin.Logger(), gin.Recovery())
	sandboxes.POST("", h.handleCreateSandbox)
	sandboxes.GET("", h.handleListSandboxes)
	sandboxes.GET("/:sandboxID", h.handleGetSandbox)
	sandboxes.DELETE("/:sandboxID", h.handleDeleteSandbox)
	sandboxes.POST("/:sandboxID/timeout", h.handleTimeoutSandbox)
	sandboxes.POST("/:sandboxID/connect", h.handleConnectSandbox)

	v2Sandboxes := engine.Group("/v2/sandboxes")
	v2Sandboxes.Use(gin.Logger(), gin.Recovery())
	v2Sandboxes.POST("", h.handleCreateSandbox)
	v2Sandboxes.GET("", h.handleListSandboxes)
	v2Sandboxes.POST("/:sandboxID/connect", h.handleConnectSandbox)
}

func (h *Handler) now() time.Time {
	if h.nowFunc != nil {
		return h.nowFunc()
	}
	return time.Now()
}

func (h *Handler) handleHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) handleCreateSandbox(c *gin.Context) {
	if h.wmClient == nil {
		respondError(c, http.StatusServiceUnavailable, "workload manager client not configured")
		return
	}

	var req CreateSandboxRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.TemplateID == "" {
		respondError(c, http.StatusBadRequest, "templateID is required")
		return
	}

	var idleTimeout *int64
	if rawIdle, ok := req.Metadata[idleTimeoutMetadataKey]; ok && rawIdle != "" {
		parsed, err := parseIdleTimeoutSeconds(rawIdle)
		if err != nil {
			respondError(c, http.StatusBadRequest, err.Error())
			return
		}
		idleTimeout = &parsed
	}

	wmResp, err := h.wmClient.CreateSandbox(c.Request.Context(), &types.CreateE2BSandboxRequest{
		TemplateID:  req.TemplateID,
		TTL:         req.Timeout,
		IdleTimeout: idleTimeout,
		EnvVars:     req.EnvVars,
		Metadata:    req.Metadata,
	})
	if err != nil {
		h.respondWMError(c, "create sandbox", err)
		return
	}

	c.JSON(http.StatusCreated, SandboxDetail{
		TemplateID:      wmResp.TemplateID,
		SandboxID:       wmResp.SessionID,
		ClientID:        defaultClientID,
		StartedAt:       wmResp.CreatedAt.UTC(),
		EndAt:           wmResp.ExpiresAt.UTC(),
		State:           sandboxStateRunning,
		EnvdVersion:     wmResp.EnvdVersion,
		EnvdAccessToken: wmResp.EnvdAccessToken,
		Metadata:        wmResp.Metadata,
	})
}

func (h *Handler) handleGetSandbox(c *gin.Context) {
	sandboxID := c.Param("sandboxID")
	sb, err := h.storeClient.GetSandboxBySessionID(c.Request.Context(), sandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, "sandbox not found")
			return
		}
		klog.Errorf("E2B get sandbox %s failed: %v", sandboxID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	if !isVisibleE2BSandbox(sb, h.now()) {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return
	}

	c.JSON(http.StatusOK, toSandboxDetail(sb))
}

func (h *Handler) handleListSandboxes(c *gin.Context) {
	if states := c.QueryArray("state"); len(states) > 0 {
		hasRunning := false
		for _, s := range states {
			for _, part := range strings.Split(s, ",") {
				if strings.TrimSpace(part) == sandboxStateRunning {
					hasRunning = true
				}
			}
		}
		if !hasRunning {
			c.JSON(http.StatusOK, []SandboxDetail{})
			return
		}
	}

	metaFilter, err := parseMetadataFilter(c.Query("metadata"))
	if err != nil {
		respondError(c, http.StatusBadRequest, err.Error())
		return
	}

	limit := defaultListSandboxesLimit
	if rawLimit := c.Query("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 || parsed > maxListSandboxesLimit {
			respondError(c, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", maxListSandboxesLimit))
			return
		}
		limit = parsed
	}

	sandboxes, err := h.storeClient.ListActiveSandboxes(c.Request.Context(), types.E2BDefaultOwnerID, "")
	if err != nil {
		klog.Errorf("E2B list sandboxes failed: %v", err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	now := h.now()
	filtered := make([]SandboxDetail, 0, len(sandboxes))
	for _, sb := range sandboxes {
		if !sb.IsVisible(now) {
			continue
		}
		if !matchesMetadata(sb.Metadata, metaFilter) {
			continue
		}
		filtered = append(filtered, toSandboxDetail(sb))
	}

	startIdx := 0
	if nextToken := c.Query("nextToken"); nextToken != "" {
		found := false
		for i, item := range filtered {
			if item.SandboxID == nextToken {
				startIdx = i + 1
				found = true
				break
			}
		}
		if !found {
			c.JSON(http.StatusOK, []SandboxDetail{})
			return
		}
	}

	if startIdx >= len(filtered) {
		c.JSON(http.StatusOK, []SandboxDetail{})
		return
	}

	page := filtered[startIdx:]
	if len(page) > limit {
		page = page[:limit]
		c.Header(nextTokenHeader, page[len(page)-1].SandboxID)
	}
	c.JSON(http.StatusOK, page)
}

func (h *Handler) handleTimeoutSandbox(c *gin.Context) {
	if h.wmClient == nil {
		respondError(c, http.StatusServiceUnavailable, "workload manager client not configured")
		return
	}

	sandboxID := c.Param("sandboxID")
	var req TimeoutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Timeout == nil || *req.Timeout <= 0 {
		respondError(c, http.StatusBadRequest, "timeout must be greater than zero")
		return
	}

	_, err := h.wmClient.UpdateSandboxTTL(c.Request.Context(), sandboxID, &types.UpdateSandboxTTLRequest{
		TTL:  *req.Timeout,
		Mode: "set",
	})
	if err != nil {
		h.respondWMError(c, "update sandbox timeout", err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *Handler) handleConnectSandbox(c *gin.Context) {
	if h.wmClient == nil {
		respondError(c, http.StatusServiceUnavailable, "workload manager client not configured")
		return
	}

	sandboxID := c.Param("sandboxID")
	var req TimeoutRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		respondError(c, http.StatusBadRequest, "invalid request body")
		return
	}
	timeout := defaultConnectTimeoutSec
	if req.Timeout != nil {
		if *req.Timeout <= 0 {
			respondError(c, http.StatusBadRequest, "timeout must be greater than zero")
			return
		}
		timeout = *req.Timeout
	}

	ttlResp, err := h.wmClient.UpdateSandboxTTL(c.Request.Context(), sandboxID, &types.UpdateSandboxTTLRequest{
		TTL:  timeout,
		Mode: "extend",
	})
	if err != nil {
		h.respondWMError(c, "connect sandbox", err)
		return
	}

	sb, err := h.storeClient.GetSandboxBySessionID(c.Request.Context(), sandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, "sandbox not found")
			return
		}
		klog.Errorf("E2B connect sandbox %s lookup failed: %v", sandboxID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}
	if !isVisibleE2BSandbox(sb, h.now()) {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return
	}

	detail := toSandboxDetail(sb)
	if ttlResp != nil && !ttlResp.ExpiresAt.IsZero() {
		detail.EndAt = ttlResp.ExpiresAt.UTC()
	}
	c.JSON(http.StatusOK, detail)
}

func (h *Handler) handleDeleteSandbox(c *gin.Context) {
	if h.wmClient == nil {
		respondError(c, http.StatusServiceUnavailable, "workload manager client not configured")
		return
	}

	sandboxID := c.Param("sandboxID")
	if err := h.wmClient.DeleteSandbox(c.Request.Context(), sandboxID); err != nil {
		h.respondWMError(c, "delete sandbox", err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *Handler) respondWMError(c *gin.Context, op string, err error) {
	var wmErr *WMError
	if errors.As(err, &wmErr) {
		msg := wmErr.Message
		if msg == "" {
			msg = http.StatusText(wmErr.StatusCode)
		}
		respondError(c, wmErr.StatusCode, msg)
		return
	}
	klog.Errorf("E2B %s failed: %v", op, err)
	respondError(c, http.StatusInternalServerError, "internal server error")
}

func toSandboxDetail(sb *types.SandboxInfo) SandboxDetail {
	return SandboxDetail{
		TemplateID:      sb.TemplateID,
		SandboxID:       sb.SessionID,
		ClientID:        defaultClientID,
		StartedAt:       sb.CreatedAt.UTC(),
		EndAt:           sb.ExpiresAt.UTC(),
		State:           sandboxStateRunning,
		EnvdVersion:     sb.EnvdVersion,
		EnvdAccessToken: sb.EnvdAccessToken,
		Metadata:        sb.Metadata,
	}
}

func parseIdleTimeoutSeconds(raw string) (int64, error) {
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("metadata %s must be greater than zero", idleTimeoutMetadataKey)
		}
		return secs, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid metadata %s value %q", idleTimeoutMetadataKey, raw)
	}
	secs := int64(d / time.Second)
	if secs <= 0 {
		return 0, fmt.Errorf("metadata %s must be at least 1s", idleTimeoutMetadataKey)
	}
	return secs, nil
}

func parseMetadataFilter(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid metadata filter: %w", err)
	}
	out := make(map[string]string, len(vals))
	for k, v := range vals {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out, nil
}

func isVisibleE2BSandbox(sb *types.SandboxInfo, now time.Time) bool {
	if !sb.IsVisible(now) {
		return false
	}
	if sb.WorkloadKind != "" && sb.WorkloadKind != types.CodeInterpreterKind {
		return false
	}
	if sb.OwnerID != "" && sb.OwnerID != types.E2BDefaultOwnerID {
		return false
	}
	return true
}

func matchesMetadata(actual, filter map[string]string) bool {
	for k, v := range filter {
		val, exists := actual[k]
		if !exists || val != v {
			return false
		}
	}
	return true
}

func respondError(c *gin.Context, code int, message string) {
	c.JSON(code, ErrorResponse{Code: code, Message: message})
}
