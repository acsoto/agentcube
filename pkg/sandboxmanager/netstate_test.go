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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestNetStateStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "sandbox-net-state.json")

	initial := NetState{
		Bridge:   "sandbox-bridge",
		Gateway:  "10.200.0.1",
		Firewall: "iptables",
		Slots: []NetSlot{
			{Slot: 0, TapName: "tap-0", VMIP: "10.200.0.10", MAC: "02:42:ac:c8:00:0a"},
			{Slot: 1, TapName: "tap-1", VMIP: "10.200.0.11", MAC: "02:42:ac:c8:00:0b"},
		},
	}
	raw, err := json.MarshalIndent(initial, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, raw, 0o644))

	store := NewNetStateStore(statePath)
	store.SetNodeIP("10.0.2.15")
	require.Equal(t, "10.0.2.15", store.NodeIP())

	const (
		cpu500m = int64(500)
		cpu1000 = int64(1000)
		mem256M = int64(256 * 1024 * 1024)
		mem512M = int64(512 * 1024 * 1024)
		mem1Gi  = int64(1024 * 1024 * 1024)
	)

	// Node not ready yet -> must reject.
	_, _, err = store.AllocateSlot("sb-0", cpu500m, mem256M)
	require.ErrorIs(t, err, ErrNodeNotReady)

	// Mark node ready with 1 CPU / 1Gi allocatable quota.
	store.SetAllocatable(cpu1000, mem1Gi, true)

	slot0, gw, err := store.AllocateSlot("sb-1", cpu500m, mem512M)
	require.NoError(t, err)
	require.Equal(t, "10.200.0.1", gw)
	require.Equal(t, "tap-0", slot0.TapName)
	require.Equal(t, "10.200.0.10", slot0.VMIP)
	require.Equal(t, SlotStatusCreating, slot0.Status)
	require.Equal(t, "sb-1", slot0.SandboxID)
	require.NotEmpty(t, slot0.CreatedAt)

	committed := store.GetCommittedResources(context.Background())
	require.Equal(t, cpu500m, committed.Cpu().MilliValue())
	require.Equal(t, mem512M, committed.Memory().Value())

	readySlot, err := store.MarkSlotReady("sb-1")
	require.NoError(t, err)
	require.Equal(t, SlotStatusReady, readySlot.Status)
	require.NotEmpty(t, readySlot.LastHeartbeat)

	// Duplicate sandbox ID must be rejected.
	_, _, err = store.AllocateSlot("sb-1", cpu500m, mem256M)
	require.ErrorIs(t, err, ErrDuplicateSandboxID)

	// Request exceeding remaining CPU (500m remaining) must be rejected without consuming a slot.
	_, _, err = store.AllocateSlot("sb-too-big-cpu", cpu1000, mem256M)
	require.ErrorIs(t, err, ErrInsufficientResources)

	// Request exceeding remaining memory (512Mi remaining) must be rejected without consuming a slot.
	_, _, err = store.AllocateSlot("sb-too-big-mem", cpu500m, mem1Gi)
	require.ErrorIs(t, err, ErrInsufficientResources)

	// Request fitting exact remaining quota (500m CPU, 512Mi mem) succeeds.
	slot1, _, err := store.AllocateSlot("sb-2", cpu500m, mem512M)
	require.NoError(t, err)
	require.Equal(t, "tap-1", slot1.TapName)

	committed = store.GetCommittedResources(context.Background())
	require.Equal(t, cpu1000, committed.Cpu().MilliValue())
	require.Equal(t, mem1Gi, committed.Memory().Value())

	// Expand allocatable to 2 CPU / 2Gi so quota check passes, then hit TAP slot exhaustion.
	store.SetAllocatable(2*cpu1000, 2*mem1Gi, true)
	_, _, err = store.AllocateSlot("sb-3", cpu500m, mem256M)
	require.ErrorIs(t, err, ErrNoFreeTAPSlot)

	// Releasing sb-2 frees both its TAP slot and committed resources.
	released, err := store.ReleaseSlot("sb-2")
	require.NoError(t, err)
	require.True(t, released)

	// Releasing an already-freed / unknown sandbox returns false without error.
	releasedAgain, err := store.ReleaseSlot("sb-2")
	require.NoError(t, err)
	require.False(t, releasedAgain)

	committed = store.GetCommittedResources(context.Background())
	require.Equal(t, cpu500m, committed.Cpu().MilliValue())
	require.Equal(t, mem512M, committed.Memory().Value())

	reused, _, err := store.AllocateSlot("sb-3", cpu500m, mem256M)
	require.NoError(t, err)
	require.Equal(t, "tap-1", reused.TapName)
	require.Equal(t, "sb-3", reused.SandboxID)

	committed = store.GetCommittedResources(context.Background())
	require.Equal(t, cpu1000, committed.Cpu().MilliValue())
	require.Equal(t, mem512M+mem256M, committed.Memory().Value())
}

