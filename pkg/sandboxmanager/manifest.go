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
	"errors"
	"fmt"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

const (
	// DefaultStaticPodDir is kubelet's default staticPodPath.
	DefaultStaticPodDir = "/etc/kubernetes/manifests"
	// DefaultPlaceholderNamespace is the namespace where the placeholder Mirror Pod appears.
	DefaultPlaceholderNamespace = "agentcube"
	// DefaultPlaceholderPodName is the base name of the static placeholder Pod.
	// Kubelet creates the Mirror Pod as "<name>-<nodeName>".
	DefaultPlaceholderPodName = "agentcube-placeholder"
	// DefaultPlaceholderImage is the default idle pause image for the placeholder Pod.
	DefaultPlaceholderImage = "registry.k8s.io/pause:3.10"
	// DefaultPlaceholderPriorityClassName protects the placeholder Pod from scheduler preemption
	// and assigns oom_score_adj=-997 without setting Guaranteed QoS (which would trigger static CPU pinning).
	DefaultPlaceholderPriorityClassName = "system-node-critical"

	// LabelManagedBy identifies resources managed by sandbox-manager.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// LabelManagedByValue is the manager identifier value.
	LabelManagedByValue = "agentcube-sandbox-manager"
	// LabelSandboxNode records the owning SandboxNode name on the placeholder Pod.
	LabelSandboxNode = "runtime.agentcube.volcano.sh/sandbox-node"
	// AnnotationNodeUID records the physical Node UID bound to this placeholder Pod.
	AnnotationNodeUID = "runtime.agentcube.volcano.sh/node-uid"
)

// PlaceholderConfig configures how the local static placeholder Pod manifest is rendered.
type PlaceholderConfig struct {
	// StaticPodDir is the directory watched by kubelet for static Pod manifests.
	StaticPodDir string
	// Namespace is the namespace for the placeholder static Pod.
	Namespace string
	// PodName is the base name of the static Pod (Mirror Pod becomes "<PodName>-<NodeName>").
	PodName string
	// Image is the container image used by the placeholder container.
	Image string
	// RuntimeClassName optionally selects a dedicated RuntimeClass (e.g. a placeholder shim).
	RuntimeClassName string
}

func (c *PlaceholderConfig) applyDefaults() {
	if c.StaticPodDir == "" {
		c.StaticPodDir = DefaultStaticPodDir
	}
	if c.Namespace == "" {
		c.Namespace = DefaultPlaceholderNamespace
	}
	if c.PodName == "" {
		c.PodName = DefaultPlaceholderPodName
	}
	if c.Image == "" {
		c.Image = DefaultPlaceholderImage
	}
}

// MirrorPodName returns the expected Mirror Pod name published by kubelet for nodeName.
func (c *PlaceholderConfig) MirrorPodName(nodeName string) string {
	return fmt.Sprintf("%s-%s", c.PodName, nodeName)
}

// ManifestPath returns the full path of the static Pod manifest file on disk.
func (c *PlaceholderConfig) ManifestPath() string {
	return filepath.Join(c.StaticPodDir, c.PodName+".yaml")
}

