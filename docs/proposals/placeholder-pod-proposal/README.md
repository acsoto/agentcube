---
title: Placeholder Pod Resource Pool API and Behavior
authors:
  - "@zhzhuang-zju"
reviewers:
  - TBD
approvers:
  - TBD
creation-date: 2026-12-11
last-updated: 2026-12-17
status: draft
tracking-issue: ""
---

# Placeholder Pod Resource Pool API and Behavior

## Summary

This proposal defines the Kubernetes APIs (`SandboxPool` and `SandboxNode`) and controller/node-agent behaviors for reserving node CPU and memory capacity via **Placeholder Static Pods**.

Rather than creating a Kubernetes `Pod` for every individual sandbox instance, AgentCube reserves coarse-grained CPU and memory slices on selected physical nodes using one Placeholder Static Pod per node. Kubernetes' default scheduler accounts for the reserved capacity through the corresponding Mirror Pod, while node-local `sandbox-manager` instances can subsequently allocate sandboxes out of that reserved capacity without going through the Kubernetes Pod scheduling path.

> **Scope note:** This proposal focuses on the `SandboxPool` and `SandboxNode` APIs, resource budgeting, node-side placeholder Pod management, and status reporting. End-to-end interactions with other AgentCube components (such as Workload Manager scheduling, Router, and sandbox runtime execution) will be detailed separately in the overall AgentCube architecture refactoring proposal.

## Motivation

Creating a full Kubernetes `Pod` per sandbox incurs API server, scheduler, kubelet, CNI, and container runtime overhead on every cold start. When sandboxes are instead provisioned directly by a node-level agent (`sandbox-manager`) via a local runtime, Kubernetes is unaware of the CPU and memory consumed by those sandboxes. Without explicit resource accounting in Kubernetes, `kube-scheduler` can pack regular cluster workloads onto the same nodes, causing severe CPU throttling, memory pressure, and OOM kills.

Introducing a **Placeholder Pod** resource pool solves this gap:

- **Decouples sandbox startup from Kubernetes Pod scheduling:** Capacity is reserved ahead of time per node, so individual sandbox creations do not create Pods or wait on `kube-scheduler`.
- **Preserves native Kubernetes scheduling accounting:** `kube-scheduler` sees each node's reserved CPU and memory via standard Mirror Pod `resources.requests`, without requiring a custom scheduler or modifying existing workloads.
- **Avoids kubelet eviction interference:** Because Placeholder Pods are managed as local Static Pods with `system-node-critical` priority, kubelet skips them during node-pressure eviction and protects them from kernel OOM kills and scheduler preemption.

### Goals

- Define the `SandboxPool` and `SandboxNode` CRDs (`capacity.agentcube.volcano.sh/v1alpha1`), validation rules, and status contracts.
- Define deterministic, crash-safe greedy budget allocation across eligible physical nodes (`sandbox-pool-controller`), including dynamic allocation when new eligible nodes join and budget reclamation when nodes leave or stop matching `spec.nodeSelector`.
- Define node-side Placeholder Static Pod lifecycle management, Mirror Pod accounting confirmation, and periodic status reporting (`sandbox-manager`).
- Outline the Day 2 in-place capacity adjustment (scale-up / scale-down) contract and evaluate key runtime and manifest trade-offs.

### Non-Goals

- Detailed interactions with Workload Manager, Router, PicoD, or sandbox runtime provisioning (covered in the overall architecture refactoring proposal).
- Global bin-packing, rebalancing existing `SandboxNode` allocations, or supporting multiple `SandboxPool` instances.
- Supporting resource dimensions beyond `cpu` and `memory` (e.g., GPUs or ephemeral storage).

## Proposal

We introduce two cluster-scoped CRDs in a dedicated API group `capacity.agentcube.volcano.sh/v1alpha1` (separating cluster-admin capacity reservation APIs from user-facing `runtime.agentcube.volcano.sh` workload APIs) and two components that collaborate through them:

