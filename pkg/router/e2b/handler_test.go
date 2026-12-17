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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type fakeStore struct {
	byID   map[string]*types.SandboxInfo
	active []*types.SandboxInfo
}

func (f *fakeStore) Ping(_ context.Context) error { return nil }
func (f *fakeStore) GetSandboxBySessionID(_ context.Context, sessionID string) (*types.SandboxInfo, error) {
	sb, ok := f.byID[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return sb, nil
}
func (f *fakeStore) StoreSandbox(_ context.Context, _ *types.SandboxInfo) error  { return nil }
func (f *fakeStore) UpdateSandbox(_ context.Context, _ *types.SandboxInfo) error { return nil }
func (f *fakeStore) RebindCreatingSandbox(_ context.Context, _, _, _, _, _, _ string) error {
	return nil
}
func (f *fakeStore) ActivateSandbox(_ context.Context, _, _, _ string, _ *types.SandboxInfo, _ time.Time) error {
	return nil
}
func (f *fakeStore) BeginSandboxDeletion(_ context.Context, _ string, _ store.BeginDeleteOptions) (*types.SandboxInfo, error) {
	return nil, store.ErrNotFound
}
func (f *fakeStore) UpdateSandboxExpiry(_ context.Context, _ string, _ time.Time, _ bool) (*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) DeleteSandboxBySessionID(_ context.Context, _ string) error { return nil }
func (f *fakeStore) ListActiveSandboxes(_ context.Context, _, _ string) ([]*types.SandboxInfo, error) {
	return f.active, nil
}
func (f *fakeStore) ListExpiredSandboxes(_ context.Context, _ time.Time, _ int64) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) ListInactiveSandboxes(_ context.Context, _ time.Time, _ int64) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) UpdateSessionLastActivity(_ context.Context, _ string, _ time.Time) error {
	return nil
}
func (f *fakeStore) Close() error { return nil }

type fakeWMClient struct {
	createFn func(req *types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, error)
	ttlFn    func(sessionID string, req *types.UpdateSandboxTTLRequest) (*types.UpdateSandboxTTLResponse, error)
	deleteFn func(sessionID string) error
}

func (f *fakeWMClient) CreateSandbox(_ context.Context, req *types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, error) {
	return f.createFn(req)
}

func (f *fakeWMClient) UpdateSandboxTTL(_ context.Context, sessionID string, req *types.UpdateSandboxTTLRequest) (*types.UpdateSandboxTTLResponse, error) {
	return f.ttlFn(sessionID, req)
}

func (f *fakeWMClient) DeleteSandbox(_ context.Context, sessionID string) error {
	return f.deleteFn(sessionID)
}

func newTestEngine(st store.Store, wm WorkloadManagerClient, now time.Time) *gin.Engine {
	engine := gin.New()
	h := NewHandlerWithClient(st, wm)
	if !now.IsZero() {
		h.nowFunc = func() time.Time { return now }
	}
	h.RegisterRoutes(engine)
	return engine
}

func makeE2BSandbox(id string, status string, createdAt, expiresAt time.Time) *types.SandboxInfo {
	return &types.SandboxInfo{
		Kind:             types.SandboxKind,
		WorkloadKind:     types.CodeInterpreterKind,
		SessionID:        id,
		SandboxNamespace: "default",
		OwnerID:          types.E2BDefaultOwnerID,
		Status:           status,
		CreatedAt:        createdAt,
		ExpiresAt:        expiresAt,
		TemplateID:       "e2b-ci",
		EnvdVersion:      "0.4.2",
		EnvdAccessToken:  "envd-secret-" + id,
	}
}

