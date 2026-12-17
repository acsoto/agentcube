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
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, runtimev1alpha1.AddToScheme(scheme))
	return scheme
}

const testNodeName = "worker-1"

func newFakeReconciler(t *testing.T, staticDir string, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	scheme := newTestScheme(t)
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&runtimev1alpha1.SandboxNode{}).
		Build()

	return &Reconciler{
		Client:   cli,
		Scheme:   scheme,
		NodeName: testNodeName,
		Placeholder: PlaceholderConfig{
			StaticPodDir: staticDir,
			Namespace:    DefaultPlaceholderNamespace,
			PodName:      DefaultPlaceholderPodName,
			Image:        DefaultPlaceholderImage,
		},
		HeartbeatInterval: 10 * time.Second,
	}, cli
}

func makeLocalNode(uid string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNodeName,
			UID:  types.UID(uid),
		},
	}
}

func makeSandboxNode(name, nodeUID, cpu, mem string) *runtimev1alpha1.SandboxNode {
	return &runtimev1alpha1.SandboxNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Generation: 1,
		},
		Spec: runtimev1alpha1.SandboxNodeSpec{
			NodeRef: runtimev1alpha1.NodeRef{
				Name: name,
				UID:  types.UID(nodeUID),
			},
			Resources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			},
		},
	}
}

func makeMirrorPod(ns, name, uid, nodeName, cpu, mem string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			UID:       types.UID(uid),
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Containers: []corev1.Container{
				{
					Name:  "placeholder",
					Image: DefaultPlaceholderImage,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse(cpu),
							corev1.ResourceMemory: resource.MustParse(mem),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

func TestReconcile_WritesManifestAndBecomesReadyWhenMirrorPodAccounted(t *testing.T) {
	staticDir := t.TempDir()
	node := makeLocalNode("node-uid-1")
	sn := makeSandboxNode(testNodeName, "node-uid-1", "2", "4096Mi")

	r, cli := newFakeReconciler(t, staticDir, node, sn)
	ctx := context.Background()

	// 1st reconcile: writes static Pod manifest, Mirror Pod not yet present -> Ready=False.
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker-1"}})
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, res.RequeueAfter)

	manifestBytes, err := os.ReadFile(r.Placeholder.ManifestPath())
	require.NoError(t, err)
	var rendered corev1.Pod
	require.NoError(t, yaml.Unmarshal(manifestBytes, &rendered))
	assert.Equal(t, DefaultPlaceholderPodName, rendered.Name)
	assert.Equal(t, DefaultPlaceholderNamespace, rendered.Namespace)
	assert.Equal(t, DefaultPlaceholderPriorityClassName, rendered.Spec.PriorityClassName)
	assert.True(t, rendered.Spec.HostNetwork)
	require.NotNil(t, rendered.Spec.AutomountServiceAccountToken)
	assert.False(t, *rendered.Spec.AutomountServiceAccountToken)
	require.Len(t, rendered.Spec.Containers, 1)
	assert.Equal(t, int64(2000), rendered.Spec.Containers[0].Resources.Requests.Cpu().MilliValue())
	assert.Equal(t, int64(4096*1024*1024), rendered.Spec.Containers[0].Resources.Requests.Memory().Value())
	assert.Empty(t, rendered.Spec.Containers[0].Resources.Limits)

	updatedSN := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "worker-1"}, updatedSN))
	assert.Empty(t, updatedSN.Status.Allocatable)
	assert.Nil(t, updatedSN.Status.PlaceholderPodRef)
	assert.NotNil(t, updatedSN.Status.LastReportedAt)
	assert.Equal(t, int64(0), updatedSN.Status.CommittedResources.Cpu().MilliValue())
	assert.Equal(t, int64(0), updatedSN.Status.CommittedResources.Memory().Value())
	cond := apimeta.FindStatusCondition(updatedSN.Status.Conditions, ConditionTypeReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, ReasonPlaceholderPending, cond.Reason)

	// Simulate kubelet publishing the Mirror Pod (even in Pending phase, scheduler accounts bound pods).
	mirror := makeMirrorPod(DefaultPlaceholderNamespace, "agentcube-placeholder-worker-1", "pod-uid-1", "worker-1", "2", "4096Mi", corev1.PodPending)
	require.NoError(t, cli.Create(ctx, mirror))

	// 2nd reconcile: Mirror Pod matches -> Ready=True, allocatable populated, placeholderPodRef set.
	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker-1"}})
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, res.RequeueAfter)

	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "worker-1"}, updatedSN))
	assert.Equal(t, int64(2000), updatedSN.Status.Allocatable.Cpu().MilliValue())
	assert.Equal(t, int64(4096*1024*1024), updatedSN.Status.Allocatable.Memory().Value())
	assert.Equal(t, int64(0), updatedSN.Status.CommittedResources.Cpu().MilliValue())
	assert.Equal(t, int64(0), updatedSN.Status.CommittedResources.Memory().Value())
	require.NotNil(t, updatedSN.Status.PlaceholderPodRef)
	assert.Equal(t, runtimev1alpha1.PlaceholderPodRef{
		Namespace: DefaultPlaceholderNamespace,
		Name:      "agentcube-placeholder-worker-1",
		UID:       types.UID("pod-uid-1"),
	}, *updatedSN.Status.PlaceholderPodRef)
	cond = apimeta.FindStatusCondition(updatedSN.Status.Conditions, ConditionTypeReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, ReasonPlaceholderAccounted, cond.Reason)
}