1. **`SandboxPool` (cluster-scoped singleton named `default`)**: Declares the cluster-wide CPU/memory reservation ceiling, optional node selection criteria, per-node share cap, and minimum per-node allocation floor.
2. **`SandboxNode` (cluster-scoped, 1:1 with a physical `Node`, named after the physical `Node`)**: Represents a single node's reserved capacity slice. `sandbox-pool-controller` writes the desired quota in `spec`; `sandbox-manager` on that node materializes the local Placeholder Static Pod and reports effective capacity and commitments in `status`.

## User Stories

### Story 1: Reserve a Cluster-Wide Sandbox Budget Across Worker Nodes

As a cluster administrator, I want to create a single `SandboxPool` specifying a total CPU/memory ceiling (e.g., `32 CPU / 128Gi`), a `nodeSelector` targeting worker nodes, and a `maxNodeShare` (default `25%`), so that AgentCube automatically carves out bounded reservations across worker nodes without consuming an entire node or requiring manual per-node configuration.

### Story 2: Automatic Scale-Out and Reclamation as Cluster Membership Changes

As a cluster operator, when a new worker node joins the cluster (or receives a matching label) while `SandboxPool` still has unallocated budget, I want `sandbox-pool-controller` to automatically allocate remaining budget to it. Conversely, when a node is deleted or loses its matching label, I want the stale `SandboxNode` and its Placeholder Pod cleaned up and its budget reclaimed once any cleanup finalizers have completed.

## Design Details

### API Design

#### `SandboxPool`

**Group / Version / Kind / Scope:** `capacity.agentcube.volcano.sh` / `v1alpha1` / `SandboxPool` / `Cluster`

`SandboxPool` is a cluster-scoped singleton. Only `metadata.name == "default"` is accepted, and `spec` is immutable after creation (both enforced via CRD CEL validation).

```go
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
	// Managed by sandbox-pool-controller.
	// +optional
	Status SandboxPoolStatus `json:"status,omitempty"`
}

// SandboxPoolSpec defines the desired state of SandboxPool.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="SandboxPool spec is immutable"
type SandboxPoolSpec struct {
	// TotalResources is the cluster-wide reservation ceiling (an upper bound, not
	// a mandatory fill target). Only "cpu" and "memory" are supported; both are
	// required and must be strictly positive.
	// +kubebuilder:validation:Required
	TotalResources corev1.ResourceList `json:"totalResources"`

	// NodeSelector restricts which physical nodes may hold sandbox reservations.
	// When omitted or empty, all Ready, uncordoned physical nodes are eligible.
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, size(e.key) > 0 && ((e.operator in ['In', 'NotIn'] && has(e.values) && size(e.values) > 0) || (e.operator in ['Exists', 'DoesNotExist'] && (!has(e.values) || size(e.values) == 0))))",message="each matchExpression must have a non-empty key, valid operator (In, NotIn, Exists, DoesNotExist), non-empty values for In/NotIn, and no values for Exists/DoesNotExist"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchLabels) || self.matchLabels.all(k, size(k) > 0 && size(k) <= 317 && size(self.matchLabels[k]) <= 63)",message="matchLabels keys must be non-empty (<= 317 chars) and values <= 63 chars"
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// MaxNodeShare is the maximum percentage (1-100) of each physical node's
	// allocatable CPU and memory that may be reserved. Defaults to 25.
	// +kubebuilder:default=25
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxNodeShare *int32 `json:"maxNodeShare,omitempty"`

	// MinNodeResources is the minimum absolute CPU and memory budget for an initial
	// SandboxNode allocation. Only "cpu" and "memory" are supported; defaults to
	// 1 CPU / 2Gi memory. Nodes whose computed allocation falls below this floor
	// are skipped.
	// +optional
	MinNodeResources corev1.ResourceList `json:"minNodeResources,omitempty"`
}

// PendingAllocation records an in-flight initial SandboxNode allocation whose
// budget has already been booked in SandboxPoolStatus.AllocatedResources.
type PendingAllocation struct {
	// NodeRef identifies the target physical Node.
	NodeRef NodeRef `json:"nodeRef"`

	// SandboxNodeName is the deterministic name of the SandboxNode to create
	// (equal to NodeRef.Name).
	SandboxNodeName string `json:"sandboxNodeName"`

	// Resources is the CPU and memory budget booked for this allocation.
	Resources corev1.ResourceList `json:"resources"`
}

// SandboxPoolStatus represents the observed state of SandboxPool.
// All fields are managed by sandbox-pool-controller.
type SandboxPoolStatus struct {
	// ObservedGeneration is the most recent generation processed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// AllocatedResources is the total CPU and memory budget allocated to SandboxNodes,
	// including any in-flight PendingAllocation.
	// +optional
	AllocatedResources corev1.ResourceList `json:"allocatedResources,omitempty"`

	// PendingAllocation tracks a booked but not yet finalized SandboxNode creation
	// so controller restarts resume or roll back without double-booking budget.
	// +optional
	PendingAllocation *PendingAllocation `json:"pendingAllocation,omitempty"`

	// Conditions report pool reconciliation status (e.g., Ready with reasons
	// Reconciled, InvalidName, InvalidSpec).
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NodeRef uniquely binds a SandboxNode or PendingAllocation to a physical Kubernetes Node.
type NodeRef struct {
	// Name is the physical Kubernetes Node name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// UID is the physical Kubernetes Node UID; prevents matching a deleted-and-recreated
	// Node that reuses the same name.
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
```

