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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	runtimeoptions "github.com/containerd/containerd/api/types/runtimeoptions/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

const (
	// DefaultContainerdSocket is the host containerd socket used for Kata MicroVMs.
	DefaultContainerdSocket = "/run/containerd/containerd.sock"
	// DefaultContainerdNamespace is the isolated containerd namespace for AgentCube sandboxes.
	DefaultContainerdNamespace = "agentcube"
	// DefaultKataRuntime is the containerd shim v2 runtime name for Kata Containers.
	DefaultKataRuntime = "io.containerd.kata.v2"
	// DefaultKataRuntimeConfig is the Cloud Hypervisor runtime-rs config path.
	DefaultKataRuntimeConfig = "/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml"
	// DefaultDANConfDir is the directory where Kata runtime-rs looks for per-sandbox DAN JSON files.
	DefaultDANConfDir = "/run/kata-containers/dans"
	// DefaultCgroupParent is the parent cgroup slice for AgentCube sandboxes.
	DefaultCgroupParent = "/agentcube-sandboxes.slice"
	// DefaultSandboxImage is the default container image when not specified in CreateSandboxRequest.
	DefaultSandboxImage = "docker.io/library/envd-demo:6633-arm64"
	// DefaultHealthCheckPort is the envd health check port inside the sandbox MicroVM.
	DefaultHealthCheckPort = 49983
	// DefaultHealthCheckPath is the envd health check HTTP path.
	DefaultHealthCheckPath = "/health"
	// DefaultHealthCheckTimeout is the maximum duration to wait for sandbox readiness.
	DefaultHealthCheckTimeout = 90 * time.Second
	// DefaultHealthCheckInterval is the polling interval between health check probes.
	DefaultHealthCheckInterval = 500 * time.Millisecond

	// LabelSandboxCPUMilli stores committed CPU millicores on the containerd container for restart recovery.
	LabelSandboxCPUMilli = "runtime.agentcube.volcano.sh/cpu-milli"
	// LabelSandboxMemoryBytes stores committed memory bytes on the containerd container for restart recovery.
	LabelSandboxMemoryBytes = "runtime.agentcube.volcano.sh/memory-bytes"
)

// RuntimeConfig configures the containerd + Kata MicroVM launcher.
type RuntimeConfig struct {
	SocketPath          string
	Namespace           string
	RuntimeName         string
	RuntimeConfigPath   string
	DANConfDir          string
	CgroupParent        string
	DefaultImage        string
	DefaultHealthPort   int
	HealthCheckPath     string
	HealthCheckTimeout  time.Duration
	HealthCheckInterval time.Duration
}

func (c *RuntimeConfig) applyDefaults() {
	if c.SocketPath == "" {
		c.SocketPath = DefaultContainerdSocket
	}
	if c.Namespace == "" {
		c.Namespace = DefaultContainerdNamespace
	}
	if c.RuntimeName == "" {
		c.RuntimeName = DefaultKataRuntime
	}
	if c.RuntimeConfigPath == "" {
		c.RuntimeConfigPath = DefaultKataRuntimeConfig
	}
	if c.DANConfDir == "" {
		c.DANConfDir = DefaultDANConfDir
	}
	if c.CgroupParent == "" {
		c.CgroupParent = DefaultCgroupParent
	}
	if c.DefaultImage == "" {
		c.DefaultImage = DefaultSandboxImage
	}
	if c.DefaultHealthPort <= 0 {
		c.DefaultHealthPort = DefaultHealthCheckPort
	}
	if c.HealthCheckPath == "" {
		c.HealthCheckPath = DefaultHealthCheckPath
	}
	if c.HealthCheckTimeout <= 0 {
		c.HealthCheckTimeout = DefaultHealthCheckTimeout
	}
	if c.HealthCheckInterval <= 0 {
		c.HealthCheckInterval = DefaultHealthCheckInterval
	}
}

// CreateSandboxRequest defines the payload for creating a MicroVM sandbox.
type CreateSandboxRequest struct {
	SandboxID string  `json:"sandboxId,omitempty"`
	Image     string  `json:"image,omitempty"`
	CPUs      float64 `json:"cpus,omitempty"`
	Memory    string  `json:"memory,omitempty"`
}

