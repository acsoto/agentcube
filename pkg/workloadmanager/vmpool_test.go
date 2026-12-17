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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	cubefake "github.com/volcano-sh/agentcube/client-go/clientset/versioned/fake"
	cubeinformers "github.com/volcano-sh/agentcube/client-go/informers/externalversions"
	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

type fakeSandboxNodeLister struct {
	mu    sync.RWMutex
	nodes map[string]*runtimev1alpha1.SandboxNode
}

func newFakeSandboxNodeLister(nodes ...*runtimev1alpha1.SandboxNode) *fakeSandboxNodeLister {
	m := make(map[string]*runtimev1alpha1.SandboxNode, len(nodes))
	for _, n := range nodes {
		m[n.Name] = n.DeepCopy()
	}
	return &fakeSandboxNodeLister{nodes: m}
}

func (f *fakeSandboxNodeLister) List() ([]*runtimev1alpha1.SandboxNode, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]*runtimev1alpha1.SandboxNode, 0, len(f.nodes))
	for _, n := range f.nodes {
		out = append(out, n.DeepCopy())
	}
	return out, nil
}

func (f *fakeSandboxNodeLister) Get(name string) (*runtimev1alpha1.SandboxNode, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	n, ok := f.nodes[name]
	if !ok {
		return nil, apierrors.NewNotFound(SandboxNodeGVR.GroupResource(), name)
	}
	return n.DeepCopy(), nil
}

type vmMemStore struct {
	fakeStore
	mu          sync.Mutex
	items       map[string]*types.SandboxInfo
	rebindCalls int
	beginCalls  int
	activateErr error
}

func newVMMemStore() *vmMemStore {
	return &vmMemStore{items: make(map[string]*types.SandboxInfo)}
}

func (m *vmMemStore) GetSandboxBySessionID(_ context.Context, sessionID string) (*types.SandboxInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.items[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *sb
	return &cp, nil
}

func (m *vmMemStore) StoreSandbox(_ context.Context, sb *types.SandboxInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.items[sb.SessionID]; exists {
		return store.ErrAlreadyExists
	}
	cp := *sb
	m.items[sb.SessionID] = &cp
	return nil
}

func (m *vmMemStore) RebindCreatingSandbox(_ context.Context, sessionID, oldNodeName, oldNodeUID, newNodeName, newNodeIP, newNodeUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.items[sessionID]
	if !ok {
		return store.ErrNotFound
	}
	if sb.Status != types.SandboxStatusCreating || sb.NodeName != oldNodeName || sb.SandboxNodeUID != oldNodeUID {
		return store.ErrConflict
	}
	sb.NodeName = newNodeName
	sb.NodeIP = newNodeIP
	sb.SandboxNodeUID = newNodeUID
	m.rebindCalls++
	return nil
}

func (m *vmMemStore) ActivateSandbox(_ context.Context, sessionID, expectedNodeName, expectedNodeUID string, sb *types.SandboxInfo, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activateErr != nil {
		return m.activateErr
	}
	cur, ok := m.items[sessionID]
	if !ok {
		return store.ErrNotFound
	}
	if cur.Status != types.SandboxStatusCreating || cur.NodeName != expectedNodeName || cur.SandboxNodeUID != expectedNodeUID {
		return store.ErrConflict
	}
	cp := *sb
	m.items[sessionID] = &cp
	return nil
}

func (m *vmMemStore) BeginSandboxDeletion(_ context.Context, sessionID string, opts store.BeginDeleteOptions) (*types.SandboxInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.items[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if opts.OnlyIfExpired && sb.ExpiresAt.After(opts.Now) {
		return nil, store.ErrConflict
	}
	sb.Status = types.SandboxStatusDeleting
	sb.ExpiresAt = opts.RetryAt
	m.beginCalls++
	cp := *sb
	return &cp, nil
}

func (m *vmMemStore) UpdateSandboxExpiry(_ context.Context, sessionID string, expiresAt time.Time, extendOnly bool) (*types.SandboxInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.items[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if sb.Status == types.SandboxStatusCreating || sb.Status == types.SandboxStatusDeleting {
		return nil, store.ErrConflict
	}
	if !extendOnly || expiresAt.After(sb.ExpiresAt) {
		sb.ExpiresAt = expiresAt
	}
	cp := *sb
	return &cp, nil
}

func (m *vmMemStore) DeleteSandboxBySessionID(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, sessionID)
	return nil
}

type fakeSMClient struct {
	mu           sync.Mutex
	createFn     func(nodeIP string, req *SandboxManagerCreateRequest) (*SandboxManagerCreateResponse, error)
	deleteFn     func(nodeIP string, sandboxID string) error
	createCalls  []string
	deleteCalls  []string
	lastCreateID string
}

func (f *fakeSMClient) CreateSandbox(_ context.Context, nodeIP string, req *SandboxManagerCreateRequest) (*SandboxManagerCreateResponse, error) {
	f.mu.Lock()
	f.createCalls = append(f.createCalls, nodeIP)
	f.lastCreateID = req.SandboxID
	fn := f.createFn
	f.mu.Unlock()
	if fn != nil {
		return fn(nodeIP, req)
	}
	return &SandboxManagerCreateResponse{
		SandboxID:  req.SandboxID,
		Status:     "ready",
		Entrypoint: nodeIP,
	}, nil
}

func (f *fakeSMClient) DeleteSandbox(_ context.Context, nodeIP string, sandboxID string) error {
	f.mu.Lock()
	f.deleteCalls = append(f.deleteCalls, nodeIP+":"+sandboxID)
	fn := f.deleteFn
	f.mu.Unlock()
	if fn != nil {
		return fn(nodeIP, sandboxID)
	}
	return nil
}

type fakeEnvdClient struct {
	initFn func(endpoint, sandboxID, token string, envVars map[string]string, viaProxy bool) (string, error)
	calls  int
}

func (f *fakeEnvdClient) Init(_ context.Context, endpoint, sandboxID, token string, envVars map[string]string, viaProxy bool) (string, error) {
	f.calls++
	if f.initFn != nil {
		return f.initFn(endpoint, sandboxID, token, envVars, viaProxy)
	}
	return "0.2.4", nil
}

func makeReadySandboxNode(name, uid, ip, cpu, mem string, reportedAt time.Time) *runtimev1alpha1.SandboxNode {
	t := metav1.NewTime(reportedAt)
	return &runtimev1alpha1.SandboxNode{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			UID:  k8stypes.UID(uid),
		},
		Status: runtimev1alpha1.SandboxNodeStatus{
			NodeIP: ip,
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			},
			Conditions: []metav1.Condition{
				{Type: sandboxNodeConditionReady, Status: metav1.ConditionTrue},
			},
			LastReportedAt: &t,
		},
	}
}