func TestHandler_Health(t *testing.T) {
	engine := newTestEngine(&fakeStore{}, nil, time.Now())

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandler_GetSandbox_Visibility(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	running := makeE2BSandbox("sess-running", types.SandboxStatusRunning, now.Add(-1*time.Minute), now.Add(5*time.Minute))
	creating := makeE2BSandbox("sess-creating", types.SandboxStatusCreating, now, now.Add(2*time.Minute))
	deleting := makeE2BSandbox("sess-deleting", types.SandboxStatusDeleting, now.Add(-1*time.Minute), now.Add(5*time.Minute))
	expired := makeE2BSandbox("sess-expired", types.SandboxStatusRunning, now.Add(-10*time.Minute), now.Add(-1*time.Minute))

	st := &fakeStore{
		byID: map[string]*types.SandboxInfo{
			"sess-running":  running,
			"sess-creating": creating,
			"sess-deleting": deleting,
			"sess-expired":  expired,
		},
	}
	engine := newTestEngine(st, nil, now)

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sandboxes/sess-running", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var detail SandboxDetail
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
	assert.Equal(t, "sess-running", detail.SandboxID)
	assert.Equal(t, "e2b-ci", detail.TemplateID)
	assert.Equal(t, "0.4.2", detail.EnvdVersion)
	assert.Equal(t, "envd-secret-sess-running", detail.EnvdAccessToken)

	// Verify raw JSON contract required by E2B SDK (nullable fields must be present).
	var raw map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	for _, key := range []string{"pausedRetentionSeconds", "expiresAt"} {
		val, exists := raw[key]
		assert.True(t, exists, "missing required JSON key %q", key)
		assert.Nil(t, val, "expected %q to be null for running sandbox", key)
	}

	// creating, deleting, expired, and missing must all return 404.
	for _, id := range []string{"sess-creating", "sess-deleting", "sess-expired", "does-not-exist"} {
		w = httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sandboxes/"+id, nil))
		assert.Equal(t, http.StatusNotFound, w.Code, "expected 404 for %s", id)
	}
}

func TestHandler_CreateTimeoutConnectDeleteAndList(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sb1 := makeE2BSandbox("sb-1", types.SandboxStatusRunning, now, now.Add(5*time.Minute))
	sb1.Metadata = map[string]string{"env": "prod"}
	sb2 := makeE2BSandbox("sb-2", types.SandboxStatusRunning, now.Add(-1*time.Minute), now.Add(5*time.Minute))
	sb2.Metadata = map[string]string{"env": "dev"}

	st := &fakeStore{
		byID:   map[string]*types.SandboxInfo{"sb-1": sb1, "sb-2": sb2},
		active: []*types.SandboxInfo{sb1, sb2},
	}

	var lastTTLReq *types.UpdateSandboxTTLRequest
	var deletedID string
	wm := &fakeWMClient{
		createFn: func(req *types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, error) {
			assert.Equal(t, "e2b-vm", req.TemplateID)
			require.NotNil(t, req.TTL)
			assert.Equal(t, int64(300), *req.TTL)
			require.NotNil(t, req.IdleTimeout)
			assert.Equal(t, int64(120), *req.IdleTimeout)
			return &types.CreateE2BSandboxResponse{
				SessionID:       "sb-new",
				SandboxID:       "sb-new",
				TemplateID:      req.TemplateID,
				EnvdVersion:     "0.2.4",
				EnvdAccessToken: "tok-new",
				CreatedAt:       now,
				ExpiresAt:       now.Add(5 * time.Minute),
				Metadata:        req.Metadata,
			}, nil
		},
		ttlFn: func(_ string, req *types.UpdateSandboxTTLRequest) (*types.UpdateSandboxTTLResponse, error) {
			lastTTLReq = req
			return &types.UpdateSandboxTTLResponse{
				SessionID: "sb-1",
				ExpiresAt: now.Add(10 * time.Minute),
			}, nil
		},
		deleteFn: func(sessionID string) error {
			deletedID = sessionID
			return nil
		},
	}
	engine := newTestEngine(st, wm, now)

	// POST /v2/sandboxes and v1 alias POST /sandboxes with idle-timeout metadata
	timeout := int64(300)
	createBody, _ := json.Marshal(CreateSandboxRequest{
		TemplateID: "e2b-vm",
		Timeout:    &timeout,
		EnvVars:    map[string]string{"K": "V"},
		Metadata:   map[string]string{idleTimeoutMetadataKey: "2m"},
	})
	for _, path := range []string{"/v2/sandboxes", "/sandboxes"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(createBody)))
		require.Equal(t, http.StatusCreated, w.Code, "path=%s body=%s", path, w.Body.String())
		var created SandboxDetail
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
		assert.Equal(t, "sb-new", created.SandboxID)
		assert.Equal(t, "tok-new", created.EnvdAccessToken)
	}

	// GET /v2/sandboxes and v1 alias GET /sandboxes with metadata filter
	for _, path := range []string{"/v2/sandboxes?metadata=env%3Dprod", "/sandboxes?metadata=env%3Dprod"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code)
		var listed []SandboxDetail
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
		require.Len(t, listed, 1)
		assert.Equal(t, "sb-1", listed[0].SandboxID)
	}

	// POST /sandboxes/sb-1/timeout
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/sandboxes/sb-1/timeout", bytes.NewReader([]byte(`{"timeout":600}`))))
	require.Equal(t, http.StatusNoContent, w.Code)
	require.NotNil(t, lastTTLReq)
	assert.Equal(t, "set", lastTTLReq.Mode)
	assert.Equal(t, int64(600), lastTTLReq.TTL)

	// POST /v2/sandboxes/sb-1/connect and v1 alias POST /sandboxes/sb-1/connect (default 300s)
	for _, path := range []string{"/v2/sandboxes/sb-1/connect", "/sandboxes/sb-1/connect"} {
		w = httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "extend", lastTTLReq.Mode)
		assert.Equal(t, int64(300), lastTTLReq.TTL)
		var connected SandboxDetail
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &connected))
		assert.Equal(t, now.Add(10*time.Minute), connected.EndAt)
	}

	// DELETE /sandboxes/sb-1
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sandboxes/sb-1", nil))
	require.Equal(t, http.StatusNoContent, w.Code)
	assert.Equal(t, "sb-1", deletedID)
}