// CreateSandboxResponse is returned once the sandbox is created and passes health checks.
type CreateSandboxResponse struct {
	SandboxID  string `json:"sandboxId"`
	Status     string `json:"status"`
	Entrypoint string `json:"entrypoint"`
}

// DeleteSandboxResponse is returned once the sandbox is deleted and its resources are released.
type DeleteSandboxResponse struct {
	SandboxID string `json:"sandboxId"`
	Status    string `json:"status"`
}

// SandboxLauncher manages MicroVM sandboxes via containerd and TAP/DAN state.
type SandboxLauncher interface {
	CreateSandbox(ctx context.Context, req CreateSandboxRequest) (*CreateSandboxResponse, error)
	DeleteSandbox(ctx context.Context, sandboxID string) (*DeleteSandboxResponse, error)
}

// ContainerdRuntime launches single-container Kata + Cloud Hypervisor MicroVMs via containerd.
type ContainerdRuntime struct {
	cfg        RuntimeConfig
	netState   *NetStateStore
	httpClient *http.Client
}

// NewContainerdRuntime creates a ContainerdRuntime with the given config and NetStateStore.
func NewContainerdRuntime(cfg RuntimeConfig, netState *NetStateStore) *ContainerdRuntime {
	cfg.applyDefaults()
	return &ContainerdRuntime{
		cfg:      cfg,
		netState: netState,
		httpClient: &http.Client{
			Timeout: 2 * time.Second,
		},
	}
}

type kataDANConfig struct {
	Devices []kataDANDevice `json:"devices"`
}

type kataDANDevice struct {
	Name        string             `json:"name"`
	GuestMAC    string             `json:"guest_mac"`
	Device      kataDANHostTap     `json:"device"`
	NetworkInfo kataDANNetworkInfo `json:"network_info"`
}

type kataDANHostTap struct {
	Type    string `json:"type"`
	TapName string `json:"tap_name"`
}

type kataDANNetworkInfo struct {
	Interface kataDANInterface `json:"interface"`
	Routes    []kataDANRoute   `json:"routes"`
}

type kataDANInterface struct {
	IPAddresses []string `json:"ip_addresses"`
	MTU         int      `json:"mtu"`
	NType       string   `json:"ntype"`
}

type kataDANRoute struct {
	Dest    string `json:"dest"`
	Gateway string `json:"gateway"`
	Source  string `json:"source"`
	MTU     int    `json:"mtu"`
}

// ErrInvalidRequest is returned when a CreateSandboxRequest contains invalid fields.
var ErrInvalidRequest = errors.New("invalid sandbox request")