// BuildPlaceholderPod constructs the static Pod object for a SandboxNode's resource reservation.
func BuildPlaceholderPod(cfg PlaceholderConfig, nodeName string, nodeUID types.UID, resources corev1.ResourceList) (*corev1.Pod, error) {
	cfg.applyDefaults()
	cpuQ, ok := resources[corev1.ResourceCPU]
	if !ok || cpuQ.MilliValue() <= 0 {
		return nil, fmt.Errorf("spec.resources.cpu must be positive")
	}
	memQ, ok := resources[corev1.ResourceMemory]
	if !ok || memQ.Value() <= 0 {
		return nil, fmt.Errorf("spec.resources.memory must be positive")
	}

	automount := false
	enableServiceLinks := false

	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cfg.PodName,
			Namespace: cfg.Namespace,
			Labels: map[string]string{
				LabelManagedBy:   LabelManagedByValue,
				LabelSandboxNode: nodeName,
			},
			Annotations: map[string]string{
				AnnotationNodeUID: string(nodeUID),
			},
		},
		Spec: corev1.PodSpec{
			PriorityClassName:            DefaultPlaceholderPriorityClassName,
			HostNetwork:                  true,
			AutomountServiceAccountToken: &automount,
			EnableServiceLinks:           &enableServiceLinks,
			RestartPolicy:                corev1.RestartPolicyAlways,
			Containers: []corev1.Container{
				{
					Name:            "placeholder",
					Image:           cfg.Image,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    cpuQ.DeepCopy(),
							corev1.ResourceMemory: memQ.DeepCopy(),
						},
					},
				},
			},
		},
	}
	if cfg.RuntimeClassName != "" {
		rc := cfg.RuntimeClassName
		pod.Spec.RuntimeClassName = &rc
	}
	return pod, nil
}

// EnsureManifest atomically writes the placeholder static Pod manifest to disk if it differs
// from the existing content. Returns true if the file was created or updated.
func EnsureManifest(cfg PlaceholderConfig, nodeName string, nodeUID types.UID, resources corev1.ResourceList) (bool, error) {
	cfg.applyDefaults()
	pod, err := BuildPlaceholderPod(cfg, nodeName, nodeUID, resources)
	if err != nil {
		return false, err
	}

	desired, err := yaml.Marshal(pod)
	if err != nil {
		return false, fmt.Errorf("failed to marshal placeholder pod manifest: %w", err)
	}

	targetPath := cfg.ManifestPath()
	existing, err := os.ReadFile(targetPath)
	if err == nil && bytes.Equal(existing, desired) {
		return false, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("failed to read existing manifest %s: %w", targetPath, err)
	}

	if err := os.MkdirAll(cfg.StaticPodDir, 0o755); err != nil {
		return false, fmt.Errorf("failed to ensure static pod directory %s: %w", cfg.StaticPodDir, err)
	}

	// Prefix the temporary file with "." so kubelet's file source ignores it until atomic rename.
	tmpPath := filepath.Join(cfg.StaticPodDir, "."+cfg.PodName+".yaml.tmp")
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return false, fmt.Errorf("failed to create temp manifest %s: %w", tmpPath, err)
	}
	if _, err := f.Write(desired); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("failed to write temp manifest %s: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("failed to sync temp manifest %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("failed to close temp manifest %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("failed to rename temp manifest to %s: %w", targetPath, err)
	}
	return true, nil
}

// RemoveManifest removes the placeholder static Pod manifest from disk if it exists.
// Returns true if a file was removed.
func RemoveManifest(cfg PlaceholderConfig) (bool, error) {
	cfg.applyDefaults()
	targetPath := cfg.ManifestPath()
	if err := os.Remove(targetPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("failed to remove placeholder manifest %s: %w", targetPath, err)
	}
	return true, nil
}

// IsMirrorPodAccounted checks whether the Mirror Pod satisfies the scheduler accounting condition:
// bound to nodeName, not terminating, and effective CPU & memory requests equal desiredResources.
// Per design, scheduler accounts bound pods regardless of Ready=True or Pending/Failed phases.
func IsMirrorPodAccounted(pod *corev1.Pod, nodeName string, desiredResources corev1.ResourceList) bool {
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return false
	}
	if pod.Spec.NodeName != nodeName {
		return false
	}
	wantCPU, wantMem := cpuAndMemValues(desiredResources)
	if wantCPU <= 0 || wantMem <= 0 {
		return false
	}
	gotCPU, gotMem := effectiveMirrorPodRequests(pod)
	return gotCPU == wantCPU && gotMem == wantMem
}

func effectiveMirrorPodRequests(pod *corev1.Pod) (int64, int64) {
	if pod == nil || pod.Status.Phase == corev1.PodSucceeded {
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

func zeroResourceList() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(0, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(0, resource.BinarySI),
	}
}