#### `SandboxNode`

**Group / Version / Kind / Scope:** `capacity.agentcube.volcano.sh` / `v1alpha1` / `SandboxNode` / `Cluster`

`SandboxNode` is a cluster-scoped object created and owned by `SandboxPool/default` (via controller `OwnerReference`). Its `metadata.name` is deterministically set to the physical `Node` name, enforcing the 1:1 mapping.

```go
// SandboxNode represents a sandbox resource reservation slice on a physical Kubernetes Node.
// Created and managed by sandbox-pool-controller; status is reported by sandbox-manager.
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

	// Spec defines the target physical Node and desired reservation quota.
	// Managed by sandbox-pool-controller.
	Spec SandboxNodeSpec `json:"spec"`

	// Status reports the node-observed reservation capacity and sandbox commitments.
	// Managed by sandbox-manager on the target node.
	// +optional
	Status SandboxNodeStatus `json:"status,omitempty"`
}

// SandboxNodeSpec defines the desired state of SandboxNode.
type SandboxNodeSpec struct {
	// NodeRef binds this SandboxNode to a specific physical Kubernetes Node (name + UID).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeRef is immutable"
	NodeRef NodeRef `json:"nodeRef"`

	// Resources is the desired CPU and memory reservation for the Placeholder Pod.
	// Only "cpu" and "memory" are supported; both are required and must be positive.
	// +kubebuilder:validation:Required
	Resources corev1.ResourceList `json:"resources"`
}

// PlaceholderPodRef identifies the current Mirror Pod representing the reservation.
type PlaceholderPodRef struct {
	// Namespace is the namespace of the Mirror Pod.
	Namespace string `json:"namespace"`

	// Name is the name of the Mirror Pod (e.g., "<podName>-<nodeName>").
	Name string `json:"name"`

	// UID is the UID of the Mirror Pod; may change if kubelet recreates the Mirror Pod.
	UID types.UID `json:"uid"`
}

// SandboxNodeStatus represents the observed state of SandboxNode reported by sandbox-manager.
type SandboxNodeStatus struct {
	// NodeIP is the primary IP address of the physical Kubernetes Node (preferring
	// IPv4 InternalIP), used with sandbox-manager's NodePort to invoke node-local
	// sandbox APIs.
	// +optional
	NodeIP string `json:"nodeIP,omitempty"`

	// Allocatable is the effective CPU and memory capacity available to sandboxes
	// on this node (including committed capacity), updated once the Mirror Pod
	// satisfies the scheduler accounting condition.
	// +optional
	Allocatable corev1.ResourceList `json:"allocatable,omitempty"`

	// CommittedResources is a periodic snapshot of CPU and memory committed to
	// sandboxes (including starting instances), sampled from sandbox-manager's local
	// ledger and refreshed alongside LastReportedAt.
	// +optional
	CommittedResources corev1.ResourceList `json:"committedResources,omitempty"`

	// PlaceholderPodRef points to the current Mirror Pod for debugging and visibility.
	// +optional
	PlaceholderPodRef *PlaceholderPodRef `json:"placeholderPodRef,omitempty"`

	// Conditions report node readiness (type=Ready, reasons: PlaceholderAccounted,
	// PlaceholderPending, PlaceholderMismatch, InvalidSpec).
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastReportedAt is the timestamp of the most recent status heartbeat from
	// sandbox-manager. Consumers treat stale timestamps (e.g., > 40s) as unavailable.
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
```