func TestReconcile_MirrorPodMismatchStaysNotReady(t *testing.T) {
	staticDir := t.TempDir()
	node := makeLocalNode("node-uid-1")
	sn := makeSandboxNode(testNodeName, "node-uid-1", "2", "4096Mi")
	// Mirror Pod has old/mismatched requests.
	mirror := makeMirrorPod(DefaultPlaceholderNamespace, "agentcube-placeholder-worker-1", "pod-uid-old", testNodeName, "1", "2048Mi", corev1.PodRunning)

	r, cli := newFakeReconciler(t, staticDir, node, sn, mirror)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker-1"}})
	require.NoError(t, err)

	updatedSN := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "worker-1"}, updatedSN))
	assert.Empty(t, updatedSN.Status.Allocatable)
	require.NotNil(t, updatedSN.Status.PlaceholderPodRef)
	assert.Equal(t, types.UID("pod-uid-old"), updatedSN.Status.PlaceholderPodRef.UID)
	cond := apimeta.FindStatusCondition(updatedSN.Status.Conditions, ConditionTypeReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, ReasonPlaceholderMismatch, cond.Reason)
}

func TestReconcile_NodeUIDMismatchRemovesManifestAndIgnoresStatus(t *testing.T) {
	staticDir := t.TempDir()
	node := makeLocalNode("new-node-uid")
	sn := makeSandboxNode(testNodeName, "old-node-uid", "2", "4096Mi")

	r, cli := newFakeReconciler(t, staticDir, node, sn)
	// Pre-create a stale manifest on disk.
	_, err := EnsureManifest(r.Placeholder, "worker-1", "old-node-uid", sn.Spec.Resources)
	require.NoError(t, err)
	require.FileExists(t, r.Placeholder.ManifestPath())

	ctx := context.Background()
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker-1"}})
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.NoFileExists(t, r.Placeholder.ManifestPath())

	// Status should remain untouched because the SandboxNode belongs to another node UID.
	updatedSN := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "worker-1"}, updatedSN))
	assert.Nil(t, updatedSN.Status.LastReportedAt)
}

func TestReconcile_SandboxNodeDeletedRemovesManifest(t *testing.T) {
	staticDir := t.TempDir()
	node := makeLocalNode("node-uid-1")
	r, _ := newFakeReconciler(t, staticDir, node)

	resList := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("2048Mi"),
	}
	_, err := EnsureManifest(r.Placeholder, "worker-1", "node-uid-1", resList)
	require.NoError(t, err)
	require.FileExists(t, r.Placeholder.ManifestPath())

	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker-1"}})
	require.NoError(t, err)
	assert.NoFileExists(t, r.Placeholder.ManifestPath())
}

func TestEnsureManifest_IdempotentAndRuntimeClass(t *testing.T) {
	staticDir := t.TempDir()
	cfg := PlaceholderConfig{
		StaticPodDir:     staticDir,
		Namespace:        DefaultPlaceholderNamespace,
		PodName:          DefaultPlaceholderPodName,
		Image:            DefaultPlaceholderImage,
		RuntimeClassName: "placeholder",
	}
	resList := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("3949Mi"),
	}

	written, err := EnsureManifest(cfg, "worker-1", "uid-1", resList)
	require.NoError(t, err)
	assert.True(t, written)

	// Second call with identical inputs should not rewrite the file.
	written, err = EnsureManifest(cfg, "worker-1", "uid-1", resList)
	require.NoError(t, err)
	assert.False(t, written)

	raw, err := os.ReadFile(cfg.ManifestPath())
	require.NoError(t, err)
	var pod corev1.Pod
	require.NoError(t, yaml.Unmarshal(raw, &pod))
	require.NotNil(t, pod.Spec.RuntimeClassName)
	assert.Equal(t, "placeholder", *pod.Spec.RuntimeClassName)
}