func TestSelectCandidateSandboxNodes(t *testing.T) {
	now := time.Now().UTC()
	good := makeReadySandboxNode("node-good", "uid-1", "10.0.0.1", "4", "4Gi", now.Add(-5*time.Second))
	stale := makeReadySandboxNode("node-stale", "uid-2", "10.0.0.2", "4", "4Gi", now.Add(-2*time.Minute))
	noIP := makeReadySandboxNode("node-noip", "uid-3", "", "4", "4Gi", now)
	lowMem := makeReadySandboxNode("node-lowmem", "uid-4", "10.0.0.4", "4", "256Mi", now)
	notReady := makeReadySandboxNode("node-notready", "uid-5", "10.0.0.5", "4", "4Gi", now)
	notReady.Status.Conditions[0].Status = metav1.ConditionFalse

	got := selectCandidateSandboxNodes(
		[]*runtimev1alpha1.SandboxNode{good, stale, noIP, lowMem, notReady},
		resource.MustParse("1"),
		resource.MustParse("512Mi"),
		60*time.Second,
		now,
	)
	require.Len(t, got, 1)
	assert.Equal(t, "node-good", got[0].Name)
}

func TestE2BVMPoolLifecycle_CreateFailoverTTLAndDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now().UTC()

	ci := &runtimev1alpha1.CodeInterpreter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "e2b-vm",
			Namespace: "default",
		},
		Spec: runtimev1alpha1.CodeInterpreterSpec{
			SandboxPoolName:    runtimev1alpha1.DefaultSandboxPoolName,
			SessionTimeout:     &metav1.Duration{Duration: 10 * time.Minute},
			MaxSessionDuration: &metav1.Duration{Duration: 1 * time.Hour},
			Template: &runtimev1alpha1.CodeInterpreterSandboxTemplate{
				Image: "docker.io/library/envd-demo:latest",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			},
		},
	}

	fakeCube := cubefake.NewSimpleClientset(ci)
	factory := cubeinformers.NewSharedInformerFactory(fakeCube, 0)
	ciInformer := factory.Runtime().V1alpha1().CodeInterpreters()
	require.NoError(t, ciInformer.Informer().GetIndexer().Add(ci))

	node1 := makeReadySandboxNode("node-1", "uid-1", "10.0.0.1", "4", "4Gi", now)
	node2 := makeReadySandboxNode("node-2", "uid-2", "10.0.0.2", "4", "4Gi", now)
	nodeLister := newFakeSandboxNodeLister(node1, node2)
	memStore := newVMMemStore()

	var firstAttempted string
	smClient := &fakeSMClient{
		createFn: func(nodeIP string, req *SandboxManagerCreateRequest) (*SandboxManagerCreateResponse, error) {
			if firstAttempted == "" {
				firstAttempted = nodeIP
				return nil, &SandboxManagerError{StatusCode: http.StatusConflict, Message: "insufficient capacity"}
			}
			return &SandboxManagerCreateResponse{
				SandboxID:  req.SandboxID,
				Status:     "ready",
				Entrypoint: nodeIP,
			}, nil
		},
	}
	envdClient := &fakeEnvdClient{
		initFn: func(endpoint, sandboxID, token string, envVars map[string]string, viaProxy bool) (string, error) {
			assert.True(t, viaProxy)
			assert.NotEmpty(t, token)
			assert.Equal(t, "bar", envVars["FOO"])
			return "0.2.5", nil
		},
	}

	srv := &Server{
		config: &Config{
			SandboxProxyPort: 8080,
			DefaultNamespace: "default",
		},
		informers: &Informers{
			CodeInterpreterLister: ciInformer.Lister(),
		},
		sandboxNodeLister:    nodeLister,
		sandboxManagerClient: smClient,
		envdClient:           envdClient,
		storeClient:          memStore,
	}
	srv.setupRoutes()

	// 1. POST /v1/e2b/sandboxes (first node returns 409, second succeeds)
	ttl := int64(300)
	body, _ := json.Marshal(types.CreateE2BSandboxRequest{
		TemplateID: "e2b-vm",
		TTL:        &ttl,
		EnvVars:    map[string]string{"FOO": "bar"},
		Metadata:   map[string]string{"env": "test"},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/e2b/sandboxes", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var createResp types.CreateE2BSandboxResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &createResp))
	assert.NotEmpty(t, createResp.SessionID)
	assert.Equal(t, "e2b-vm", createResp.TemplateID)
	assert.Equal(t, "0.2.5", createResp.EnvdVersion)
	assert.NotEmpty(t, createResp.EnvdAccessToken)
	assert.Len(t, smClient.createCalls, 2)
	assert.Equal(t, 1, memStore.rebindCalls)
	assert.Equal(t, 1, envdClient.calls)

	// 2. PATCH /v1/e2b/sandboxes/:id/ttl (extend)
	ttlBody, _ := json.Marshal(types.UpdateSandboxTTLRequest{TTL: 600, Mode: "extend"})
	ttlReq := httptest.NewRequest(http.MethodPatch, "/v1/e2b/sandboxes/"+createResp.SessionID+"/ttl", bytes.NewReader(ttlBody))
	ttlReq.Header.Set("Content-Type", "application/json")
	ttlW := httptest.NewRecorder()
	srv.router.ServeHTTP(ttlW, ttlReq)
	require.Equal(t, http.StatusOK, ttlW.Code, ttlW.Body.String())

	// 3. DELETE /v1/e2b/sandboxes/:id
	delReq := httptest.NewRequest(http.MethodDelete, "/v1/e2b/sandboxes/"+createResp.SessionID, nil)
	delW := httptest.NewRecorder()
	srv.router.ServeHTTP(delW, delReq)
	require.Equal(t, http.StatusOK, delW.Code, delW.Body.String())
	assert.Len(t, smClient.deleteCalls, 1)

	_, err := memStore.GetSandboxBySessionID(context.Background(), createResp.SessionID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestVMPoolCreate_UnknownErrorDoesNotSwitchNodeAndMarksDeleting(t *testing.T) {
	now := time.Now().UTC()
	ci := &runtimev1alpha1.CodeInterpreter{
		ObjectMeta: metav1.ObjectMeta{Name: "e2b-vm", Namespace: "default"},
		Spec: runtimev1alpha1.CodeInterpreterSpec{
			SandboxPoolName: runtimev1alpha1.DefaultSandboxPoolName,
			Template:        &runtimev1alpha1.CodeInterpreterSandboxTemplate{Image: "img:1"},
		},
	}
	node1 := makeReadySandboxNode("node-1", "uid-1", "10.0.0.1", "4", "4Gi", now)
	node2 := makeReadySandboxNode("node-2", "uid-2", "10.0.0.2", "4", "4Gi", now)

	memStore := newVMMemStore()
	smClient := &fakeSMClient{
		createFn: func(string, *SandboxManagerCreateRequest) (*SandboxManagerCreateResponse, error) {
			return nil, &SandboxManagerError{StatusCode: http.StatusInternalServerError, Message: "containerd timeout"}
		},
		deleteFn: func(string, string) error {
			return errors.New("node unreachable")
		},
	}

	srv := &Server{
		config:               &Config{SandboxProxyPort: 8080},
		sandboxNodeLister:    newFakeSandboxNodeLister(node1, node2),
		sandboxManagerClient: smClient,
		envdClient:           &fakeEnvdClient{},
		storeClient:          memStore,
	}

	_, err := srv.createVMPoolSandbox(context.Background(), ci, vmCreateOptions{
		TemplateID: "e2b-vm",
		OwnerID:    types.E2BDefaultOwnerID,
		InitEnvd:   true,
	})
	require.Error(t, err)
	// Must NOT try the second node after an unknown 500 error.
	assert.Len(t, smClient.createCalls, 1)
	assert.Equal(t, 0, memStore.rebindCalls)
	// Must attempt cleanup on the original node and keep deleting record on failure.
	assert.Len(t, smClient.deleteCalls, 1)
	sb, getErr := memStore.GetSandboxBySessionID(context.Background(), smClient.lastCreateID)
	require.NoError(t, getErr)
	assert.Equal(t, types.SandboxStatusDeleting, sb.Status)
}

func TestDeleteVMSandbox_SkipsNodeDeleteWhenUIDChanged(t *testing.T) {
	now := time.Now().UTC()
	rebuiltNode := makeReadySandboxNode("node-1", "uid-new", "10.0.0.1", "4", "4Gi", now)
	memStore := newVMMemStore()
	sb := &types.SandboxInfo{
		SessionID:      "sess-rebuilt",
		SandboxID:      "sess-rebuilt",
		Status:         types.SandboxStatusRunning,
		Backend:        types.SandboxBackendVMPool,
		NodeName:       "node-1",
		NodeIP:         "10.0.0.1",
		SandboxNodeUID: "uid-old",
		CreatedAt:      now.Add(-10 * time.Minute),
		ExpiresAt:      now.Add(-1 * time.Minute),
	}
	require.NoError(t, memStore.StoreSandbox(context.Background(), sb))

	smClient := &fakeSMClient{}
	err := deleteVMSandbox(context.Background(), memStore, newFakeSandboxNodeLister(rebuiltNode), smClient, sb, true)
	require.NoError(t, err)
	assert.Empty(t, smClient.deleteCalls, "must not send DELETE to rebuilt node with different UID")
	_, getErr := memStore.GetSandboxBySessionID(context.Background(), "sess-rebuilt")
	assert.ErrorIs(t, getErr, store.ErrNotFound)
}

func TestDeleteVMSandbox_FailsClosedWhenNodeListerMissing(t *testing.T) {
	now := time.Now().UTC()
	memStore := newVMMemStore()
	sb := &types.SandboxInfo{
		SessionID:      "sess-nolister",
		SandboxID:      "sess-nolister",
		Status:         types.SandboxStatusRunning,
		Backend:        types.SandboxBackendVMPool,
		NodeName:       "node-1",
		NodeIP:         "10.0.0.1",
		SandboxNodeUID: "uid-1",
		CreatedAt:      now.Add(-10 * time.Minute),
		ExpiresAt:      now.Add(-1 * time.Minute),
	}
	require.NoError(t, memStore.StoreSandbox(context.Background(), sb))

	smClient := &fakeSMClient{}
	err := deleteVMSandbox(context.Background(), memStore, nil, smClient, sb, true)
	require.Error(t, err)
	assert.Empty(t, smClient.deleteCalls, "must not call node DELETE without SandboxNodeLister")
	got, getErr := memStore.GetSandboxBySessionID(context.Background(), "sess-nolister")
	require.NoError(t, getErr)
	assert.Equal(t, types.SandboxStatusDeleting, got.Status)
}

func TestHTTPEnvdClient_RetriesOnProxySyncWindow(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		assert.Equal(t, "/init", r.URL.Path)
		assert.Equal(t, "sb-1", r.Header.Get(sandboxProxyIDHeader))
		assert.Equal(t, "49983", r.Header.Get(sandboxProxyPortHeader))
		if attempts < 3 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("X-Envd-Version", "0.2.9")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	cli := &httpEnvdClient{
		httpClient:  ts.Client(),
		maxAttempts: 4,
		baseBackoff: 5 * time.Millisecond,
	}
	ver, err := cli.Init(context.Background(), ts.URL, "sb-1", "tok", map[string]string{"A": "1"}, true)
	require.NoError(t, err)
	assert.Equal(t, "0.2.9", ver)
	assert.Equal(t, 3, attempts)
}
