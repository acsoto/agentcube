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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
)

const (
	// DefaultFreeResourcePercent caps each node's allocation to 80% of its estimated free resources.
	DefaultFreeResourcePercent int64 = 80

	// memoryUnitBytes is the base allocation unit for memory (1 MiB).
	memoryUnitBytes int64 = 1024 * 1024

	// PodNodeNameField is the field indexer key for Pod.spec.nodeName.
	PodNodeNameField = "spec.nodeName"

	// ConditionTypeReady indicates whether the SandboxPool has been reconciled cleanly.
	ConditionTypeReady = "Ready"

	// ReasonReconciled indicates the pool reconciliation completed without spec errors.
	ReasonReconciled = "Reconciled"
	// ReasonInvalidName indicates a SandboxPool with a name other than "default".
	ReasonInvalidName = "InvalidName"
	// ReasonInvalidSpec indicates an invalid SandboxPool specification.
	ReasonInvalidSpec = "InvalidSpec"
)

type validatedPoolConfig struct {
	totalCPU     int64
	totalMem     int64
	maxNodeShare int64
	minNodeCPU   int64
	minNodeMem   int64
}

func validatePoolSpec(spec *runtimev1alpha1.SandboxPoolSpec) (*validatedPoolConfig, error) {
	totalCPU, totalMem, err := validateCPUAndMemoryRequired("spec.totalResources", spec.TotalResources)
	if err != nil {
		return nil, err
	}

	maxShare := runtimev1alpha1.DefaultMaxNodeShare
	if spec.MaxNodeShare != nil {
		maxShare = *spec.MaxNodeShare
	}
	if maxShare < 1 || maxShare > 100 {
		return nil, fmt.Errorf("spec.maxNodeShare must be between 1 and 100, got %d", maxShare)
	}

	minCPU, minMem, err := resolveMinNodeResources(spec.MinNodeResources, totalCPU, totalMem)
	if err != nil {
		return nil, err
	}

	return &validatedPoolConfig{
		totalCPU:     totalCPU,
		totalMem:     totalMem,
		maxNodeShare: int64(maxShare),
		minNodeCPU:   minCPU,
		minNodeMem:   minMem,
	}, nil
}

func validateCPUAndMemoryRequired(field string, rl corev1.ResourceList) (int64, int64, error) {
	if err := validateSupportedResourceNames(field, rl); err != nil {
		return 0, 0, err
	}
	cpuQ, ok := rl[corev1.ResourceCPU]
	if !ok || cpuQ.MilliValue() <= 0 {
		return 0, 0, fmt.Errorf("%s.cpu is required and must be positive", field)
	}
	memQ, ok := rl[corev1.ResourceMemory]
	if !ok || memQ.Value() <= 0 {
		return 0, 0, fmt.Errorf("%s.memory is required and must be positive", field)
	}
	return cpuQ.MilliValue(), memQ.Value(), nil
}

func resolveMinNodeResources(rl corev1.ResourceList, totalCPU, totalMem int64) (int64, int64, error) {
	if err := validateSupportedResourceNames("spec.minNodeResources", rl); err != nil {
		return 0, 0, err
	}

	defaultMinCPU := resource.MustParse(runtimev1alpha1.DefaultMinNodeCPU)
	minCPU := defaultMinCPU.MilliValue()
	if q, ok := rl[corev1.ResourceCPU]; ok {
		minCPU = q.MilliValue()
	}
	defaultMinMem := resource.MustParse(runtimev1alpha1.DefaultMinNodeMemory)
	minMem := defaultMinMem.Value()
	if q, ok := rl[corev1.ResourceMemory]; ok {
		minMem = q.Value()
	}

	if minCPU <= 0 {
		return 0, 0, fmt.Errorf("spec.minNodeResources.cpu must be positive")
	}
	if minMem <= 0 {
		return 0, 0, fmt.Errorf("spec.minNodeResources.memory must be positive")
	}
	if minCPU > totalCPU {
		return 0, 0, fmt.Errorf("spec.minNodeResources.cpu (%dm) exceeds spec.totalResources.cpu (%dm)", minCPU, totalCPU)
	}
	if minMem > totalMem {
		return 0, 0, fmt.Errorf("spec.minNodeResources.memory (%d) exceeds spec.totalResources.memory (%d)", minMem, totalMem)
	}
	return minCPU, minMem, nil
}

func validateSupportedResourceNames(field string, rl corev1.ResourceList) error {
	for name := range rl {
		if name != corev1.ResourceCPU && name != corev1.ResourceMemory {
			return fmt.Errorf("%s only supports cpu and memory, got unsupported resource %q", field, name)
		}
	}
	return nil
}

func resourceListFromMilliAndBytes(cpuMilli, memBytes int64) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(cpuMilli, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(memBytes, resource.BinarySI),
	}
}

