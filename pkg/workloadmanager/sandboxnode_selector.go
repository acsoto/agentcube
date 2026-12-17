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
	"fmt"
	"math/rand/v2"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	cubelisters "github.com/volcano-sh/agentcube/client-go/listers/runtime/v1alpha1"
	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
)

const (
	defaultSandboxNodeStaleTimeout = 60 * time.Second
	sandboxNodeConditionReady      = "Ready"
)

// SandboxNodeGVR is the GroupVersionResource for cluster-scoped SandboxNode objects.
var SandboxNodeGVR = schema.GroupVersionResource{
	Group:    "runtime.agentcube.volcano.sh",
	Version:  "v1alpha1",
	Resource: "sandboxnodes",
}

// SandboxNodeLister provides read-only access to cached SandboxNode objects.
type SandboxNodeLister interface {
	List() ([]*runtimev1alpha1.SandboxNode, error)
	Get(name string) (*runtimev1alpha1.SandboxNode, error)
}

type typedSandboxNodeLister struct {
	lister cubelisters.SandboxNodeLister
}

func (l *typedSandboxNodeLister) List() ([]*runtimev1alpha1.SandboxNode, error) {
	if l == nil || l.lister == nil {
		return nil, nil
	}
	return l.lister.List(labels.Everything())
}

func (l *typedSandboxNodeLister) Get(name string) (*runtimev1alpha1.SandboxNode, error) {
	if l == nil || l.lister == nil {
		return nil, apierrors.NewNotFound(SandboxNodeGVR.GroupResource(), name)
	}
	return l.lister.Get(name)
}

type dynamicSandboxNodeLister struct {
	lister cache.GenericLister
}

func (l *dynamicSandboxNodeLister) List() ([]*runtimev1alpha1.SandboxNode, error) {
	if l == nil || l.lister == nil {
		return nil, nil
	}
	objs, err := l.lister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	nodes := make([]*runtimev1alpha1.SandboxNode, 0, len(objs))
	for _, obj := range objs {
		sn, err := unstructuredToSandboxNode(obj)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, sn)
	}
	return nodes, nil
}

func (l *dynamicSandboxNodeLister) Get(name string) (*runtimev1alpha1.SandboxNode, error) {
	if l == nil || l.lister == nil {
		return nil, apierrors.NewNotFound(SandboxNodeGVR.GroupResource(), name)
	}
	obj, err := l.lister.Get(name)
	if err != nil {
		return nil, err
	}
	return unstructuredToSandboxNode(obj)
}

func unstructuredToSandboxNode(obj runtime.Object) (*runtimev1alpha1.SandboxNode, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("unexpected SandboxNode object type %T", obj)
	}
	var sn runtimev1alpha1.SandboxNode
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &sn); err != nil {
		return nil, fmt.Errorf("convert unstructured SandboxNode %s: %w", u.GetName(), err)
	}
	return &sn, nil
}

// selectCandidateSandboxNodes filters SandboxNodes by readiness, heartbeat
// freshness, non-empty NodeIP, and sufficient remaining CPU/memory capacity,
// then returns a randomly shuffled slice of candidates.
func selectCandidateSandboxNodes(
	nodes []*runtimev1alpha1.SandboxNode,
	reqCPU resource.Quantity,
	reqMem resource.Quantity,
	staleTimeout time.Duration,
	now time.Time,
) []*runtimev1alpha1.SandboxNode {
	if staleTimeout <= 0 {
		staleTimeout = defaultSandboxNodeStaleTimeout
	}
	candidates := make([]*runtimev1alpha1.SandboxNode, 0, len(nodes))
	for _, node := range nodes {
		if !isSandboxNodeEligible(node, reqCPU, reqMem, staleTimeout, now) {
			continue
		}
		candidates = append(candidates, node)
	}
	rand.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})
	return candidates
}

func isSandboxNodeEligible(
	node *runtimev1alpha1.SandboxNode,
	reqCPU resource.Quantity,
	reqMem resource.Quantity,
	staleTimeout time.Duration,
	now time.Time,
) bool {
	if node == nil || node.Status.NodeIP == "" {
		return false
	}
	if !hasReadyConditionTrue(node.Status.Conditions) {
		return false
	}
	if node.Status.LastReportedAt == nil || now.Sub(node.Status.LastReportedAt.Time) > staleTimeout {
		return false
	}
	remCPU := remainingResource(node.Status.Allocatable, node.Status.CommittedResources, corev1.ResourceCPU)
	if remCPU.Cmp(reqCPU) < 0 {
		return false
	}
	remMem := remainingResource(node.Status.Allocatable, node.Status.CommittedResources, corev1.ResourceMemory)
	if remMem.Cmp(reqMem) < 0 {
		return false
	}
	return true
}

func hasReadyConditionTrue(conditions []metav1.Condition) bool {
	for _, c := range conditions {
		if c.Type == sandboxNodeConditionReady {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

func remainingResource(allocatable, committed corev1.ResourceList, name corev1.ResourceName) resource.Quantity {
	rem := allocatable[name].DeepCopy()
	if used, ok := committed[name]; ok {
		rem.Sub(used)
	}
	return rem
}
