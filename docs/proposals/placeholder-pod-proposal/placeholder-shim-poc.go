//go:build ignore

// Standalone PoC implementation of containerd-shim-placeholder-v2.
//
// Build in an isolated module directory:
//   go mod init placeholder-shim
//   go get github.com/containerd/containerd/v2@v2.0.5 github.com/containerd/containerd/api@v1.8.0
//   go mod tidy
//   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o containerd-shim-placeholder-v2 placeholder-shim-poc.go

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	eventstypes "github.com/containerd/containerd/api/events"
	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/containerd/ttrpc"
	"golang.org/x/sys/unix"
)

const runtimeName = "io.containerd.placeholder.v2"

var (
	_     = shim.TTRPCService(&taskService{})
	empty = &ptypes.Empty{}
)

func init() {
	registry.Register(&plugin.Registration{
		Type: plugins.TTRPCPlugin,
		ID:   "task",
		Requires: []plugin.Type{
			plugins.EventPlugin,
			plugins.InternalPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (interface{}, error) {
			pp, err := ic.GetByID(plugins.EventPlugin, "publisher")
			if err != nil {
				return nil, err
			}
			ss, err := ic.GetByID(plugins.InternalPlugin, "shutdown")
			if err != nil {
				return nil, err
			}
			return newTaskService(ic.Context, pp.(shim.Publisher), ss.(shutdown.Service)), nil
		},
	})
}

func main() {
	shim.Run(context.Background(), &shimManager{name: runtimeName})
}

type shimManager struct {
	name string
}

type ociSpecShallow struct {
	Annotations map[string]string `json:"annotations,omitempty"`
}

func (m *shimManager) Name() string { return m.name }

type shimSocket struct {
	addr string
	s    *net.UnixListener
	f    *os.File
}

func (s *shimSocket) Close() {
	if s.s != nil {
		_ = s.s.Close()
	}
	if s.f != nil {
		_ = s.f.Close()
	}
	_ = shim.RemoveSocket(s.addr)
}

func newShimSocket(ctx context.Context, path, id string, debug bool) (*shimSocket, error) {
	address, err := shim.SocketAddress(ctx, path, id, debug)
	if err != nil {
		return nil, err
	}
	socket, err := shim.NewSocket(address)
	if err != nil {
		if !shim.SocketEaddrinuse(err) {
			return nil, fmt.Errorf("create new shim socket: %w", err)
		}
		if !debug && shim.CanConnect(address) {
			return &shimSocket{addr: address}, errdefs.ErrAlreadyExists
		}
		if err := shim.RemoveSocket(address); err != nil {
			return nil, fmt.Errorf("remove pre-existing socket: %w", err)
		}
		socket, err = shim.NewSocket(address)
		if err != nil {
			return nil, fmt.Errorf("retry create shim socket: %w", err)
		}
	}
	f, err := socket.File()
	if err != nil {
		_ = socket.Close()
		_ = shim.RemoveSocket(address)
		return nil, err
	}
	return &shimSocket{addr: address, s: socket, f: f}, nil
}

func (m *shimManager) Start(ctx context.Context, id string, opts shim.StartOpts) (_ shim.BootstrapParams, retErr error) {
	params := shim.BootstrapParams{
		Version:  3,
		Protocol: "ttrpc",
	}
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return params, err
	}
	grouping := id
	if f, err := os.Open("config.json"); err == nil {
		var sp ociSpecShallow
		if json.NewDecoder(f).Decode(&sp) == nil {
			if sid, ok := sp.Annotations["io.kubernetes.cri.sandbox-id"]; ok && sid != "" {
				grouping = sid
			}
		}
		_ = f.Close()
	}

	s, err := newShimSocket(ctx, opts.Address, grouping, false)
	if err != nil {
		if errdefs.IsAlreadyExists(err) {
			params.Address = s.addr
			return params, nil
		}
		return params, err
	}
	defer func() {
		if retErr != nil {
			s.Close()
		}
	}()

	self, err := os.Executable()
	if err != nil {
		return params, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return params, err
	}
	args := []string{"-namespace", ns, "-id", id, "-address", opts.Address}
	if opts.Debug {
		args = append(args, "-debug")
	}
	cmd := exec.Command(self, args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "GOMAXPROCS=2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = append(cmd.ExtraFiles, s.f)

	if err := cmd.Start(); err != nil {
		return params, err
	}
	go func() { _ = cmd.Wait() }()
	_ = shim.AdjustOOMScore(cmd.Process.Pid)

	params.Address = s.addr
	return params, nil
}

func (m *shimManager) Stop(_ context.Context, _ string) (shim.StopStatus, error) {
	return shim.StopStatus{
		ExitedAt:   time.Now(),
		ExitStatus: 128 + int(unix.SIGKILL),
	}, nil
}

func (m *shimManager) Info(_ context.Context, _ io.Reader) (*types.RuntimeInfo, error) {
	return &types.RuntimeInfo{
		Name: m.name,
		Version: &types.RuntimeVersion{
			Version: "0.1.0-poc",
		},
	}, nil
}

type fakeContainer struct {
	id         string
	bundle     string
	pid        uint32
	status     task.Status
	exitStatus uint32
	exitedAt   time.Time
	exitedCh   chan struct{}
	exitOnce   sync.Once
}

func (c *fakeContainer) markStopped(exitCode uint32) bool {
	stoppedNow := false
	c.exitOnce.Do(func() {
		c.status = task.Status_STOPPED
		c.exitStatus = exitCode
		c.exitedAt = time.Now()
		close(c.exitedCh)
		stoppedNow = true
	})
	return stoppedNow
}

type taskService struct {
	ctx        context.Context
	publisher  shim.Publisher
	shutdown   shutdown.Service
	mu         sync.Mutex
	containers map[string]*fakeContainer
}

func newTaskService(ctx context.Context, publisher shim.Publisher, sd shutdown.Service) *taskService {
	return &taskService{
		ctx:        ctx,
		publisher:  publisher,
		shutdown:   sd,
		containers: make(map[string]*fakeContainer),
	}
}

func (s *taskService) RegisterTTRPC(server *ttrpc.Server) error {
	taskAPI.RegisterTTRPCTaskService(server, s)
	return nil
}

func (s *taskService) publish(topic string, evt interface{}) {
	if err := s.publisher.Publish(s.ctx, topic, evt); err != nil {
		log.G(s.ctx).WithError(err).Warnf("publish event %s failed", topic)
	}
}

func (s *taskService) get(id string) (*fakeContainer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.containers[id]
	if !ok {
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %s not found", id)
	}
	return c, nil
}

func (s *taskService) Create(_ context.Context, r *taskAPI.CreateTaskRequest) (*taskAPI.CreateTaskResponse, error) {
	s.mu.Lock()
	if _, exists := s.containers[r.ID]; exists {
		s.mu.Unlock()
		return nil, errgrpc.ToGRPCf(errdefs.ErrAlreadyExists, "container %s already exists", r.ID)
	}
	c := &fakeContainer{
		id:       r.ID,
		bundle:   r.Bundle,
		pid:      uint32(os.Getpid()),
		status:   task.Status_CREATED,
		exitedCh: make(chan struct{}),
	}
	s.containers[r.ID] = c
	s.mu.Unlock()

	s.publish(runtime.TaskCreateEventTopic, &eventstypes.TaskCreate{
		ContainerID: c.id,
		Bundle:      c.bundle,
		Pid:         c.pid,
	})
	return &taskAPI.CreateTaskResponse{Pid: c.pid}, nil
}

func (s *taskService) Start(_ context.Context, r *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	s.mu.Lock()
	c, ok := s.containers[r.ID]
	if !ok {
		s.mu.Unlock()
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %s not found", r.ID)
	}
	c.status = task.Status_RUNNING
	pid := c.pid
	s.mu.Unlock()

	s.publish(runtime.TaskStartEventTopic, &eventstypes.TaskStart{
		ContainerID: c.id,
		Pid:         pid,
	})
	return &taskAPI.StartResponse{Pid: pid}, nil
}

func (s *taskService) State(_ context.Context, r *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.containers[r.ID]
	if !ok {
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %s not found", r.ID)
	}
	return &taskAPI.StateResponse{
		ID:         c.id,
		Bundle:     c.bundle,
		Pid:        c.pid,
		Status:     c.status,
		ExitStatus: c.exitStatus,
		ExitedAt:   protobuf.ToTimestamp(c.exitedAt),
	}, nil
}

func (s *taskService) Kill(_ context.Context, r *taskAPI.KillRequest) (*ptypes.Empty, error) {
	s.mu.Lock()
	c, ok := s.containers[r.ID]
	if !ok {
		s.mu.Unlock()
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %s not found", r.ID)
	}
	var stoppedNow bool
	var exitStatus uint32
	var exitedAt time.Time
	var pid uint32
	if r.Signal != 0 {
		exitCode := uint32(0)
		if r.Signal == uint32(unix.SIGKILL) {
			exitCode = 137
		}
		stoppedNow = c.markStopped(exitCode)
		exitStatus = c.exitStatus
		exitedAt = c.exitedAt
		pid = c.pid
	}
	s.mu.Unlock()

	if stoppedNow {
		s.publish(runtime.TaskExitEventTopic, &eventstypes.TaskExit{
			ContainerID: c.id,
			ID:          c.id,
			Pid:         pid,
			ExitStatus:  exitStatus,
			ExitedAt:    protobuf.ToTimestamp(exitedAt),
		})
	}
	return empty, nil
}

func (s *taskService) Wait(ctx context.Context, r *taskAPI.WaitRequest) (*taskAPI.WaitResponse, error) {
	c, err := s.get(r.ID)
	if err != nil {
		return nil, err
	}
	select {
	case <-c.exitedCh:
		s.mu.Lock()
		defer s.mu.Unlock()
		return &taskAPI.WaitResponse{
			ExitStatus: c.exitStatus,
			ExitedAt:   protobuf.ToTimestamp(c.exitedAt),
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *taskService) Delete(_ context.Context, r *taskAPI.DeleteRequest) (*taskAPI.DeleteResponse, error) {
	s.mu.Lock()
	c, ok := s.containers[r.ID]
	if !ok {
		s.mu.Unlock()
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %s not found", r.ID)
	}
	c.markStopped(0)
	pid := c.pid
	exitStatus := c.exitStatus
	exitedAt := c.exitedAt
	delete(s.containers, r.ID)
	s.mu.Unlock()

	s.publish(runtime.TaskDeleteEventTopic, &eventstypes.TaskDelete{
		ContainerID: c.id,
		Pid:         pid,
		ExitStatus:  exitStatus,
		ExitedAt:    protobuf.ToTimestamp(exitedAt),
	})
	return &taskAPI.DeleteResponse{
		Pid:        pid,
		ExitStatus: exitStatus,
		ExitedAt:   protobuf.ToTimestamp(exitedAt),
	}, nil
}

func (s *taskService) Pids(_ context.Context, r *taskAPI.PidsRequest) (*taskAPI.PidsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.containers[r.ID]
	if !ok {
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %s not found", r.ID)
	}
	if c.status == task.Status_STOPPED {
		return &taskAPI.PidsResponse{}, nil
	}
	return &taskAPI.PidsResponse{
		Processes: []*task.ProcessInfo{{Pid: c.pid}},
	}, nil
}

func (s *taskService) Connect(_ context.Context, r *taskAPI.ConnectRequest) (*taskAPI.ConnectResponse, error) {
	var pid uint32
	if c, err := s.get(r.ID); err == nil {
		pid = c.pid
	}
	return &taskAPI.ConnectResponse{
		ShimPid: uint32(os.Getpid()),
		TaskPid: pid,
	}, nil
}

func (s *taskService) Shutdown(_ context.Context, _ *taskAPI.ShutdownRequest) (*ptypes.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.containers) > 0 {
		return empty, nil
	}
	s.shutdown.Shutdown()
	return empty, nil
}

func (s *taskService) Pause(_ context.Context, _ *taskAPI.PauseRequest) (*ptypes.Empty, error) {
	return empty, nil
}

func (s *taskService) Resume(_ context.Context, _ *taskAPI.ResumeRequest) (*ptypes.Empty, error) {
	return empty, nil
}

func (s *taskService) Update(_ context.Context, _ *taskAPI.UpdateTaskRequest) (*ptypes.Empty, error) {
	return empty, nil
}

func (s *taskService) CloseIO(_ context.Context, _ *taskAPI.CloseIORequest) (*ptypes.Empty, error) {
	return empty, nil
}

func (s *taskService) ResizePty(_ context.Context, _ *taskAPI.ResizePtyRequest) (*ptypes.Empty, error) {
	return empty, nil
}

func (s *taskService) Stats(_ context.Context, _ *taskAPI.StatsRequest) (*taskAPI.StatsResponse, error) {
	return &taskAPI.StatsResponse{}, nil
}

func (s *taskService) Exec(_ context.Context, _ *taskAPI.ExecProcessRequest) (*ptypes.Empty, error) {
	return nil, errgrpc.ToGRPC(errdefs.ErrNotImplemented)
}

func (s *taskService) Checkpoint(_ context.Context, _ *taskAPI.CheckpointTaskRequest) (*ptypes.Empty, error) {
	return nil, errgrpc.ToGRPC(errdefs.ErrNotImplemented)
}
