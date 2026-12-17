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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, runtimev1alpha1.AddToScheme(scheme))
	return scheme
}

func newFakeReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	scheme := newTestScheme(t)
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&runtimev1alpha1.SandboxPool{}, &runtimev1alpha1.SandboxNode{}).
		WithIndex(&corev1.Pod{}, PodNodeNameField, func(obj client.Object) []string {
			pod, ok := obj.(*corev1.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}).
		Build()
	return &Reconciler{
		Client: cli,
		Scheme: scheme,
	}, cli
}

func makeNode(name, uid, cpu, mem string, ready, unschedulable bool, lbls map[string]string) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			UID:    types.UID(uid),
			Labels: lbls,
		},
		Spec: corev1.NodeSpec{
			Unschedulable: unschedulable,
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			},
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: status,
				},
			},
		},
	}
}

func makeBoundPod(name, nodeName, cpu, mem string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Containers: []corev1.Container{
				{
					Name: "app",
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

func mustBytes(s string) int64 {
	q := resource.MustParse(s)
	return q.Value()
}

func TestReconcile_GreedySplitAcrossMultipleNodes(t *testing.T) {
	// Matches the design doc example:
	// Pool budget: 10 CPU / 40 GiB, default maxNodeShare 25%.
	// Node A: allocatable 32 CPU / 128 GiB (cap 8 CPU / 32 GiB), used 27 CPU / 98 GiB -> free 5 CPU / 30 GiB -> 80% = 4 CPU / 24 GiB.
	// Node B: allocatable 32 CPU / 128 GiB (cap 8 CPU / 32 GiB), used 0 -> free 32 CPU / 128 GiB -> remaining 6 CPU / 16 GiB.
	// Node C: allocatable 32 CPU / 128 GiB -> budget exhausted, should not get a SandboxNode.
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       runtimev1alpha1.DefaultSandboxPoolName,
			UID:        types.UID("pool-uid"),
			Generation: 1,
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("40Gi"),
			},
		},
	}

	nodeA := makeNode("node-a", "uid-a", "32", "128Gi", true, false, nil)
	nodeB := makeNode("node-b", "uid-b", "32", "128Gi", true, false, nil)
	nodeC := makeNode("node-c", "uid-c", "32", "128Gi", true, false, nil)
	podOnA := makeBoundPod("busy-a", "node-a", "27", "98Gi", corev1.PodRunning)
	// Terminal pods should be ignored.
	succeededOnB := makeBoundPod("done-b", "node-b", "30", "120Gi", corev1.PodSucceeded)

	r, cli := newFakeReconciler(t, pool, nodeC, nodeA, nodeB, podOnA, succeededOnB)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	// Verify SandboxNodes created for node-a and node-b only.
	snList := &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	require.Len(t, snList.Items, 2)

	snA := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "node-a"}, snA))
	assert.Equal(t, runtimev1alpha1.NodeRef{Name: "node-a", UID: "uid-a"}, snA.Spec.NodeRef)
	assert.Equal(t, int64(4000), snA.Spec.Resources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("24Gi"), snA.Spec.Resources.Memory().Value())

	snB := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "node-b"}, snB))
	assert.Equal(t, runtimev1alpha1.NodeRef{Name: "node-b", UID: "uid-b"}, snB.Spec.NodeRef)
	assert.Equal(t, int64(6000), snB.Spec.Resources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("16Gi"), snB.Spec.Resources.Memory().Value())

	// Verify pool status.
	updatedPool := &runtimev1alpha1.SandboxPool{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Equal(t, int64(1), updatedPool.Status.ObservedGeneration)
	assert.Nil(t, updatedPool.Status.PendingAllocation)
	assert.Equal(t, int64(10000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("40Gi"), updatedPool.Status.AllocatedResources.Memory().Value())

	// Second reconcile must be idempotent.
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)
	snList = &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	assert.Len(t, snList.Items, 2)
}