func TestExtractNodeIP(t *testing.T) {
	node := &corev1.Node{
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "fec0::5054:ff:fe12:3456"},
				{Type: corev1.NodeInternalIP, Address: "10.0.2.15"},
				{Type: corev1.NodeHostName, Address: "kata-poc"},
			},
		},
	}
	require.Equal(t, "10.0.2.15", extractNodeIP(node))
}

type fakeLauncher struct {
	resp    *CreateSandboxResponse
	delResp *DeleteSandboxResponse
	err     error
}

func (f *fakeLauncher) CreateSandbox(_ context.Context, _ CreateSandboxRequest) (*CreateSandboxResponse, error) {
	return f.resp, f.err
}

func (f *fakeLauncher) DeleteSandbox(_ context.Context, sandboxID string) (*DeleteSandboxResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.delResp != nil {
		return f.delResp, nil
	}
	return &DeleteSandboxResponse{SandboxID: sandboxID, Status: "deleted"}, nil
}

func TestAPIServerCreateSandbox(t *testing.T) {
	srv := NewAPIServer(":0", &fakeLauncher{
		resp: &CreateSandboxResponse{
			SandboxID:  "sb-test",
			Status:     SlotStatusReady,
			Entrypoint: "10.0.2.15",
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/sandboxes", bytes.NewBufferString(`{"sandboxId":"sb-test","image":"envd-demo:6633-arm64","cpus":1,"memory":"512Mi"}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp CreateSandboxResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "sb-test", resp.SandboxID)
	require.Equal(t, SlotStatusReady, resp.Status)
	require.Equal(t, "10.0.2.15", resp.Entrypoint)

	// /createsandbox should no longer be registered.
	oldReq := httptest.NewRequest(http.MethodPost, "/createsandbox", bytes.NewBufferString(`{}`))
	oldRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(oldRec, oldReq)
	require.Equal(t, http.StatusNotFound, oldRec.Code)

	// Insufficient resources -> 409 Conflict.
	insuffSrv := NewAPIServer(":0", &fakeLauncher{err: ErrInsufficientResources})
	insuffRec := httptest.NewRecorder()
	insuffSrv.Handler().ServeHTTP(insuffRec, httptest.NewRequest(http.MethodPost, "/v1/sandboxes", bytes.NewBufferString(`{}`)))
	require.Equal(t, http.StatusConflict, insuffRec.Code)

	// Node not ready -> 503 Service Unavailable.
	unreadySrv := NewAPIServer(":0", &fakeLauncher{err: ErrNodeNotReady})
	unreadyRec := httptest.NewRecorder()
	unreadySrv.Handler().ServeHTTP(unreadyRec, httptest.NewRequest(http.MethodPost, "/v1/sandboxes", bytes.NewBufferString(`{}`)))
	require.Equal(t, http.StatusServiceUnavailable, unreadyRec.Code)
}

func TestAPIServerDeleteSandbox(t *testing.T) {
	srv := NewAPIServer(":0", &fakeLauncher{})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/sb-1", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var resp DeleteSandboxResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "sb-1", resp.SandboxID)
	require.Equal(t, "deleted", resp.Status)

	notFoundSrv := NewAPIServer(":0", &fakeLauncher{err: ErrSandboxNotFound})
	notFoundRec := httptest.NewRecorder()
	notFoundSrv.Handler().ServeHTTP(notFoundRec, httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/sb-missing", nil))
	require.Equal(t, http.StatusNotFound, notFoundRec.Code)
}

func TestParseMemoryBytes(t *testing.T) {
	v, err := parseMemoryBytes("")
	require.NoError(t, err)
	require.Equal(t, uint64(512*1024*1024), v)

	v, err = parseMemoryBytes("1Gi")
	require.NoError(t, err)
	require.Equal(t, uint64(1024*1024*1024), v)

	_, err = parseMemoryBytes("0")
	require.Error(t, err)

	_, err = parseMemoryBytes("bad-unit")
	require.Error(t, err)
}