`status.committedResources` is refreshed periodically rather than on every individual sandbox creation or deletion: `sandbox-manager` samples its local sandbox ledger and updates `status.committedResources` together with `status.lastReportedAt` on each heartbeat interval (default `10s`). This avoids high-frequency CR writes under bursty sandbox churn, while consumers estimate available node capacity as `status.allocatable - status.committedResources` and rely on `sandbox-manager`'s local ledger as the authoritative admission check.

### Controller Behavior (`sandbox-pool-controller`)

`sandbox-pool-controller` runs with `MaxConcurrentReconciles: 1` so all budget decisions for `SandboxPool/default` are strictly serialized.

#### 1. Node Filtering and Greedy Budget Allocation

1. **Candidate filtering:** Select physical `Node`s that:
   - do not already have a `SandboxNode`,
   - are `Ready=True`, not cordoned (`spec.unschedulable == false`), and not terminating (`deletionTimestamp == nil`),
   - match `SandboxPool.spec.nodeSelector` (if set).
2. **Remaining resource calculation** (computed independently for CPU and memory; negative values clamped to `0`):
   - `remainingPool` = `SandboxPool.spec.totalResources - SandboxPool.status.allocatedResources`
   - `nodeFree` = `Node.status.allocatable - sum(effectivePodRequests on node)` (excluding `Succeeded` and `Failed` Pods, following Kubernetes scheduler rules for containers, sidecar/regular init containers, pod-level `spec.resources.requests`, and `spec.overhead`).
3. **Per-node allocation:** Sort candidate nodes lexicographically by `node.Name`. For each candidate, compute:
   $$\text{alloc} = \min\left(\left\lfloor \text{nodeAlloc} \times \frac{\text{maxNodeShare}}{100} \right\rfloor,\ \left\lfloor \text{nodeFree} \times \frac{80}{100} \right\rfloor,\ \text{remainingPool}\right)$$
   - CPU is floored to **millicores** (`m`); memory is floored to **`Mi`** ($1024^2$ bytes).
   - If either CPU or memory is below `spec.minNodeResources`, skip the node.
   - Stop iterating once either dimension of `remainingPool` falls below `spec.minNodeResources`.

#### 2. Crash-Safe Two-Phase Allocation

To prevent double-booking across controller restarts:

1. **Book:** Atomically add `alloc` to `SandboxPool.status.allocatedResources` and persist `SandboxPool.status.pendingAllocation` (`nodeRef`, `sandboxNodeName`, `resources`).
2. **Create:** Create `SandboxNode/<nodeName>` with controller `OwnerReference` pointing to `SandboxPool/default`.
3. **Commit:** Clear `SandboxPool.status.pendingAllocation`.

If the controller restarts mid-flight, the next reconcile inspects `status.pendingAllocation` first: if the `SandboxNode` already exists with matching `NodeRef.UID`, it clears `pendingAllocation`; if the physical `Node` is gone or its UID changed, it rolls back `allocatedResources` and clears `pendingAllocation`; otherwise it retries creating the `SandboxNode`.

#### 3. Dynamic Node Events and Stale Reclamation