func TestReconcile_NodeFilteringAndMinNodeResources(t *testing.T) {
	maxShare := int32(50)
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name: runtimev1alpha1.DefaultSandboxPoolName,
			UID:  types.UID("pool-uid"),
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("20Gi"),
			},
			MaxNodeShare: &maxShare,
			MinNodeResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
			NodeSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"pool": "sandbox"},
			},
		},
	}

	now := metav1.Now()
	// Eligible node with 8 CPU / 16 GiB -> 50% cap = 4 CPU / 8 GiB.
	goodNode := makeNode("node-good", "uid-good", "8", "16Gi", true, false, map[string]string{"pool": "sandbox"})
	// Below minNodeResources (2 CPU / 4 GiB -> 50% cap = 1 CPU / 2 GiB).
	smallNode := makeNode("node-small", "uid-small", "2", "4Gi", true, false, map[string]string{"pool": "sandbox"})
	// Wrong label.
	wrongLabel := makeNode("node-wrong-label", "uid-wl", "16", "32Gi", true, false, map[string]string{"pool": "other"})
	// Not ready.
	notReady := makeNode("node-not-ready", "uid-nr", "16", "32Gi", false, false, map[string]string{"pool": "sandbox"})
	// Cordoned.
	cordoned := makeNode("node-cordoned", "uid-cd", "16", "32Gi", true, true, map[string]string{"pool": "sandbox"})
	// Deleting.
	deleting := makeNode("node-deleting", "uid-del", "16", "32Gi", true, false, map[string]string{"pool": "sandbox"})
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test.finalizer"}

	r, cli := newFakeReconciler(t, pool, goodNode, smallNode, wrongLabel, notReady, cordoned, deleting)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	snList := &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	require.Len(t, snList.Items, 1)
	assert.Equal(t, "node-good", snList.Items[0].Name)
	assert.Equal(t, int64(4000), snList.Items[0].Spec.Resources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("8Gi"), snList.Items[0].Spec.Resources.Memory().Value())
}

func TestReconcile_ResumePendingAllocationWithoutDoubleBooking(t *testing.T) {
	// Simulate controller restart after booking 4 CPU / 8 GiB for node-a, before SandboxNode was created.
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name: runtimev1alpha1.DefaultSandboxPoolName,
			UID:  types.UID("pool-uid"),
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("16Gi"),
			},
		},
		Status: runtimev1alpha1.SandboxPoolStatus{
			AllocatedResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
			PendingAllocation: &runtimev1alpha1.PendingAllocation{
				NodeRef: runtimev1alpha1.NodeRef{
					Name: "node-a",
					UID:  "uid-a",
				},
				SandboxNodeName: "node-a",
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
	}

	nodeA := makeNode("node-a", "uid-a", "16", "32Gi", true, false, nil)
	nodeB := makeNode("node-b", "uid-b", "16", "32Gi", true, false, nil)

	r, cli := newFakeReconciler(t, pool, nodeA, nodeB)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	// node-a should be created from pendingAllocation, node-b gets the remaining 4 CPU / 8 GiB.
	snList := &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	require.Len(t, snList.Items, 2)

	updatedPool := &runtimev1alpha1.SandboxPool{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Nil(t, updatedPool.Status.PendingAllocation)
	assert.Equal(t, int64(8000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("16Gi"), updatedPool.Status.AllocatedResources.Memory().Value())
}

func TestReconcile_RollbackPendingAllocationWhenNodeGone(t *testing.T) {
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name: runtimev1alpha1.DefaultSandboxPoolName,
			UID:  types.UID("pool-uid"),
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
		},
		Status: runtimev1alpha1.SandboxPoolStatus{
			AllocatedResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
			PendingAllocation: &runtimev1alpha1.PendingAllocation{
				NodeRef: runtimev1alpha1.NodeRef{
					Name: "node-gone",
					UID:  "uid-gone",
				},
				SandboxNodeName: "node-gone",
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
	}

	nodeB := makeNode("node-b", "uid-b", "16", "32Gi", true, false, nil)
	r, cli := newFakeReconciler(t, pool, nodeB)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	// node-gone budget was rolled back and re-allocated to node-b.
	snB := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "node-b"}, snB))
	assert.Equal(t, int64(4000), snB.Spec.Resources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("8Gi"), snB.Spec.Resources.Memory().Value())

	updatedPool := &runtimev1alpha1.SandboxPool{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Nil(t, updatedPool.Status.PendingAllocation)
	assert.Equal(t, int64(4000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
}

func TestReconcile_RejectsNonDefaultName(t *testing.T) {
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "custom-pool",
			Generation: 1,
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
		},
	}
	nodeA := makeNode("node-a", "uid-a", "16", "32Gi", true, false, nil)
	r, cli := newFakeReconciler(t, pool, nodeA)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "custom-pool"}})
	require.NoError(t, err)

	snList := &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	assert.Empty(t, snList.Items)

	updated := &runtimev1alpha1.SandboxPool{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "custom-pool"}, updated))
	require.Len(t, updated.Status.Conditions, 1)
	assert.Equal(t, metav1.ConditionFalse, updated.Status.Conditions[0].Status)
	assert.Equal(t, ReasonInvalidName, updated.Status.Conditions[0].Reason)
}