// CreateSandbox allocates a free TAP slot, writes Kata DAN config, launches the MicroVM via containerd,
// waits for port 49983 health check readiness, and updates the TAP state file.
func (r *ContainerdRuntime) CreateSandbox(ctx context.Context, req CreateSandboxRequest) (*CreateSandboxResponse, error) {
	sandboxID := req.SandboxID
	if sandboxID == "" {
		sandboxID = "sb-" + uuid.New().String()[:8]
	}
	imageName := req.Image
	if imageName == "" {
		imageName = r.cfg.DefaultImage
	}
	cpus := req.CPUs
	if cpus < 0 {
		return nil, fmt.Errorf("%w: cpus must be positive", ErrInvalidRequest)
	}
	if cpus == 0 {
		cpus = 1
	}
	reqCPUMilli := max(1, int64(math.Round(cpus*1000)))
	memoryBytes, err := parseMemoryBytes(req.Memory)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid memory %q: %w", ErrInvalidRequest, req.Memory, err)
	}
	healthPort := r.cfg.DefaultHealthPort

	// 1. Check remaining SandboxNode quota and reserve a free TAP slot in sandbox-net-state.json.
	slot, gateway, err := r.netState.AllocateSlot(sandboxID, reqCPUMilli, int64(memoryBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to allocate tap slot: %w", err)
	}
	klog.Infof("Allocated TAP slot %s (%s, %s) for sandbox %s (cpu=%dm, mem=%d)",
		slot.TapName, slot.VMIP, slot.MAC, sandboxID, reqCPUMilli, memoryBytes)

	danPath := filepath.Join(r.cfg.DANConfDir, sandboxID+".json")
	var (
		ctdClient *containerd.Client
		container containerd.Container
		task      containerd.Task
		nsCtx     context.Context
	)

	succeeded := false
	defer func() {
		if succeeded {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cleanupNSCtx := namespaces.WithNamespace(cleanupCtx, r.cfg.Namespace)

		if task != nil {
			_ = task.Kill(cleanupNSCtx, syscall.SIGKILL)
			_, _ = task.Delete(cleanupNSCtx, containerd.WithProcessKill)
		}
		if container != nil {
			_ = container.Delete(cleanupNSCtx, containerd.WithSnapshotCleanup)
		}
		if ctdClient != nil {
			_ = ctdClient.Close()
		}
		_ = os.Remove(danPath)
		if _, relErr := r.netState.ReleaseSlot(sandboxID); relErr != nil {
			klog.Errorf("Failed to release TAP slot for sandbox %s: %v", sandboxID, relErr)
		}
	}()

	// 2. Write Kata DAN config for host-tap networking.
	if err := r.writeDANConfig(danPath, slot, gateway); err != nil {
		return nil, err
	}

	// 3. Connect to host containerd and start the single-container Kata MicroVM.
	ctdClient, err = containerd.New(r.cfg.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to containerd at %s: %w", r.cfg.SocketPath, err)
	}
	defer func() {
		if succeeded && ctdClient != nil {
			_ = ctdClient.Close()
		}
	}()

	nsCtx = namespaces.WithNamespace(ctx, r.cfg.Namespace)
	img, err := ctdClient.GetImage(nsCtx, imageName)
	if err != nil {
		return nil, fmt.Errorf("failed to get image %s in namespace %s: %w", imageName, r.cfg.Namespace, err)
	}

	imgSpec, err := img.Spec(nsCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to read image spec for %s: %w", imageName, err)
	}

	args := append([]string{}, imgSpec.Config.Entrypoint...)
	args = append(args, imgSpec.Config.Cmd...)
	env := append([]string{}, imgSpec.Config.Env...)
	cwd := imgSpec.Config.WorkingDir
	if cwd == "" {
		cwd = "/"
	}

	specOpts := []oci.SpecOpts{
		oci.WithProcessArgs(args...),
		oci.WithEnv(env),
		oci.WithProcessCwd(cwd),
		// Omit empty network namespace (equivalent to ctr --net-host) so Kata runtime-rs
		// does not create an empty netns and loads the DAN host-tap configuration.
		oci.WithHostNamespace(specs.NetworkNamespace),
		oci.WithCgroup(filepath.Join(r.cfg.CgroupParent, sandboxID)),
		oci.WithMemoryLimit(memoryBytes),
		withCPUs(cpus),
	}

	container, err = ctdClient.NewContainer(
		nsCtx,
		sandboxID,
		containerd.WithImage(img),
		containerd.WithNewSnapshot(sandboxID+"-snap", img),
		containerd.WithRuntime(r.cfg.RuntimeName, &runtimeoptions.Options{
			ConfigPath: r.cfg.RuntimeConfigPath,
		}),
		containerd.WithContainerLabels(map[string]string{
			LabelManagedBy:          LabelManagedByValue,
			LabelSandboxCPUMilli:    strconv.FormatInt(reqCPUMilli, 10),
			LabelSandboxMemoryBytes: strconv.FormatUint(memoryBytes, 10),
		}),
		containerd.WithNewSpec(specOpts...),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create container %s: %w", sandboxID, err)
	}

	task, err = container.NewTask(nsCtx, cio.NullIO)
	if err != nil {
		return nil, fmt.Errorf("failed to create task for %s: %w", sandboxID, err)
	}

	if err := task.Start(nsCtx); err != nil {
		return nil, fmt.Errorf("failed to start task for %s: %w", sandboxID, err)
	}
	pid := task.Pid()
	klog.Infof("Started sandbox %s (pid=%d, vmIp=%s, tap=%s), waiting for health check on port %d",
		sandboxID, pid, slot.VMIP, slot.TapName, healthPort)

	// 4. Poll health check on http://<VMIP>:<healthPort>/health until ready.
	if err := r.waitForHealth(ctx, slot.VMIP, healthPort); err != nil {
		return nil, fmt.Errorf("sandbox %s failed health check on %s:%d: %w", sandboxID, slot.VMIP, healthPort, err)
	}

	// 5. Mark TAP slot ready in sandbox-net-state.json.
	readySlot, err := r.netState.MarkSlotReady(sandboxID)
	if err != nil {
		return nil, fmt.Errorf("failed to mark tap slot ready for %s: %w", sandboxID, err)
	}

	succeeded = true
	klog.Infof("Sandbox %s is ready (vmIp=%s, tap=%s, pid=%d)", sandboxID, readySlot.VMIP, readySlot.TapName, pid)

	return &CreateSandboxResponse{
		SandboxID:  sandboxID,
		Status:     readySlot.Status,
		Entrypoint: r.netState.NodeIP(),
	}, nil
}

// DeleteSandbox force-kills the containerd task (SIGKILL), removes the container, snapshot,
// and Kata DAN config, then releases the TAP slot and committed resource accounting.
func (r *ContainerdRuntime) DeleteSandbox(ctx context.Context, sandboxID string) (*DeleteSandboxResponse, error) {
	if sandboxID == "" {
		return nil, fmt.Errorf("%w: sandboxId is required", ErrInvalidRequest)
	}

	ctdClient, err := containerd.New(r.cfg.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to containerd at %s: %w", r.cfg.SocketPath, err)
	}
	defer func() {
		_ = ctdClient.Close()
	}()

	nsCtx := namespaces.WithNamespace(ctx, r.cfg.Namespace)
	foundInContainerd := false

	container, err := ctdClient.LoadContainer(nsCtx, sandboxID)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("failed to load container %s: %w", sandboxID, err)
		}
	} else {
		foundInContainerd = true
		task, taskErr := container.Task(nsCtx, nil)
		if taskErr != nil {
			if !errdefs.IsNotFound(taskErr) {
				return nil, fmt.Errorf("failed to get task for %s: %w", sandboxID, taskErr)
			}
		} else {
			if killErr := task.Kill(nsCtx, syscall.SIGKILL); killErr != nil && !errdefs.IsNotFound(killErr) {
				klog.Warningf("Failed to SIGKILL task for sandbox %s (continuing delete): %v", sandboxID, killErr)
			}
			if _, delTaskErr := task.Delete(nsCtx, containerd.WithProcessKill); delTaskErr != nil && !errdefs.IsNotFound(delTaskErr) {
				return nil, fmt.Errorf("failed to delete task for %s: %w", sandboxID, delTaskErr)
			}
		}

		if delErr := container.Delete(nsCtx, containerd.WithSnapshotCleanup); delErr != nil && !errdefs.IsNotFound(delErr) {
			return nil, fmt.Errorf("failed to delete container %s: %w", sandboxID, delErr)
		}
	}

	danPath := filepath.Join(r.cfg.DANConfDir, sandboxID+".json")
	if err := os.Remove(danPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		klog.Warningf("Failed to remove DAN config %s: %v", danPath, err)
	}

	foundInState, err := r.netState.ReleaseSlot(sandboxID)
	if err != nil {
		return nil, fmt.Errorf("failed to release tap slot for %s: %w", sandboxID, err)
	}

	if !foundInContainerd && !foundInState {
		return nil, fmt.Errorf("%w: %s", ErrSandboxNotFound, sandboxID)
	}

	klog.Infof("Deleted sandbox %s (containerd=%v, netState=%v)", sandboxID, foundInContainerd, foundInState)
	return &DeleteSandboxResponse{
		SandboxID: sandboxID,
		Status:    "deleted",
	}, nil
}

