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

// SandboxPoolNameDefault is the v1 VM pool identifier.
const SandboxPoolNameDefault = "default"

// NodeRef identifies a physical Kubernetes Node by name.
type NodeRef struct {
	// Name is the name of the Kubernetes Node.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

// SandboxNode represents a sandbox resource reservation slice on a physical Kubernetes Node.
// It is created and managed by the sandbox-pool-controller, one per selected physical Node.
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Node",type="string",JSONPath=".spec.nodeRef.name"
// +kubebuilder:printcolumn:name="NodeIP",type="string",JSONPath=".status.nodeIP"
// +kubebuilder:printcolumn:name="CPU",type="string",JSONPath=".spec.resources.cpu"
// +kubebuilder:printcolumn:name="Memory",type="string",JSONPath=".spec.resources.memory"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type SandboxNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec defines the target physical node and desired reservation quota.
	Spec SandboxNodeSpec `json:"spec"`

	// Status reports the node-observed reservation capacity and sandbox commitments.
	Status SandboxNodeStatus `json:"status,omitempty"`
}

// SandboxNodeSpec defines the desired state of SandboxNode.
type SandboxNodeSpec struct {
	// NodeRef binds this SandboxNode to a specific physical Kubernetes Node.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeRef is immutable"
	NodeRef NodeRef `json:"nodeRef"`

	// Resources is the desired CPU and memory reservation for the placeholder Pod.
	// +kubebuilder:validation:Required
	Resources corev1.ResourceList `json:"resources"`
}

// PlaceholderPodRef identifies the current Mirror Pod representing the reservation.
type PlaceholderPodRef struct {
	// Namespace is the namespace of the Mirror Pod.
	Namespace string `json:"namespace"`

	// Name is the name of the Mirror Pod.
	Name string `json:"name"`

	// UID is the UID of the Mirror Pod.
	UID types.UID `json:"uid"`
}

// SandboxNodeStatus represents the observed state of SandboxNode reported by sandbox-manager.
type SandboxNodeStatus struct {
	// NodeIP is the primary IP address of the physical Kubernetes Node, used with
	// sandbox-manager's NodePort to invoke node-local sandbox APIs.
	// +optional
	NodeIP string `json:"nodeIP,omitempty"`

	// Allocatable is the effective CPU and memory capacity available to sandboxes on this node.
	// +optional
	Allocatable corev1.ResourceList `json:"allocatable,omitempty"`

	// CommittedResources is the snapshot of CPU and memory committed to sandboxes.
	// +optional
	CommittedResources corev1.ResourceList `json:"committedResources,omitempty"`

	// PlaceholderPodRef points to the current Mirror Pod for debugging and visibility.
	// +optional
	PlaceholderPodRef *PlaceholderPodRef `json:"placeholderPodRef,omitempty"`

	// Conditions report node readiness and resize state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastReportedAt is the timestamp of the most recent status update from sandbox-manager.
	// +optional
	LastReportedAt *metav1.Time `json:"lastReportedAt,omitempty"`
}

// SandboxNodeList contains a list of SandboxNode.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
type SandboxNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxNode `json:"items"`
}