func TestEffectivePodRequests_InitAndSidecar(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:          "sidecar",
					RestartPolicy: &always,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
				{
					Name: "init-heavy",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	// Regular + sidecar: CPU 1500m, Mem 3Gi.
	// Init peak (sidecar + init-heavy): CPU 2500m, Mem 1.5Gi.
	// Effective: CPU 2500m, Mem 3Gi.
	cpuMilli, memBytes := effectivePodRequests(pod)
	assert.Equal(t, int64(2500), cpuMilli)
	assert.Equal(t, mustBytes("3Gi"), memBytes)
}

func TestCalculateNodeAllocation_RoundsMemoryDownToMiB(t *testing.T) {
	cfg := &validatedPoolConfig{
		totalCPU:     4000,
		totalMem:     mustBytes("12Gi"),
		maxNodeShare: 25,
		minNodeCPU:   1000,
		minNodeMem:   mustBytes("2Gi"),
	}
	// 16176084Ki * 25% = 4044021Ki = 3949.239Mi -> rounded down to 3949Mi.
	nodeAlloc := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("16176084Ki"),
	}

	alloc, ok := calculateNodeAllocation(nodeAlloc, 0, 0, cfg.totalCPU, cfg.totalMem, cfg)
	require.True(t, ok)
	assert.Equal(t, "1", alloc.Cpu().String())
	assert.Equal(t, "3949Mi", alloc.Memory().String())
}

func TestReconcile_NewEligibleNodeReceivesRemainingBudget(t *testing.T) {
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       runtimev1alpha1.DefaultSandboxPoolName,
			UID:        types.UID("pool-uid"),
			Generation: 1,
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("3"),
				corev1.ResourceMemory: resource.MustParse("10Gi"),
			},
		},
	}

	// Initially only node-a and node-b exist (each 4 CPU / 16Gi -> 25% cap = 1 CPU / 4Gi).
	// Remaining pool budget after first reconcile: 1 CPU / 2Gi.
	nodeA := makeNode("node-a", "uid-a", "4", "16Gi", true, false, nil)
	nodeB := makeNode("node-b", "uid-b", "4", "16Gi", true, false, nil)
	r, cli := newFakeReconciler(t, pool, nodeA, nodeB)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	snList := &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	require.Len(t, snList.Items, 2)

	updatedPool := &runtimev1alpha1.SandboxPool{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Equal(t, int64(2000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("8Gi"), updatedPool.Status.AllocatedResources.Memory().Value())

	// A new eligible node joins the cluster -> next reconcile allocates the remaining 1 CPU / 2Gi to node-c.
	nodeC := makeNode("node-c", "uid-c", "4", "16Gi", true, false, nil)
	require.NoError(t, cli.Create(ctx, nodeC))

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	snC := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "node-c"}, snC))
	assert.Equal(t, runtimev1alpha1.NodeRef{Name: "node-c", UID: "uid-c"}, snC.Spec.NodeRef)
	assert.Equal(t, int64(1000), snC.Spec.Resources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("2Gi"), snC.Spec.Resources.Memory().Value())

	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Equal(t, int64(3000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("10Gi"), updatedPool.Status.AllocatedResources.Memory().Value())
}