// SyncLedger rebuilds the in-memory resource ledger from existing sandbox-manager-managed
// containers in containerd so committed resource accounting survives restarts without
// storing CPU/memory fields inside sandbox-net-state.json.
func (r *ContainerdRuntime) SyncLedger(ctx context.Context) error {
	ctdClient, err := containerd.New(r.cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("failed to connect to containerd at %s: %w", r.cfg.SocketPath, err)
	}
	defer func() {
		_ = ctdClient.Close()
	}()

	nsCtx := namespaces.WithNamespace(ctx, r.cfg.Namespace)
	ctrs, err := ctdClient.Containers(nsCtx)
	if err != nil {
		return fmt.Errorf("failed to list containers in namespace %s: %w", r.cfg.Namespace, err)
	}

	entries := make(map[string]SandboxResource)
	for _, c := range ctrs {
		labels, err := c.Labels(nsCtx)
		if err != nil {
			continue
		}
		if labels[LabelManagedBy] != LabelManagedByValue {
			continue
		}
		cpuMilli, cpuErr := strconv.ParseInt(labels[LabelSandboxCPUMilli], 10, 64)
		memBytes, memErr := strconv.ParseInt(labels[LabelSandboxMemoryBytes], 10, 64)
		if cpuErr != nil || memErr != nil || cpuMilli <= 0 || memBytes <= 0 {
			continue
		}
		entries[c.ID()] = SandboxResource{
			CPUMilli:    cpuMilli,
			MemoryBytes: memBytes,
		}
	}

	r.netState.RestoreCommitted(entries)
	klog.Infof("Restored %d sandbox resource ledger entries from containerd", len(entries))
	return nil
}

