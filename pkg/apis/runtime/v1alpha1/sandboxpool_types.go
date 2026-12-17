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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// DefaultSandboxPoolName is the only permitted name for the singleton SandboxPool.
	DefaultSandboxPoolName = "default"

	// DefaultMaxNodeShare is the default per-node maximum share percentage (25%).
	DefaultMaxNodeShare int32 = 25

	// DefaultMinNodeCPU is the default minimum CPU allocation per SandboxNode.
	DefaultMinNodeCPU = "1"

	// DefaultMinNodeMemory is the default minimum memory allocation per SandboxNode.
	DefaultMinNodeMemory = "2Gi"
)

// SandboxPool defines the cluster-wide resource reservation ceiling for sandboxes.
// It is a cluster-scoped singleton named "default".
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="SandboxPool name must be 'default'"
// +kubebuilder:printcolumn:name="TotalCPU",type="string",JSONPath=".spec.totalResources.cpu"
// +kubebuilder:printcolumn:name="TotalMem",type="string",JSONPath=".spec.totalResources.memory"
// +kubebuilder:printcolumn:name="AllocCPU",type="string",JSONPath=".status.allocatedResources.cpu"
// +kubebuilder:printcolumn:name="AllocMem",type="string",JSONPath=".status.allocatedResources.memory"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type SandboxPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec defines the desired reservation budget and node allocation constraints.
	Spec SandboxPoolSpec `json:"spec"`

	// Status reports the controller-observed budget allocation state.
	Status SandboxPoolStatus `json:"status,omitempty"`
}

// SandboxPoolSpec defines the desired state of SandboxPool.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="SandboxPool spec is immutable in day 1"
type SandboxPoolSpec struct {
	// TotalResources is the cluster-wide reservation ceiling.
	// In v1 only cpu and memory are supported, and both are required and must be positive.
	// +kubebuilder:validation:Required
	TotalResources corev1.ResourceList `json:"totalResources"`

	// NodeSelector restricts which physical nodes can receive new reservations.
	// When omitted or empty, all physical nodes are eligible.
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, size(e.key) > 0 && ((e.operator in ['In', 'NotIn'] && has(e.values) && size(e.values) > 0) || (e.operator in ['Exists', 'DoesNotExist'] && (!has(e.values) || size(e.values) == 0))))",message="each matchExpression must have a non-empty key, valid operator (In, NotIn, Exists, DoesNotExist), non-empty values for In/NotIn, and no values for Exists/DoesNotExist"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchLabels) || self.matchLabels.all(k, size(k) > 0 && size(k) <= 317 && size(self.matchLabels[k]) <= 63)",message="matchLabels keys must be non-empty (<= 317 chars) and values <= 63 chars"
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// MaxNodeShare is the maximum percentage (1-100) of each physical node's allocatable
	// CPU and memory that may be reserved. Defaults to 25.
	// +kubebuilder:default=25
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxNodeShare *int32 `json:"maxNodeShare,omitempty"`

	// MinNodeResources is the minimum absolute CPU and memory budget for an initial
	// SandboxNode allocation. Defaults to 1 CPU / 2Gi memory.
	// +optional
	MinNodeResources corev1.ResourceList `json:"minNodeResources,omitempty"`
}

// PendingAllocation records an in-flight initial SandboxNode allocation whose budget
// has already been booked in AllocatedResources.
type PendingAllocation struct {
	// NodeRef identifies the target physical Node.
	NodeRef NodeRef `json:"nodeRef"`

	// SandboxNodeName is the deterministic name of the SandboxNode to create.
	SandboxNodeName string `json:"sandboxNodeName"`

	// Resources is the CPU and memory budget booked for this allocation.
	Resources corev1.ResourceList `json:"resources"`
}

// SandboxPoolStatus represents the observed state of SandboxPool.
type SandboxPoolStatus struct {
	// ObservedGeneration is the most recent generation processed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// AllocatedResources is the total CPU and memory budget allocated to SandboxNodes,
	// including any in-flight PendingAllocation.
	// +optional
	AllocatedResources corev1.ResourceList `json:"allocatedResources,omitempty"`

	// PendingAllocation tracks a booked but not yet finalized SandboxNode creation
	// so controller restarts resume without double-booking budget.
	// +optional
	PendingAllocation *PendingAllocation `json:"pendingAllocation,omitempty"`

	// Conditions report pool reconciliation status and allocation issues.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NodeRef uniquely binds a SandboxNode or PendingAllocation to a physical Kubernetes Node.
type NodeRef struct {
	// Name is the physical Kubernetes Node name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// UID is the physical Kubernetes Node UID.
	// +kubebuilder:validation:Required
	UID types.UID `json:"uid"`
}

// SandboxPoolList contains a list of SandboxPool.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
type SandboxPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxPool `json:"items"`
}