func TestEnqueueDefaultPoolForNode_FiltersByNodeSelector(t *testing.T) {
	ctx := context.Background()

	// 1. No SandboxPool exists -> should not enqueue.
	matchingNode := makeNode("worker-1", "uid-1", "4", "16Gi", true, false, map[string]string{"pool": "sandbox"})
	nonMatchingNode := makeNode("control-plane", "uid-cp", "4", "16Gi", true, false, map[string]string{"node-role.kubernetes.io/control-plane": ""})
	rNoPool, _ := newFakeReconciler(t, matchingNode, nonMatchingNode)
	assert.Empty(t, rNoPool.enqueueDefaultPoolForNode(ctx, matchingNode))

	// 2. SandboxPool with nodeSelector -> only matching nodes enqueue.
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name: runtimev1alpha1.DefaultSandboxPoolName,
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("16Gi"),
			},
			NodeSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"pool": "sandbox"},
			},
		},
	}
	r, _ := newFakeReconciler(t, pool, matchingNode, nonMatchingNode)

	reqs := r.enqueueDefaultPoolForNode(ctx, matchingNode)
	require.Len(t, reqs, 1)
	assert.Equal(t, runtimev1alpha1.DefaultSandboxPoolName, reqs[0].Name)

	assert.Empty(t, r.enqueueDefaultPoolForNode(ctx, nonMatchingNode))

	// 3. Non-matching node with an in-flight PendingAllocation still enqueues so it can be rolled back.
	poolWithPending := pool.DeepCopy()
	poolWithPending.Status.PendingAllocation = &runtimev1alpha1.PendingAllocation{
		NodeRef:         runtimev1alpha1.NodeRef{Name: nonMatchingNode.Name, UID: nonMatchingNode.UID},
		SandboxNodeName: nonMatchingNode.Name,
	}
	rPending, _ := newFakeReconciler(t, poolWithPending, nonMatchingNode)
	reqs = rPending.enqueueDefaultPoolForNode(ctx, nonMatchingNode)
	require.Len(t, reqs, 1)
	assert.Equal(t, runtimev1alpha1.DefaultSandboxPoolName, reqs[0].Name)

	// 4. Non-matching node that still has an existing SandboxNode enqueues so its budget can be reclaimed.
	staleSN := &runtimev1alpha1.SandboxNode{
		ObjectMeta: metav1.ObjectMeta{Name: nonMatchingNode.Name},
		Spec: runtimev1alpha1.SandboxNodeSpec{
			NodeRef: runtimev1alpha1.NodeRef{Name: nonMatchingNode.Name, UID: nonMatchingNode.UID},
			Resources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("2Gi"),
			},
		},
	}
	rStale, _ := newFakeReconciler(t, pool, nonMatchingNode, staleSN)
	reqs = rStale.enqueueDefaultPoolForNode(ctx, nonMatchingNode)
	require.Len(t, reqs, 1)
	assert.Equal(t, runtimev1alpha1.DefaultSandboxPoolName, reqs[0].Name)
}

func TestReconcile_ReclaimsBudgetWhenNodeDeletedOrUnmatched(t *testing.T) {
	pool := &runtimev1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       runtimev1alpha1.DefaultSandboxPoolName,
			UID:        types.UID("pool-uid"),
			Generation: 1,
		},
		Spec: runtimev1alpha1.SandboxPoolSpec{
			TotalResources: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
			NodeSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"pool": "sandbox"},
			},
		},
	}

	// Each node is 4 CPU / 16Gi -> 25% cap = 1 CPU / 4Gi.
	// Initially node-a and node-b take the full 2 CPU / 8Gi; node-c gets nothing.
	nodeA := makeNode("node-a", "uid-a", "4", "16Gi", true, false, map[string]string{"pool": "sandbox"})
	nodeB := makeNode("node-b", "uid-b", "4", "16Gi", true, false, map[string]string{"pool": "sandbox"})
	nodeC := makeNode("node-c", "uid-c", "4", "16Gi", true, false, map[string]string{"pool": "sandbox"})
	r, cli := newFakeReconciler(t, pool, nodeA, nodeB, nodeC)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	snList := &runtimev1alpha1.SandboxNodeList{}
	require.NoError(t, cli.List(ctx, snList))
	require.Len(t, snList.Items, 2)

	// 1. Delete node-a -> SandboxNode/node-a is deleted, budget reclaimed, and node-c gets 1 CPU / 4Gi.
	require.NoError(t, cli.Delete(ctx, nodeA))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	require.True(t, apierrors.IsNotFound(cli.Get(ctx, types.NamespacedName{Name: "node-a"}, &runtimev1alpha1.SandboxNode{})))
	snC := &runtimev1alpha1.SandboxNode{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "node-c"}, snC))
	assert.Equal(t, int64(1000), snC.Spec.Resources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("4Gi"), snC.Spec.Resources.Memory().Value())

	updatedPool := &runtimev1alpha1.SandboxPool{}
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Equal(t, int64(2000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("8Gi"), updatedPool.Status.AllocatedResources.Memory().Value())

	// 2. Remove matching label from node-b -> SandboxNode/node-b is deleted and budget drops to 1 CPU / 4Gi.
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "node-b"}, nodeB))
	nodeB.Labels = map[string]string{"pool": "other"}
	require.NoError(t, cli.Update(ctx, nodeB))

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)

	require.True(t, apierrors.IsNotFound(cli.Get(ctx, types.NamespacedName{Name: "node-b"}, &runtimev1alpha1.SandboxNode{})))
	require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: "default"}, updatedPool))
	assert.Equal(t, int64(1000), updatedPool.Status.AllocatedResources.Cpu().MilliValue())
	assert.Equal(t, mustBytes("4Gi"), updatedPool.Status.AllocatedResources.Memory().Value())
}