const defaultMemoryBytes uint64 = 512 * 1024 * 1024

func parseMemoryBytes(memory string) (uint64, error) {
	if memory == "" {
		return defaultMemoryBytes, nil
	}
	q, err := resource.ParseQuantity(memory)
	if err != nil {
		return 0, err
	}
	val := q.Value()
	if val <= 0 {
		return 0, fmt.Errorf("memory must be positive")
	}
	return uint64(val), nil
}

func (r *ContainerdRuntime) writeDANConfig(danPath string, slot NetSlot, gateway string) error {
	if err := os.MkdirAll(filepath.Dir(danPath), 0o755); err != nil {
		return fmt.Errorf("failed to ensure DAN config dir: %w", err)
	}
	if gateway == "" {
		gateway = "10.200.0.1"
	}

	dan := kataDANConfig{
		Devices: []kataDANDevice{
			{
				Name:     "eth0",
				GuestMAC: slot.MAC,
				Device: kataDANHostTap{
					Type:    "host-tap",
					TapName: slot.TapName,
				},
				NetworkInfo: kataDANNetworkInfo{
					Interface: kataDANInterface{
						IPAddresses: []string{slot.VMIP + "/24"},
						MTU:         1500,
						NType:       "tuntap",
					},
					Routes: []kataDANRoute{
						{
							Dest:    "",
							Gateway: gateway,
							Source:  slot.VMIP,
							MTU:     1500,
						},
					},
				},
			},
		},
	}

	data, err := json.MarshalIndent(dan, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal DAN config: %w", err)
	}
	if err := os.WriteFile(danPath, data, 0o644); err != nil {
		return fmt.Errorf("failed to write DAN config %s: %w", danPath, err)
	}
	return nil
}

func (r *ContainerdRuntime) waitForHealth(ctx context.Context, vmIP string, port int) error {
	healthURL := fmt.Sprintf("http://%s:%d%s", vmIP, port, r.cfg.HealthCheckPath)
	deadlineCtx, cancel := context.WithTimeout(ctx, r.cfg.HealthCheckTimeout)
	defer cancel()

	ticker := time.NewTicker(r.cfg.HealthCheckInterval)
	defer ticker.Stop()

	var lastErr error
	for {
		req, err := http.NewRequestWithContext(deadlineCtx, http.MethodGet, healthURL, nil)
		if err != nil {
			return err
		}
		resp, err := r.httpClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			lastErr = fmt.Errorf("unexpected status code %d", resp.StatusCode)
		} else {
			lastErr = err
		}

		select {
		case <-deadlineCtx.Done():
			return fmt.Errorf("timed out waiting for %s (last error: %v): %w", healthURL, lastErr, deadlineCtx.Err())
		case <-ticker.C:
		}
	}
}

func withCPUs(cpus float64) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		period := uint64(100000)
		quota := int64(cpus * float64(period))
		if quota < 1000 {
			quota = 1000
		}
		if s.Linux == nil {
			s.Linux = &specs.Linux{}
		}
		if s.Linux.Resources == nil {
			s.Linux.Resources = &specs.LinuxResources{}
		}
		if s.Linux.Resources.CPU == nil {
			s.Linux.Resources.CPU = &specs.LinuxCPU{}
		}
		s.Linux.Resources.CPU.Quota = &quota
		s.Linux.Resources.CPU.Period = &period
		return nil
	}
}