func cpuAndMemValues(rl corev1.ResourceList) (int64, int64) {
	if len(rl) == 0 {
		return 0, 0
	}
	var cpuMilli, memBytes int64
	if q, ok := rl[corev1.ResourceCPU]; ok {
		cpuMilli = q.MilliValue()
	}
	if q, ok := rl[corev1.ResourceMemory]; ok {
		memBytes = q.Value()
	}
	return cpuMilli, memBytes
}

func addResources(a, b corev1.ResourceList) corev1.ResourceList {
	aCPU, aMem := cpuAndMemValues(a)
	bCPU, bMem := cpuAndMemValues(b)
	return resourceListFromMilliAndBytes(aCPU+bCPU, aMem+bMem)
}

func subResourcesNonNegative(a, b corev1.ResourceList) corev1.ResourceList {
	aCPU, aMem := cpuAndMemValues(a)
	bCPU, bMem := cpuAndMemValues(b)
	return resourceListFromMilliAndBytes(max(0, aCPU-bCPU), max(0, aMem-bMem))
}

// calculateNodeAllocation computes the greedy CPU (millicores) and memory (MiB-aligned bytes)
// allocation for a single physical node. CPU is rounded down to millicores and memory to MiB.
func calculateNodeAllocation(
	nodeAllocatable corev1.ResourceList,
	nodeUsedCPU, nodeUsedMem int64,
	remainingPoolCPU, remainingPoolMem int64,
	cfg *validatedPoolConfig,
) (corev1.ResourceList, bool) {
	nodeAllocCPU, nodeAllocMem := cpuAndMemValues(nodeAllocatable)
	if nodeAllocCPU <= 0 || nodeAllocMem <= 0 {
		return nil, false
	}

	nodeFreeCPU := max(0, nodeAllocCPU-nodeUsedCPU)
	nodeFreeMem := max(0, nodeAllocMem-nodeUsedMem)

	nodeCapCPU := (nodeAllocCPU * cfg.maxNodeShare) / 100
	nodeCapMem := (nodeAllocMem * cfg.maxNodeShare) / 100

	freeLimitCPU := (nodeFreeCPU * DefaultFreeResourcePercent) / 100
	freeLimitMem := (nodeFreeMem * DefaultFreeResourcePercent) / 100

	allocCPU := min(nodeCapCPU, freeLimitCPU, remainingPoolCPU)
	allocMem := (min(nodeCapMem, freeLimitMem, remainingPoolMem) / memoryUnitBytes) * memoryUnitBytes

	if allocCPU < cfg.minNodeCPU || allocMem < cfg.minNodeMem {
		return nil, false
	}
	return resourceListFromMilliAndBytes(allocCPU, allocMem), true
}

// effectivePodRequests computes a bound Pod's effective CPU (millicores) and memory (bytes)
// requests following Kubernetes scheduler accounting rules.
func effectivePodRequests(pod *corev1.Pod) (int64, int64) {
	if pod == nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return 0, 0
	}

	var reqCPU, reqMem int64
	for i := range pod.Spec.Containers {
		cCPU, cMem := cpuAndMemValues(pod.Spec.Containers[i].Resources.Requests)
		reqCPU += cCPU
		reqMem += cMem
	}

	var sidecarCPU, sidecarMem int64
	var maxInitCPU, maxInitMem int64
	for i := range pod.Spec.InitContainers {
		ic := &pod.Spec.InitContainers[i]
		icCPU, icMem := cpuAndMemValues(ic.Resources.Requests)
		if ic.RestartPolicy != nil && *ic.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			reqCPU += icCPU
			reqMem += icMem
			sidecarCPU += icCPU
			sidecarMem += icMem
			maxInitCPU = max(maxInitCPU, sidecarCPU)
			maxInitMem = max(maxInitMem, sidecarMem)
		} else {
			maxInitCPU = max(maxInitCPU, sidecarCPU+icCPU)
			maxInitMem = max(maxInitMem, sidecarMem+icMem)
		}
	}

	effCPU := max(reqCPU, maxInitCPU)
	effMem := max(reqMem, maxInitMem)

	if pod.Spec.Resources != nil && len(pod.Spec.Resources.Requests) > 0 {
		podCPU, podMem := cpuAndMemValues(pod.Spec.Resources.Requests)
		if podCPU > 0 {
			effCPU = podCPU
		}
		if podMem > 0 {
			effMem = podMem
		}
	}

	if len(pod.Spec.Overhead) > 0 {
		ovCPU, ovMem := cpuAndMemValues(pod.Spec.Overhead)
		effCPU += ovCPU
		effMem += ovMem
	}

	return effCPU, effMem
}

func isNodeReady(node *corev1.Node) bool {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			return node.Status.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}