- **Watch filtering:** The controller watches `corev1.Node` with a predicate that ignores routine kubelet heartbeats (passing only create/delete or updates to labels, `unschedulable`, `Ready`, `deletionTimestamp`, or `allocatable`), and a map function that skips nodes that neither match `spec.nodeSelector` nor own an existing `SandboxNode` / `pendingAllocation` (failing open on transient `Get` errors).
- **Reclamation:** Before allocating to new candidates, the controller scans existing `SandboxNode`s. If a `SandboxNode`'s physical `Node` is `NotFound`, terminating, UID-mismatched, or no longer matches `spec.nodeSelector`, the controller deletes the stale `SandboxNode`.
- **Finalizer safety:** Budget is only deducted from `SandboxPool.status.allocatedResources` once the `SandboxNode` has no remaining finalizers (i.e., is actually gone). This guarantees that when Day 2 adds sandbox-cleanup finalizers on `SandboxNode`, resources backing still-running sandboxes are never prematurely reclaimed.

### Node Agent Behavior (`sandbox-manager`)

`sandbox-manager` is deployed as a **DaemonSet** on candidate worker nodes, mounting kubelet's `staticPodPath` (default `/etc/kubernetes/manifests`) via `hostPath` and receiving its own `NODE_NAME` via the Downward API. Because sandboxes are managed by an out-of-band runtime (e.g., `containerd`), restarting or upgrading the `sandbox-manager` Pod does not disrupt running sandboxes.

1. **Ownership check:** Watches only its own `SandboxNode/<NODE_NAME>` and Mirror Pod. Before writing anything, it verifies `spec.nodeRef.name == NODE_NAME` and `spec.nodeRef.uid == localNode.UID`. If the `SandboxNode` is deleted, terminating, or UID-mismatched, `sandbox-manager` removes the local static Pod manifest.
2. **Atomic manifest management:** Writes `/etc/kubernetes/manifests/<podName>.yaml` idempotently using a dot-prefixed temporary file (`os.Rename`) so kubelet never observes a partially written manifest.
3. **Accounting confirmation:** Checks the Mirror Pod (`<podName>-<NODE_NAME>`) in the Kubernetes API. When the Mirror Pod is non-terminating, `spec.nodeName == NODE_NAME`, and effective CPU/memory `requests` equal `SandboxNode.spec.resources`, `sandbox-manager` updates `status.nodeIP` (primary IP extracted from the local physical `Node`, preferring IPv4 `InternalIP`), `status.allocatable`, `status.placeholderPodRef`, `status.committedResources`, `status.lastReportedAt`, and sets `Ready=True` (`Reason: PlaceholderAccounted`).
   - Note: `kube-scheduler` accounts bound Pods based on `spec.nodeName` and `requests` without requiring `Ready=True` or excluding `Pending`/`Failed` phases.
4. **Periodic heartbeat:** Requeues every `heartbeatInterval` (default `10s`) to refresh `status.lastReportedAt` and `status.committedResources`.

### Placeholder Static Pod Specification

Each `SandboxNode` has at most one local Placeholder Static Pod with the following properties:

- **Accounting-only:** Runs no workload logic, serves no traffic, and is not a runtime dependency for existing sandboxes.
- **Minimal footprint:** `hostNetwork: true`, `automountServiceAccountToken: false`, `enableServiceLinks: false`, no sidecars/probes/volumes, single container requesting `SandboxNode.spec.resources`.
- **OOM & preemption protection without CPU pinning:**
  - Sets `priorityClassName: system-node-critical` (kubelet locally recognizes built-in system critical classes and assigns `oom_score_adj: -997`, while the API server's `Priority` admission plugin resolves `priority: 2000001000` on the Mirror Pod to prevent scheduler preemption).
  - Intentionally does **not** set `resources.limits` (`requests == limits` would promote the Pod to `Guaranteed` QoS and cause kubelet's static `CPUManager`/`MemoryManager` to pin physical CPU cores or NUMA memory exclusively to the idle placeholder container).
- **Eviction immunity:** Kubelet's node-pressure eviction skips Static Pods directly.
- **Runtime options:** Supports either the default runtime with a small `pause` image (zero node-runtime intrusion, default) or an optional dedicated accounting-only containerd shim via `--placeholder-runtime-class` (eliminates workload processes entirely, requires deploying the shim and restarting `containerd`).

### Day 2 Evolution: In-Place `SandboxNode` Resize (Overview)

Day 2 extends this API with `SandboxPool.status.pendingResize` (`sandboxNodeRef`, `previousResources`, `targetResources`, `phase`) and `SandboxNode.status.conditions[type=Resizing]`:

- **Scale-up:** When utilization (`committedResources / allocatable`) exceeds a threshold and pool/node headroom allows, the controller atomically books the delta in `SandboxPool.status` (`pendingResize` + `allocatedResources`) and raises `SandboxNode.spec.resources`. `sandbox-manager` marks `Resizing=True, Ready=False`, updates the static Pod manifest, waits for Mirror Pod accounting at the new quota, then publishes the new `allocatable` and `Ready=True`.
- **Scale-down:** After sustained low utilization, the controller writes `pendingResize` (without deducting `allocatedResources` yet) and lowers `SandboxNode.spec.resources`. `sandbox-manager` marks `Resizing=True, Ready=False` and re-checks against its authoritative local ledger: if covered, it rebuilds the static Pod and reports the new `allocatable` (after which the controller deducts `allocatedResources`); if rejected due to a concurrent sandbox start, it reports `ScaleDownRejected` and the controller transitions `pendingResize.phase` to `Cancelling` and restores `previousResources`.

## Risks and Mitigations

| Risk | Impact | Mitigation |
| --- | --- | --- |
| **Mirror Pod deletion / rebuild window** | Deleting the Mirror Pod (or updating a static Pod manifest in Day 2) leaves a brief window (typically a few seconds, or ~11–15s on kubelet `fileCheckFrequency`) where `kube-scheduler` cannot see the reservation. | Set `priorityClassName: system-node-critical` so `kube-scheduler` never preempts the Mirror Pod; kubelet's local admission still enforces node capacity locally during transient Mirror Pod recreation. |
| **Controller restart mid-allocation** | Could double-book `SandboxPool.status.allocatedResources` or orphan a `SandboxNode`. | Two-phase booking via `status.pendingAllocation` + deterministic `SandboxNode` name (`<nodeName>`) + `NodeRef.UID` verification. |
| **Node deleted and recreated with the same name** | Stale `SandboxNode` could be mistakenly picked up by the new node. | Bind `SandboxNode.spec.nodeRef` to `{name, uid}` (immutable); both `sandbox-pool-controller` and `sandbox-manager` validate UID equality. |
| **Static `CPUManager` core pinning** | Setting `requests == limits` (`Guaranteed` QoS) on a placeholder Pod with integer CPUs locks physical cores to an idle container. | Omit `resources.limits` (keep `Burstable` QoS) and rely on `priorityClassName: system-node-critical` for `oom_score_adj: -997`. |
| **Premature budget reclamation during active sandboxes** | Deleting a `SandboxNode` when a node loses a label while sandboxes still run could drop resource accounting. | `sandbox-pool-controller` keeps `SandboxNode` resources counted while `len(sn.Finalizers) > 0`; Day 2 adds a cleanup finalizer in `sandbox-manager` so the placeholder Pod stays until `committedResources == 0`. |

## Test Plan

- **Unit tests (`pkg/sandboxpool`, `pkg/sandboxmanager`):**
  - Greedy multi-node split, `maxNodeShare` and `80%` free-resource caps, `Mi` memory flooring, `minNodeResources` floor, and non-`default` pool rejection.
  - Effective Pod request calculation (containers, sidecar/regular init containers, pod-level requests, overhead, ignoring `Succeeded`/`Failed`).
  - Two-phase `PendingAllocation` resume and rollback when a physical Node disappears or changes UID.
  - Dynamic allocation on new eligible node join, `nodeSelector` watch filtering (with fail-open on transient `Get` errors), and stale `SandboxNode` reclamation on node deletion or label mismatch.
  - Static Pod manifest generation (`priorityClassName: system-node-critical`, no `limits`, `hostNetwork: true`, optional `RuntimeClassName`), idempotent atomic writes, Mirror Pod accounting match/mismatch, and Node UID mismatch / deletion cleanup.
- **API & CRD validation tests (kind cluster):**
  - Verify CRD CEL rules reject non-`default` `SandboxPool` names, `spec` mutations after creation, and invalid `spec.nodeSelector` operators/values/keys.
- **End-to-end tests (multi-node kind cluster):**
  - Deploy `sandbox-pool-controller` and `sandbox-manager` DaemonSet; verify `SandboxPool` splits into `SandboxNode`s, static placeholder Pods start with `oomScoreAdj: -997` and `priority: 2000001000`, and `SandboxNode.status` reports `Ready=True`.
  - Verify adding/removing matching labels dynamically allocates remaining budget and reclaims stale `SandboxNode`s + placeholder Pods.
  - Verify deleting `SandboxPool/default` cascades via `OwnerReference` to delete all `SandboxNode`s and clean up local static Pod manifests.

## Alternatives

### 1. Placeholder Pod Runtime: `pause` Container vs. Dedicated Accounting-Only Shim

- **`pause` container (Default):** Uses the node's default container runtime with a minimal `pause` image (`hostNetwork: true`). Zero node-runtime intrusion and works out of the box on managed Kubernetes clusters, at the cost of one idle `pause` process per node.
- **Dedicated accounting-only shim (Optional via `RuntimeClassName`):** A custom containerd shim v2 handles CRI lifecycle calls in memory without spawning a workload process. Eliminates the workload process, but requires distributing the shim binary, editing containerd `config.toml`, and restarting `containerd` (best suited for node-image provisioning).

### 2. Day 2 Resize Strategy: Rebuild Single Static Pod vs. Additive Static Pods

- **Rebuild single Static Pod (Selected):** Maintains one manifest and one Pod per node and allows arbitrary target quotas, at the cost of a brief Mirror Pod replacement window during resize (mitigated by marking `Ready=False` during resize).
- **Additive Static Pods:** Keeps a base Pod untouched and adds/removes supplemental Static Pods, avoiding a base visibility gap during resize, but consumes extra Pod slots, complicates per-node tracking, and restricts scale-down to discrete supplemental Pod increments.

### 3. Deployment Model for `sandbox-manager`: DaemonSet vs. Host Binary

- **DaemonSet (Selected):** Standard Kubernetes lifecycle, RBAC/ServiceAccount auth, and Helm deployment; safe to restart because sandboxes run under an out-of-band runtime rather than as child processes of `sandbox-manager`.
- **Host systemd binary:** Decoupled from kubelet, but significantly harder to deploy, authenticate, and upgrade across fleets.

## Implementation Plan

- **Phase 1 (Initial Reservation & Reclamation):**
  1. Add `SandboxPool` and `SandboxNode` CRDs (`pkg/apis/capacity/v1alpha1`) with CEL validation and generated clients.
  2. Implement `sandbox-pool-controller` (greedy allocation, two-phase `PendingAllocation`, dynamic node join, stale `SandboxNode` reclamation).
  3. Implement `sandbox-manager` placeholder Pod controller (Static Pod manifest sync, Mirror Pod accounting verification, periodic status heartbeat with pluggable `CommittedResourcesProvider`).
  4. Add Helm chart templates, RBAC, and E2E tests.
- **Phase 2 (Dynamic Resize & Graceful Offboarding):**
  1. Wire `sandbox-manager`'s real local sandbox ledger into `CommittedResourcesProvider` and add `SandboxNode` cleanup finalizers for graceful draining.
  2. Implement `SandboxPool.status.pendingResize`, `SandboxNode` scale-up/scale-down state machine, and `SandboxPool.spec.totalResources` safe updates.
