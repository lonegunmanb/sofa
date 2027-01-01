package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibharness "github.com/lonegunmanb/sofa/nib/harness"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type rpcEngineCall struct {
	method, id  string
	ctxErr      error
	hasDeadline bool
	deadline    time.Time
}

type recordingSandboxRPC struct {
	mu         sync.Mutex
	caps       sb.SandboxCapabilities
	calls      []rpcEngineCall
	sandboxes  []sb.SandboxCreateRequest
	containers []sb.ContainerCreateRequest
	execs      []sb.ExecStreamRequest
	forwarded  map[uint32]uint32
	fault      func(string) error
	onExec     func(context.Context, sb.ExecStreamRequest, func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error)
}

var _ sb.SandboxManager = (*recordingSandboxRPC)(nil)

func newRecordingSandboxRPC(t *testing.T) *recordingSandboxRPC {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "scratch")
	require.NoError(t, os.Mkdir(scratch, 0o700))
	return &recordingSandboxRPC{caps: sb.SandboxCapabilities{ScratchDir: scratch, SupportedRuntimes: []string{"host", "docker"}}}
}

func (s *recordingSandboxRPC) Capabilities() sb.SandboxCapabilities { return s.caps }

// record is called with the mutex held. The error state is sampled during the RPC,
// not after cleanup cancels its own context.
func (s *recordingSandboxRPC) record(ctx context.Context, method, id string) error {
	deadline, hasDeadline := ctx.Deadline()
	s.calls = append(s.calls, rpcEngineCall{
		method: method, id: id, ctxErr: ctx.Err(), hasDeadline: hasDeadline, deadline: deadline,
	})
	if s.fault != nil {
		if err := s.fault(method); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *recordingSandboxRPC) CreateSandbox(ctx context.Context, req sb.SandboxCreateRequest) (sb.SandboxHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sandboxes = append(s.sandboxes, req)
	err := s.record(ctx, "sandbox", "")
	if err != nil {
		return sb.SandboxHandle{}, err
	}
	return sb.SandboxHandle{SandboxID: fmt.Sprintf("sandbox-%d", len(s.sandboxes))}, nil
}

func (s *recordingSandboxRPC) CreateContainer(ctx context.Context, req sb.ContainerCreateRequest) (sb.ContainerHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.containers = append(s.containers, req)
	err := s.record(ctx, "container", req.SandboxID)
	if err != nil {
		return sb.ContainerHandle{}, err
	}
	return sb.ContainerHandle{ContainerID: fmt.Sprintf("container-%d", len(s.containers)), ContainerName: "host-assigned-name"}, nil
}

func (s *recordingSandboxRPC) StartContainer(ctx context.Context, id string) (sb.ContainerStartResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(ctx, "start", id); err != nil {
		return sb.ContainerStartResult{}, err
	}
	return sb.ContainerStartResult{ContainerID: id, ForwardedPorts: s.forwarded}, nil
}

func (s *recordingSandboxRPC) ExecStream(ctx context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
	s.mu.Lock()
	s.execs = append(s.execs, req)
	err := s.record(ctx, "exec", req.ContainerID)
	s.mu.Unlock()
	if err != nil || s.onExec == nil {
		return sb.ExecStreamResult{}, err
	}
	return s.onExec(ctx, req, send)
}

func (s *recordingSandboxRPC) ForwardEndpoint(ctx context.Context, req sb.ForwardEndpointRequest) (sb.ForwardEndpointResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sb.ForwardEndpointResult{}, s.record(ctx, "forward", req.ContainerID)
}

func (s *recordingSandboxRPC) RemoveContainer(ctx context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.record(ctx, "remove", id)
	return err == nil, err
}

func (s *recordingSandboxRPC) DestroySandbox(ctx context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.record(ctx, "destroy", id)
	return err == nil, err
}

func requireRPCCalls(t *testing.T, host *recordingSandboxRPC, want ...string) {
	t.Helper()
	got := make([]string, 0, len(host.calls))
	for _, call := range host.calls {
		got = append(got, call.method+":"+call.id)
		require.NoError(t, call.ctxErr, "context at %s:%s", call.method, call.id)
	}
	if len(want) == 0 {
		require.Empty(t, got)
		return
	}
	require.Equal(t, want, got)
}

func rpcManagedSpec(t *testing.T, host *recordingSandboxRPC) sandboxruntime.ManagedContainerSpec {
	t.Helper()
	return sandboxruntime.ManagedContainerSpec{
		ContainerName: "work-node", HostOS: "linux", ContainerRoot: "/.sofa",
		HostWorkspaceDir: rpcTestDir(t, host.caps.ScratchDir, "workspace"),
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge"},
	}
}

func rpcTestDir(t *testing.T, root string, parts ...string) string {
	t.Helper()
	dir := filepath.Join(append([]string{root}, parts...)...)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	return dir
}

func TestSandboxRPCEngineManagedMountsAndForwardedPorts(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	host.caps.NamedHostMounts = []string{"harness", "cache"}
	host.forwarded = map[uint32]uint32{19500: 42100, 19503: 42101, 19504: 42102}
	pathAlias := rpcTestDir(t, filepath.Dir(scratch), "shared cache")
	spec := rpcManagedSpec(t, host)
	rpcTestDir(t, spec.HostWorkspaceDir, ".git")
	rpcTestDir(t, spec.HostWorkspaceDir, "output")
	spec.WritablePaths = []string{"output/**"}
	spec.SystemMounts = []sandboxruntime.BindMount{{Source: "named:harness", Target: "/harness"}}
	spec.RoleMounts = []sandboxruntime.BindMount{{Source: rpcTestDir(t, scratch, "roles", "文件"), Target: "/role"}}
	spec.Sandbox.Mounts = []sandboxspec.MountSpec{{Source: pathAlias, Target: "/cache", ReadOnly: true}}
	spec.PublishPluginPort = true
	spec.PluginSocketDir = rpcTestDir(t, scratch, "socket")
	spec.ExtraPluginPorts = []int{19503, 19500, 19504, 19503}
	spec.Sandbox.Resources = &sandboxspec.ResourcesSpec{CPUs: "1.5", Memory: "256m"}
	spec.AllocatedDevices = []model.AllocatedDevice{{ID: "gpu-a"}, {ID: "gpu-b"}}
	spec.Env = map[string]string{"FIXTURE": "value"}
	engine := newSandboxRPCEngine(host, nil, true, sandboxRPCEngineOptions{NamedMountPaths: map[string]string{pathAlias: "cache"}})
	require.Empty(t, host.calls)
	handle, err := engine.StartManagedContainer(t.Context(), spec)
	require.NoError(t, err)
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1")
	require.Equal(t, "work-node", handle.ContainerName)
	require.Equal(t, 42100, handle.HostPluginPort)
	require.Equal(t, map[int]int{19503: 42101, 19504: 42102}, handle.ExtraHostPluginPorts)
	require.False(t, host.sandboxes[0].DockerNesting)
	require.Equal(t, sb.SandboxResources{MilliCPU: 1500, MemoryBytes: 256 << 20, Devices: []string{"gpu-a", "gpu-b"}}, host.sandboxes[0].Resources)
	req := host.containers[0]
	require.Equal(t, "alpine:3", req.Image)
	require.Equal(t, "/workspace", req.WorkingDir)
	require.Equal(t, []string{"/bin/sh"}, req.Command)
	require.Equal(t, []string{"-c", sandboxruntime.NodeContainerBlockingScript}, req.Args)
	require.Equal(t, map[string]string{"HOME": sandboxruntime.DefaultContainerHomeDir, "TMPDIR": "/tmp", "GIT_OPTIONAL_LOCKS": "0", "FIXTURE": "value"}, req.Env)
	require.True(t, req.UseLLMProxy)
	require.ElementsMatch(t, []uint32{19500, 19503, 19504}, req.ExposePorts)
	require.ElementsMatch(t, []sb.ContainerMount{
		{HostSubpath: "workspace", ContainerPath: "/workspace", ReadOnly: true},
		{HostSubpath: "workspace/output", ContainerPath: "/workspace/output"},
		{HostSubpath: "workspace/.git", ContainerPath: "/workspace/.git", ReadOnly: true},
		{NamedMount: "harness", ContainerPath: "/harness", ReadOnly: true},
		{NamedMount: "cache", ContainerPath: "/cache", ReadOnly: true},
		{HostSubpath: "roles/文件", ContainerPath: "/role"},
	}, req.Mounts)
	require.Equal(t, "/workspace/.git", req.Mounts[len(req.Mounts)-1].ContainerPath)
}

func TestSandboxRPCEngineManagedCreateOptions(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, driver string
		nested                bool
	}{
		{name: "nested Docker", runtime: "docker", nested: true},
		{name: "Kata with Docker driver", runtime: "katacontainer", driver: "docker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newRecordingSandboxRPC(t)
			host.caps.SupportedRuntimes = []string{tc.runtime}
			host.caps.DockerNestingAllowed = true
			spec := rpcManagedSpec(t, host)
			spec.Sandbox.Runtime, spec.Sandbox.Driver = tc.runtime, tc.driver
			if tc.nested {
				spec.Sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{Runtime: "docker", Image: "docker:27-dind"}
			}
			engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
			require.Empty(t, host.calls)
			_, err := engine.StartManagedContainer(t.Context(), spec)
			require.NoError(t, err)
			requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1")
			req := host.sandboxes[0]
			require.Equal(t, tc.runtime, req.Runtime)
			require.Equal(t, "bridge", req.Network)
			if tc.driver != "" {
				require.Equal(t, tc.driver, req.Driver)
			}
			require.Equal(t, tc.nested, req.DockerNesting)
			require.NoError(t, engine.StopManagedContainer(t.Context(), spec.ContainerName))
		})
	}
}

func TestSandboxRPCEngineManagedSocketMount(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	spec := rpcManagedSpec(t, host)
	spec.PluginSocketDir = rpcTestDir(t, host.caps.ScratchDir, "sockets", "worker")
	spec.WorkingDir, spec.Entrypoint = "/workspace/sub", "/bin/ash"
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.StartManagedContainer(t.Context(), spec)
	require.NoError(t, err)
	require.Len(t, host.containers, 1)
	req := host.containers[0]
	require.Empty(t, req.ExposePorts)
	require.False(t, req.UseLLMProxy)
	require.Contains(t, req.Mounts, sb.ContainerMount{HostSubpath: "sockets/worker", ContainerPath: sandboxruntime.ContainerPluginDirForRoot("/.sofa")})
	require.Equal(t, "/workspace/sub", req.WorkingDir)
	require.Equal(t, []string{"/bin/ash"}, req.Command)
}

func TestSandboxRPCEngineAdversarial(t *testing.T) {
	// Probe 1: concurrent host Exec/ExecStream and sibling Reap/Stop/Close.
	// Probe 2: logical host and managed container named host must not share a handle.
	// Probe 3: independently recorded IDs, context state, and RPC call counts.
	// Probe 4: cancellation injected at each startup RPC, then retry the same name.
	// Probe 5: real filesystem mount inputs and fail-closed requests at SandboxManager.
	t.Run("mount-policy", testRPCMountPolicy)
	t.Run("startup-rollback", testRPCStartupRollback)
	t.Run("host-handle-isolation", testRPCHostHandleIsolation)
}

func testRPCMountPolicy(t *testing.T) {
	for _, name := range []string{"explicit-unlisted", "alias-unlisted", "outside-scratch"} {
		t.Run(name, func(t *testing.T) {
			host := newRecordingSandboxRPC(t)
			outside := rpcTestDir(t, filepath.Dir(host.caps.ScratchDir), "scratch-sibling")
			host.caps.NamedHostMounts = []string{"allowed"}
			opts := sandboxRPCEngineOptions{}
			source := outside
			if name == "explicit-unlisted" {
				source = "named:unlisted"
			}
			if name == "alias-unlisted" {
				opts.NamedMountPaths = map[string]string{outside: "unlisted"}
			}
			spec := rpcManagedSpec(t, host)
			spec.SystemMounts = []sandboxruntime.BindMount{{Source: source, Target: "/fixture", ReadOnly: true}}
			engine := newSandboxRPCEngine(host, nil, false, opts)
			require.DirExists(t, outside)
			_, err := engine.StartManagedContainer(t.Context(), spec)
			require.Error(t, err)
			require.Empty(t, host.containers)
			if len(host.sandboxes) != 0 {
				requireRPCCalls(t, host, "sandbox:", "destroy:sandbox-1")
			}
		})
	}
}

func testRPCStartupRollback(t *testing.T) {
	for _, tc := range []struct {
		step  string
		calls []string
	}{
		{"sandbox", []string{"sandbox:"}},
		{"container", []string{"sandbox:", "container:sandbox-1", "destroy:sandbox-1"}},
		{"start", []string{"sandbox:", "container:sandbox-1", "start:container-1", "remove:container-1", "destroy:sandbox-1"}},
	} {
		t.Run(tc.step, func(t *testing.T) {
			host := newRecordingSandboxRPC(t)
			spec := rpcManagedSpec(t, host)
			engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			host.fault = func(method string) error {
				if method != tc.step {
					return nil
				}
				cancel()
				return context.Canceled
			}
			require.NoError(t, ctx.Err())
			_, err := engine.StartManagedContainer(ctx, spec)
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			requireRPCCalls(t, host, tc.calls...)
			require.NoError(t, engine.StopManagedContainer(t.Context(), spec.ContainerName))
			requireRPCCalls(t, host, tc.calls...)
			host.fault = nil
			handle, err := engine.StartManagedContainer(t.Context(), spec)
			require.NoError(t, err)
			require.Equal(t, spec.ContainerName, handle.ContainerName)
			require.NoError(t, engine.StopManagedContainer(t.Context(), spec.ContainerName))
		})
	}
}

func testRPCHostHandleIsolation(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	managed := rpcManagedSpec(t, host)
	managed.ContainerName = "host"
	require.Empty(t, host.calls)
	var wg sync.WaitGroup
	var results [2]error
	for i := range results {
		wg.Go(func() {
			if i == 0 {
				_, results[i] = engine.Exec(t.Context(), "", host.caps.ScratchDir, []string{"fixture"}, nil, nil)
			} else {
				_, results[i] = engine.ExecStream(t.Context(), "", host.caps.ScratchDir, []string{"fixture"}, nil, nil, nil, nil)
			}
		})
	}
	wg.Wait()
	_, startErr := engine.StartManagedContainer(t.Context(), managed)
	require.NoError(t, startErr)
	for _, err := range results {
		require.NoError(t, err)
	}
	require.Len(t, host.sandboxes, 2)
	require.Equal(t, "host", host.sandboxes[0].Runtime)
	require.Equal(t, "docker", host.sandboxes[1].Runtime)
	require.NoError(t, engine.ReapProcesses(t.Context(), ""))
	require.NoError(t, engine.ReapProcesses(t.Context(), "host"))
	require.NoError(t, engine.StopManagedContainer(t.Context(), "host"))
	require.NoError(t, engine.StopManagedContainer(t.Context(), "host"))
	_, err := engine.Exec(t.Context(), "", host.caps.ScratchDir, []string{"still-host"}, nil, nil)
	require.NoError(t, err)
	require.NoError(t, engine.Close(t.Context()))
	require.NoError(t, engine.Close(t.Context()))
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "exec:container-1",
		"sandbox:", "container:sandbox-2", "start:container-2", "exec:container-2", "remove:container-2", "destroy:sandbox-2",
		"exec:container-1", "remove:container-1", "destroy:sandbox-1")
	require.Contains(t, strings.Join(host.execs[2].Command, " "), "/proc")
}

func TestSandboxRPCEngineHostExecStream(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	dir := rpcTestDir(t, host.caps.ScratchDir, "project", "sub dir")
	outside := rpcTestDir(t, filepath.Dir(host.caps.ScratchDir), "scratch-other")
	env := map[string]string{"MODE": "test"}
	host.onExec = func(_ context.Context, _ sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		for _, chunk := range []sb.ExecStreamChunk{{Stream: "stdout", Data: []byte("out")}, {Stream: "stderr", Data: []byte("err")}, {Stream: "stdout", Data: []byte("-end")}} {
			if err := send(chunk); err != nil {
				return sb.ExecStreamResult{}, err
			}
		}
		return sb.ExecStreamResult{ExitCode: 7}, nil
	}
	engine := newSandboxRPCEngine(host, nil, true, sandboxRPCEngineOptions{})
	var stdout, stderr bytes.Buffer
	require.Empty(t, host.calls)
	result, err := engine.ExecStream(t.Context(), "", dir, []string{"fixture", "arg"}, env, strings.NewReader("stdin"), &stdout, &stderr)
	rootResult, rootErr := engine.Exec(t.Context(), "", host.caps.ScratchDir, []string{"root"}, nil, nil)
	_, outsideErr := engine.Exec(t.Context(), "", outside, []string{"not-dispatched"}, nil, nil)
	closeErr := engine.Close(t.Context())
	require.NoError(t, err)
	require.NoError(t, rootErr)
	require.Error(t, outsideErr)
	require.NoError(t, closeErr)
	require.Equal(t, sandboxruntime.ExecResult{Stdout: "out-end", Stderr: "err", ExitCode: 7}, result)
	require.Equal(t, result, rootResult)
	require.Equal(t, result.Stdout, stdout.String())
	require.Equal(t, result.Stderr, stderr.String())
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")
	require.Equal(t, "host", host.sandboxes[0].Runtime)
	require.Equal(t, "host", host.containers[0].RoleName)
	require.False(t, host.containers[0].UseLLMProxy)
	require.Equal(t, sb.ExecStreamRequest{ContainerID: "container-1", WorkingDir: "project/sub dir", Command: []string{"fixture", "arg"}, Env: env, Stdin: []byte("stdin")}, host.execs[0])
	require.Equal(t, ".", host.execs[1].WorkingDir)
}

func TestSandboxRPCEnginePlatformAndVolumes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runtimes []string
		os       string
	}{
		{"empty", nil, runtime.GOOS},
		{"host-only", []string{"host"}, runtime.GOOS},
		{"mixed", []string{"host", "katacontainer"}, "linux"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newRecordingSandboxRPC(t)
			host.caps.SupportedRuntimes = tc.runtimes
			engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
			cfg := sandboxspec.SandboxConfig{Runtime: "docker", ContainerNesting: &sandboxspec.ContainerNestingSpec{Runtime: "docker"}}
			platform, detectErr := engine.DetectPlatform(t.Context())
			createErr := engine.CreateVolume(t.Context(), cfg, "fixture")
			removeErr := engine.RemoveVolume(t.Context(), cfg, "fixture")
			require.NoError(t, detectErr)
			require.NoError(t, createErr)
			require.NoError(t, removeErr)
			require.Equal(t, sandboxruntime.Platform{OS: tc.os, Arch: normalizeHostArch(runtime.GOARCH)}, platform)
			requireRPCCalls(t, host)
		})
	}
}

type rpcWorktreeGit struct {
	calls    []string
	reverted []string
}

func (g *rpcWorktreeGit) StatusPaths(_ context.Context, dir string) ([]corespec.ChangedPath, error) {
	g.calls = append(g.calls, "status")
	paths := []corespec.ChangedPath{{Path: "existing.txt"}}
	if _, err := os.Stat(filepath.Join(dir, "created.txt")); err == nil {
		paths = append(paths, corespec.ChangedPath{Path: "created.txt", Untracked: true})
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return paths, nil
}

func (g *rpcWorktreeGit) RevertPaths(_ context.Context, dir string, paths []string) error {
	g.calls = append(g.calls, "revert")
	g.reverted = append(g.reverted, paths...)
	for _, path := range paths {
		if path != "created.txt" {
			return fmt.Errorf("unexpected revert path %q", path)
		}
		if err := os.Remove(filepath.Join(dir, path)); err != nil {
			return err
		}
	}
	return nil
}

func TestSandboxRPCEngineRunCommandsLongLived(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	managed := rpcManagedSpec(t, host)
	bundle := rpcTestDir(t, host.caps.ScratchDir, "plan")
	rpcTestDir(t, managed.HostWorkspaceDir, "sub")
	rpcTestDir(t, bundle, "config")
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "check.sh"), []byte("exit 0"), 0o600))
	var results []sandboxruntime.CommandRunResult
	ga := &rpcWorktreeGit{}
	host.onExec = func(_ context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		if req.Command[0] != "sh" {
			return sb.ExecStreamResult{ExitCode: 0}, nil
		}
		if err := send(sb.ExecStreamChunk{Stream: "stdout", Data: []byte("discard-" + strings.Repeat("a", sandboxruntime.CommandResultOutputLimit) + "tail")}); err != nil {
			return sb.ExecStreamResult{}, err
		}
		return sb.ExecStreamResult{ExitCode: 7}, send(sb.ExecStreamChunk{Stream: "stderr", Data: []byte{0xff}})
	}
	engine := newSandboxRPCEngine(host, ga, false, sandboxRPCEngineOptions{})
	_, startErr := engine.StartManagedContainer(t.Context(), managed)
	batch := sandboxruntime.CommandBatchSpec{Sandbox: managed.Sandbox, ContainerName: managed.ContainerName,
		HostWorkspaceDir: managed.HostWorkspaceDir, BundleDir: bundle, ContainerBundleRoot: "/.sofa/bundle", Results: &results,
		Commands: []sandboxruntime.CommandSpec{
			{Name: "expected-nonzero", Timeout: "10s", Command: []string{"sh", "config/check.sh"}, WorkingDir: "sub", ExpectExitCode: 7, RequireCleanWorktree: true},
			{Name: "wrong-exit", Timeout: "10s", Command: []string{"wrong"}, ExpectExitCode: 3},
			{Name: "must-not-run", Timeout: "10s", Command: []string{"later"}},
		},
	}
	failure, err := engine.RunCommands(t.Context(), batch)
	require.NoError(t, startErr)
	require.NoError(t, err)
	require.NotNil(t, failure)
	require.Equal(t, "wrong-exit", failure.CommandName)
	require.Equal(t, []string{"wrong"}, failure.Command)
	require.Equal(t, 3, failure.Expected)
	require.Zero(t, failure.ExitCode)
	require.False(t, failure.TimedOut)
	require.Empty(t, ga.calls)
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "exec:container-1")
	require.Equal(t, []string{"sh", "/.sofa/bundle/config/check.sh"}, host.execs[0].Command)
	require.Equal(t, "/workspace/sub", host.execs[0].WorkingDir)
	require.Equal(t, []string{"wrong"}, host.execs[1].Command)
	tail := "tail\n�"
	require.Equal(t, []sandboxruntime.CommandRunResult{{Name: "expected-nonzero", ExitCode: 7,
		OutputTail: strings.Repeat("a", sandboxruntime.CommandResultOutputLimit-len(tail)) + tail}}, results)
}

func TestSandboxRPCEngineRunCommandsRestoresWorktree(t *testing.T) {
	for _, mode := range []string{"host", "docker"} {
		t.Run(mode, func(t *testing.T) { testRPCRunCommandsRestoresWorktree(t, mode) })
	}
}

func testRPCRunCommandsRestoresWorktree(t *testing.T, mode string) {
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	workspace := rpcTestDir(t, scratch, "workspace")
	rpcTestDir(t, workspace, "sub")
	rpcTestDir(t, workspace, ".git")
	existing := filepath.Join(workspace, "existing.txt")
	added := filepath.Join(workspace, "created.txt")
	require.NoError(t, os.WriteFile(existing, []byte("preexisting edit"), 0o600))
	require.NoFileExists(t, added)
	var results []sandboxruntime.CommandRunResult
	batch := sandboxruntime.CommandBatchSpec{
		Sandbox: sandboxspec.SandboxConfig{Runtime: mode, Network: "host"}, HostWorkspaceDir: workspace,
		BundleDir: rpcTestDir(t, scratch, "plan"), ImportsDir: rpcTestDir(t, scratch, "imports"), ArtifactsDir: rpcTestDir(t, scratch, "artifacts"),
		ContainerRoot: "/.sofa", ContainerBundleRoot: "/.sofa/bundle", Results: &results,
		Commands: []sandboxruntime.CommandSpec{{Name: "dirty", Timeout: "10s", Command: []string{"sh", "config/check.sh"}, WorkingDir: "sub", RequireCleanWorktree: true}},
	}
	extra := rpcTestDir(t, scratch, "extra")
	if mode == "docker" {
		host.caps.DockerNestingAllowed = true
		batch.Sandbox = sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{Runtime: "docker"},
			Mounts:           []sandboxspec.MountSpec{{Source: extra, Target: "/extra", ReadOnly: true}},
		}
	}
	rpcTestDir(t, batch.BundleDir, "config")
	require.NoError(t, os.WriteFile(filepath.Join(batch.BundleDir, "config", "check.sh"), []byte("exit 0"), 0o600))
	ga := &rpcWorktreeGit{}
	host.onExec = func(_ context.Context, _ sb.ExecStreamRequest, _ func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		ga.calls = append(ga.calls, "exec")
		return sb.ExecStreamResult{}, errors.Join(
			os.WriteFile(existing, []byte("command overwrote edit"), 0o600),
			os.WriteFile(added, []byte("new file"), 0o600),
		)
	}
	engine := newSandboxRPCEngine(host, ga, false, sandboxRPCEngineOptions{})
	failure, err := engine.RunCommands(t.Context(), batch)
	require.NoError(t, err)
	require.NotNil(t, failure)
	require.Equal(t, "dirty", failure.CommandName)
	require.Zero(t, failure.ExitCode)
	require.ElementsMatch(t, []string{"created.txt", "existing.txt"}, failure.DirtyPaths)
	require.Equal(t, []string{"status", "exec", "status", "revert"}, ga.calls)
	require.Equal(t, []string{"created.txt"}, ga.reverted)
	require.NoFileExists(t, added)
	data, err := os.ReadFile(existing)
	require.NoError(t, err)
	require.Equal(t, "preexisting edit", string(data))
	require.Empty(t, results)
	require.Len(t, host.execs, 1)
	if mode == "host" {
		require.Equal(t, "workspace/sub", host.execs[0].WorkingDir)
		require.Equal(t, []string{"sh", filepath.Join(batch.BundleDir, "config", "check.sh")}, host.execs[0].Command)
		requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1")
		require.NoError(t, engine.Close(t.Context()))
	} else {
		require.Equal(t, "/workspace/sub", host.execs[0].WorkingDir)
		require.Equal(t, []string{"sh", "/.sofa/bundle/config/check.sh"}, host.execs[0].Command)
		requireRPCEphemeralMounts(t, host)
	}
}

func requireRPCEphemeralMounts(t *testing.T, host *recordingSandboxRPC) {
	t.Helper()
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")
	require.True(t, host.sandboxes[0].DockerNesting)
	require.ElementsMatch(t, []sb.ContainerMount{
		{HostSubpath: "workspace", ContainerPath: "/workspace"},
		{HostSubpath: "workspace/.git", ContainerPath: "/workspace/.git", ReadOnly: true},
		{HostSubpath: "plan", ContainerPath: "/.sofa/bundle", ReadOnly: true},
		{HostSubpath: "imports", ContainerPath: "/.sofa/imports", ReadOnly: true},
		{HostSubpath: "artifacts", ContainerPath: "/.sofa/artifacts", ReadOnly: true},
		{HostSubpath: "extra", ContainerPath: "/extra", ReadOnly: true},
	}, host.containers[0].Mounts)
}

func TestSandboxRPCEngineRunCommandsTimeoutAndCancellation(t *testing.T) {
	for _, parentCanceled := range []bool{false, true} {
		name := "command-timeout"
		if parentCanceled {
			name = "parent-cancellation"
		}
		t.Run(name, func(t *testing.T) {
			host := newRecordingSandboxRPC(t)
			engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := "20ms"
			if parentCanceled {
				timeout = "1h"
			}
			host.onExec = func(execCtx context.Context, _ sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
				if parentCanceled {
					cancel()
				}
				if err := errors.Join(
					send(sb.ExecStreamChunk{Stream: "stdout", Data: []byte("partial")}),
					send(sb.ExecStreamChunk{Stream: "stderr", Data: []byte("diagnostic")}),
				); err != nil {
					return sb.ExecStreamResult{}, err
				}
				select {
				case <-execCtx.Done():
					return sb.ExecStreamResult{}, execCtx.Err()
				case <-time.After(3 * time.Second):
					return sb.ExecStreamResult{}, errors.New("command context did not end")
				}
			}
			spec := rpcManagedSpec(t, host)
			var results []sandboxruntime.CommandRunResult
			failure, err := engine.RunCommands(ctx, sandboxruntime.CommandBatchSpec{
				Sandbox: spec.Sandbox, HostWorkspaceDir: spec.HostWorkspaceDir, Results: &results,
				Commands: []sandboxruntime.CommandSpec{{Name: "limited", Command: []string{"fixture"}, Timeout: timeout}},
			})
			if parentCanceled {
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, failure)
			} else {
				require.NoError(t, err)
				require.NoError(t, ctx.Err())
				require.NotNil(t, failure)
				require.Equal(t, "limited", failure.CommandName)
				require.True(t, failure.TimedOut)
				require.Equal(t, "partial", failure.Stdout)
				require.Equal(t, "diagnostic", failure.Stderr)
			}
			require.Empty(t, results)
			requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")
		})
	}
}

type rpcCutoverRuntime struct {
	plainTestRuntime
	host  *recordingSandboxRPC
	proxy sb.LLMProxyManager
}

func (r rpcCutoverRuntime) Sandboxes() sb.SandboxManager { return r.host }
func (r rpcCutoverRuntime) LLMProxy() sb.LLMProxyManager { return r.proxy }

type rpcCutoverProxy struct{ socket string }

func (p rpcCutoverProxy) SocketPath() string        { return p.socket }
func (rpcCutoverProxy) ContainerSocketPath() string { return "/.nib/llm-proxy.sock" }
func (rpcCutoverProxy) VirtualToken() string        { return "synthetic-proxy-fixture-marker-288b" }
func (rpcCutoverProxy) PrimaryUpstreamHost() string { return "model.example.invalid" }
func (rpcCutoverProxy) ContainerEnv() []string      { return nil }

func rpcPlanInput(t *testing.T, store *blob.LocalStore) model.ArtifactRef {
	t.Helper()
	config := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(config, "main.sofa.hcl"), []byte("# sandbox RPC fixture\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(config, "check.sh"), []byte("exit 0\n"), 0o700))
	planned, err := plan.New(plan.Args{Directory: config, BundlePath: "config", Nodes: []plan.NodeSpec{{
		Address: "merge.rpc", CanonicalAddress: "merge.rpc", Kind: "merge",
	}}})
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archive, planned, plan.ArchiveSource{ConfigDir: config, RootSourceDir: config}))
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	const key = "runs/rpc/plans/plan.sofaplan"
	meta, err := store.Put(t.Context(), key, bytes.NewReader(data), "")
	require.NoError(t, err)
	return model.ArtifactRef{Name: "plan", BlobKey: key, Digest: meta.SHA256}
}

func requireRPCUnderScratch(t *testing.T, scratch, path string) {
	t.Helper()
	require.True(t, filepath.IsAbs(path), "expected an absolute path: %q", path)
	rel, err := filepath.Rel(scratch, path)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(rel) && rel != ".", "expected %q under %q", path, scratch)
}

type rpcCutoverMergeGit struct {
	git.Adapter
	workspace string
	pushes    int
}

const rpcMergeBase = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const rpcMergeResult = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func (*rpcCutoverMergeGit) BranchContainsSHA(context.Context, string, string, string, git.AuthConfig) (string, bool, error) {
	return rpcMergeBase, true, nil
}

func (g *rpcCutoverMergeGit) IntegrateCandidate(_ context.Context, _, _, _, _ string, _ git.MergeStrategy, workspace string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	g.workspace = workspace
	if err := os.Mkdir(filepath.Join(workspace, "sub"), 0o700); err != nil {
		return git.RebaseOutcome{}, err
	}
	return git.RebaseOutcome{TargetSHA: rpcMergeBase, RebasedSHA: rpcMergeResult}, nil
}

func (*rpcCutoverMergeGit) StatusPaths(context.Context, string) ([]corespec.ChangedPath, error) {
	return nil, nil
}

func (g *rpcCutoverMergeGit) PushCommit(_ context.Context, _, _, _, commit, prev string, _ git.AuthConfig) error {
	if commit != rpcMergeResult || prev != rpcMergeBase {
		return fmt.Errorf("unexpected merge commit or previous revision: %q %q", commit, prev)
	}
	g.pushes++
	return nil
}

func rpcMergeAssignment(t *testing.T, store *blob.LocalStore, sandbox sandboxspec.SandboxConfig, workDir string) sb.AssignedTask {
	t.Helper()
	task := sb.AssignedTask{TaskID: "merge-rpc", Generation: 1, Attempt: 1, LeaseID: "lease"}
	task.Spec.Executor = SofaMergeExecutorName
	task.Spec.Inputs = []model.ArtifactRef{rpcPlanInput(t, store)}
	payload, err := EncodeSofaMergeTaskPayload(NewSofaMergeTaskPayload(task, MergeCandidateRequest{
		RunID: "rpc", MergeNodeAddr: "merge.rpc", Epoch: 1, RepoURL: "https://repo.example.invalid",
		BasedSource: "main", BaseSHA: rpcMergeBase, CandidateBranch: "fixture-candidate", BundleDir: "config",
		Sandbox:     sandbox,
		Gatekeepers: []spec.GatekeeperConfig{{Name: "check", Timeout: "10s", Command: []string{"sh", "config/check.sh"}, WorkingDir: workDir, RequireCleanTree: true}},
	}))
	require.NoError(t, err)
	task.Spec.Payload = payload
	return task
}

func TestSandboxRPCSofaMergeExecutorCutover(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	cliLog := rpcContainerCLICanary(t)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	ga := &rpcCutoverMergeGit{}
	executor := &SofaMergeTaskExecutor{GitAdapter: ga, BlobStore: store}
	task := rpcMergeAssignment(t, store, sandboxspec.SandboxConfig{Runtime: "docker", Network: "bridge", Image: "alpine:3"}, "")
	var readBundle []byte
	host.onExec = func(_ context.Context, _ sb.ExecStreamRequest, _ func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		for _, mount := range host.containers[0].Mounts {
			if mount.ContainerPath == "/.sofa/bundle" {
				data, err := os.ReadFile(filepath.Join(host.caps.ScratchDir, filepath.FromSlash(mount.HostSubpath), "config", "check.sh"))
				readBundle = data
				return sb.ExecStreamResult{}, err
			}
		}
		return sb.ExecStreamResult{}, errors.New("missing plan bundle mount")
	}
	outcome, executeErr := executor.Execute(t.Context(), task, rpcCutoverRuntime{host: host})
	require.NotEmpty(t, ga.workspace, "must reach the merge and gatekeeper path: %v", executeErr)
	if runtime.GOOS != "windows" && len(host.calls) == 0 {
		require.Equal(t, model.TaskStatusFailed, outcome.Status)
		require.FileExists(t, cliLog, "legacy merge path must reach the CLI canary")
		require.Zero(t, ga.pushes)
	}
	require.NoError(t, executeErr)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.Equal(t, 1, ga.pushes)
	require.NoFileExists(t, cliLog)
	requireRPCUnderScratch(t, host.caps.ScratchDir, ga.workspace)
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")
	require.Equal(t, []string{"sh", "/.sofa/bundle/config/check.sh"}, host.execs[0].Command)
	require.Equal(t, "exit 0\n", string(readBundle))
	require.NoDirExists(t, ga.workspace)
}

func TestSandboxRPCSofaMergeExecutorClosesHostSandbox(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int32
		status   model.TaskStatus
		pushes   int
	}{
		{name: "gate passes", status: model.TaskStatusSucceeded, pushes: 1},
		{name: "gate fails", exitCode: 7, status: model.TaskStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newRecordingSandboxRPC(t)
			store, err := blob.NewLocalStore(t.TempDir())
			require.NoError(t, err)
			ga := &rpcCutoverMergeGit{}
			executor := &SofaMergeTaskExecutor{GitAdapter: ga, BlobStore: store}
			task := rpcMergeAssignment(t, store, sandboxspec.SandboxConfig{Runtime: "host", Network: "host"}, "sub")
			host.onExec = func(context.Context, sb.ExecStreamRequest, func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
				return sb.ExecStreamResult{ExitCode: tc.exitCode}, nil
			}
			require.Empty(t, host.calls)
			outcome, executeErr := executor.Execute(t.Context(), task, rpcCutoverRuntime{host: host})
			require.NotEmpty(t, ga.workspace, "must integrate the candidate before the gate: %v", executeErr)
			require.NoError(t, executeErr)
			require.Equal(t, tc.status, outcome.Status)
			require.Equal(t, tc.pushes, ga.pushes)
			requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")
			require.Equal(t, "host", host.sandboxes[0].Runtime)
			require.Equal(t, "host", host.containers[0].RoleName)
			scratch := host.caps.ScratchDir
			requireRPCUnderScratch(t, scratch, ga.workspace)
			rel, err := filepath.Rel(scratch, filepath.Join(ga.workspace, "sub"))
			require.NoError(t, err)
			require.Equal(t, filepath.ToSlash(rel), host.execs[0].WorkingDir)
			require.NoDirExists(t, ga.workspace)
		})
	}
}

type rpcCutoverMergeEngine struct {
	sandboxruntime.Engine
	batches []sandboxruntime.CommandBatchSpec
}

func (e *rpcCutoverMergeEngine) RunCommands(_ context.Context, batch sandboxruntime.CommandBatchSpec) (*sandboxruntime.CommandFailure, error) {
	if _, err := os.Stat(filepath.Join(batch.BundleDir, "config", "check.sh")); err != nil {
		return nil, err
	}
	e.batches = append(e.batches, batch)
	return nil, nil
}

func TestSandboxRPCSofaMergeExecutorPreservesInjectedEngine(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	ga := &rpcCutoverMergeGit{}
	engine := &rpcCutoverMergeEngine{}
	executor := &SofaMergeTaskExecutor{GitAdapter: ga, BlobStore: store, SandboxEngine: engine}
	task := rpcMergeAssignment(t, store, sandboxspec.SandboxConfig{Runtime: "host", Network: "host"}, "sub")
	outcome, err := executor.Execute(t.Context(), task, rpcCutoverRuntime{host: host})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.Equal(t, 1, ga.pushes)
	requireRPCCalls(t, host)
	require.Len(t, engine.batches, 1)
	batch := engine.batches[0]
	require.Equal(t, "host", batch.Sandbox.Runtime)
	require.Len(t, batch.Commands, 1)
	require.Equal(t, "sub", batch.Commands[0].WorkingDir)
	require.Equal(t, []string{"sh", "config/check.sh"}, batch.Commands[0].Command)
	require.Equal(t, ga.workspace, batch.HostWorkspaceDir)
	for _, path := range []string{batch.HostWorkspaceDir, batch.BundleDir} {
		rel, err := filepath.Rel(host.caps.ScratchDir, path)
		require.NoError(t, err)
		require.False(t, filepath.IsLocal(rel), "injected merge path %q must not use RPC scratch defaults", path)
		require.NoDirExists(t, path)
	}
}

func rpcContainerCLICanary(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	t.Setenv("SOFA_288B_CLI_LOG", log)
	t.Setenv("PATH", bin)
	for _, name := range []string{"podman", "docker", "nerdctl"} {
		if runtime.GOOS == "windows" {
			script := `@echo unexpected >> "%SOFA_288B_CLI_LOG%"` + "\r\n@exit /b 97\r\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, name+".cmd"), []byte(script), 0o700))
		} else {
			script := `#!/bin/sh
printf '%s\n' unexpected >> "$SOFA_288B_CLI_LOG"
exit 97
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700))
		}
	}
	return log
}

type rpcCutoverEmbeddedEngine struct {
	sandboxruntime.Engine
	seen sandboxruntime.ManagedContainerSpec
}

func (e *rpcCutoverEmbeddedEngine) StartManagedContainer(_ context.Context, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	e.seen = spec
	return sandboxruntime.ManagedContainerHandle{ContainerName: spec.ContainerName}, nil
}

func prepareRPCWorker(t *testing.T, e *SofaWorkerExecutor, rt rpcCutoverRuntime, payload SofaWorkerTaskPayload) *workerRunBundle {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	e.BlobStore = store
	task := sb.AssignedTask{TaskID: "worker-rpc", Generation: 1, Attempt: 1, LeaseID: "lease"}
	task.Spec.Executor = SofaWorkerExecutorName
	task.Spec.Inputs = []model.ArtifactRef{rpcPlanInput(t, store)}
	payload.RunID, payload.NodeAddr, payload.Epoch = "rpc", "worker.rpc", 1
	bundle, err := e.prepareRun(t.Context(), task, payload, rt, newAttemptScope(1, 1).withOwnership(payload.RunID, payload.NodeAddr))
	require.NoError(t, err)
	require.NotNil(t, bundle)
	require.NotNil(t, bundle.cleanup)
	t.Cleanup(func() {
		if bundle.cleanup != nil {
			bundle.cleanup()
		}
	})
	require.FileExists(t, filepath.Join(bundle.request.BundleDir, "config", "check.sh"))
	return bundle
}

func installRPCHarnessDispatcher(t *testing.T) {
	t.Helper()
	original := prepareNodeHarnessDir
	prepareNodeHarnessDir = dispatchRPCPrepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = original })
}

func rpcWorkerRef(address string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(address)})
}

func TestSandboxRPCSofaWorkerExecutorCutover(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	installRPCHarnessDispatcher(t)
	scratch := host.caps.ScratchDir
	cliLog := rpcContainerCLICanary(t)
	host.forwarded = map[uint32]uint32{19500: 42100}
	proxy := rpcCutoverProxy{socket: filepath.Join(t.TempDir(), "proxy.sock")}
	const binary = "sofa-harness-fixture"
	pluginDir := t.TempDir()
	harnessDir := rpcTestDir(t, pluginDir, binary)
	require.NoError(t, os.WriteFile(filepath.Join(harnessDir, binary), []byte("plugin fixture"), 0o700))
	bundle := prepareRPCWorker(t, &SofaWorkerExecutor{}, rpcCutoverRuntime{host: host, proxy: proxy}, SofaWorkerTaskPayload{
		RepoURL: "https://repo.example.invalid", BasedSource: "main", SystemPrompt: "fixture prompt",
		Worker:         workerspec.Config{Sandbox: rpcWorkerRef("sandbox.rpc"), Harness: rpcWorkerRef("harness.fixture"), WritablePaths: []string{"sub/**"}},
		Sandboxes:      map[string]sandboxspec.SandboxConfig{"sandbox.rpc": {Runtime: "docker", Network: "bridge", Image: "alpine:3"}},
		Harnesses:      map[string]harnessspec.HarnessConfig{"harness.fixture": {Name: "fixture"}},
		TargetPlatform: &harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		PluginResolve:  SofaPluginResolvePayload{PluginDir: pluginDir},
	})
	runner, err := NewWorkerRunner(bundle.deps)
	require.NoError(t, err)
	st, cleanup := prepareRPCWorkerEpoch(t, runner, bundle.request)
	require.Empty(t, host.calls)
	startErr := runner.prepareRunWorkspace(withRPCHarnessScratch(t.Context(), scratch), bundle.request, st, cleanup)
	require.FileExists(t, filepath.Join(st.roots.sofaRORoot, "bundle", "config", "check.sh"))
	if len(host.calls) == 0 {
		require.ErrorContains(t, startErr, "start shared node container")
		if runtime.GOOS != "windows" {
			require.FileExists(t, cliLog, "legacy worker must reach the CLI canary: %v", startErr)
		}
	}
	require.NoError(t, startErr)
	require.NoFileExists(t, cliLog)
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1")
	require.Equal(t, "docker", host.sandboxes[0].Runtime)
	require.NotNil(t, st.nodeContainer)
	request := bundle.request
	require.IsType(t, &sandboxRPCEngine{}, bundle.deps.SandboxEngine)
	require.Equal(t, scratch, request.TempRoot)
	requireRPCUnderScratch(t, scratch, request.BundleDir)
	require.Equal(t, filepath.Join(scratch, "plugin-cache"), request.PluginResolveOpts.CacheRoot)
	requireRPCUnderScratch(t, scratch, request.PluginResolveOpts.PluginDir)
	requireRPCWorkerMounts(t, host, st, filepath.Join(request.PluginResolveOpts.PluginDir, binary), binary)
	require.NotNil(t, bundle.deps.ToolExecFactory)
	requireRPCManagedWorkerTool(t, host, runner, st.nodeContainer.ContainerName)
	var cleanupErr error
	cleanup.run(&cleanupErr)
	cleanup.steps = nil
	require.NoError(t, cleanupErr)
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")

	toolExec := bundle.deps.ToolExecFactory("")
	require.NotNil(t, toolExec)
	_, _, _, err = toolExec(t.Context(), scratch, []string{"fixture-tool"}, nil, nil)
	require.NoError(t, err)
	bundle.cleanup()
	bundle.cleanup = nil
	require.NoDirExists(t, request.BundleDir)
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1",
		"sandbox:", "container:sandbox-2", "start:container-2", "exec:container-2", "remove:container-2", "destroy:sandbox-2")
	require.Equal(t, ".", host.execs[1].WorkingDir)
}

func prepareRPCWorkerEpoch(t *testing.T, runner *WorkerRunner, req NodeExecutionRequest) (*runState, *runCleanup) {
	t.Helper()
	cfg, err := runner.resolveRunConfig(t.Context(), req)
	require.NoError(t, err)
	platform, err := runner.resolvePhasePlatforms(t.Context(), req, cfg.workIsHost)
	require.NoError(t, err)
	roots, err := runner.prepareRunRoots(req, cfg)
	require.NoError(t, err)
	cleanup := &runCleanup{}
	cleanup.add(removeAllCleanup(roots.execRoot))
	if roots.pluginSocketDialDir != "" {
		cleanup.add(removePathCleanup(roots.pluginSocketDialDir))
	}
	t.Cleanup(func() {
		var err error
		cleanup.run(&err)
		require.NoError(t, err)
	})
	// Model the checkout on disk. The runner owns staging and startup after checkout.
	rpcTestDir(t, roots.workspaceDir, ".git")
	rpcTestDir(t, roots.workspaceDir, "sub")
	st := &runState{runner: runner, ctx: t.Context(), req: req, cfg: *cfg, roots: *roots, workPlatform: platform, artSvc: runner.artifactService()}
	return st, cleanup
}

func requireRPCWorkerMounts(t *testing.T, host *recordingSandboxRPC, st *runState, harnessDir, binary string) {
	t.Helper()
	req := host.containers[0]
	require.True(t, req.UseLLMProxy)
	for key := range req.Env {
		require.NotContains(t, key, "LLM_PROXY")
	}
	workspace := st.roots.workspaceDir
	scratch := host.caps.ScratchDir
	mount := func(source, target string, readOnly bool) sb.ContainerMount {
		t.Helper()
		requireRPCUnderScratch(t, scratch, source)
		rel, err := filepath.Rel(scratch, source)
		require.NoError(t, err)
		return sb.ContainerMount{HostSubpath: filepath.ToSlash(rel), ContainerPath: target, ReadOnly: readOnly}
	}
	require.ElementsMatch(t, []sb.ContainerMount{
		mount(workspace, "/workspace", true),
		mount(filepath.Join(workspace, "sub"), "/workspace/sub", false),
		mount(filepath.Join(workspace, ".git"), "/workspace/.git", true),
		mount(st.roots.sofaRORoot, "/.sofa/ro", true),
		mount(st.roots.sofaRWRoot, "/.sofa/rw", false),
		mount(harnessDir, "/.sofa/harness/h0", true),
	}, req.Mounts)
	require.Equal(t, "/workspace/.git", req.Mounts[len(req.Mounts)-1].ContainerPath)
	for _, m := range req.Mounts {
		source := filepath.Join(scratch, filepath.FromSlash(m.HostSubpath))
		require.DirExists(t, source)
		switch m.ContainerPath {
		case "/.sofa/ro":
			script, err := os.ReadFile(filepath.Join(source, "bundle", "config", "check.sh"))
			require.NoError(t, err)
			require.Equal(t, "exit 0\n", string(script))
		case "/.sofa/harness/h0":
			plugin, err := os.ReadFile(filepath.Join(source, binary))
			require.NoError(t, err)
			require.Equal(t, "plugin fixture", string(plugin))
		}
	}
}

func requireRPCManagedWorkerTool(t *testing.T, host *recordingSandboxRPC, runner *WorkerRunner, containerName string) {
	t.Helper()
	require.NotEmpty(t, containerName)
	toolExec := runner.toolExecForContainer(containerName, nil)
	require.NotNil(t, toolExec)
	host.onExec = func(_ context.Context, _ sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		for _, chunk := range []sb.ExecStreamChunk{{Stream: "stdout", Data: []byte("first")}, {Stream: "stderr", Data: []byte("diagnostic")}, {Stream: "stdout", Data: []byte("-second")}} {
			if err := send(chunk); err != nil {
				return sb.ExecStreamResult{}, err
			}
		}
		return sb.ExecStreamResult{ExitCode: 7}, nil
	}
	var liveOut, liveErr bytes.Buffer
	ctx := sandboxruntime.WithExecOutputStreams(t.Context(), &liveOut, &liveErr)
	argv := []string{"fixture-tool", "uncooked arg"}
	env := map[string]string{"FIXTURE_MODE": "managed"}
	stdin := []byte(`{"mode":"managed"}`)
	stdout, stderr, exitCode, err := toolExec(ctx, "sub", argv, env, stdin)
	host.onExec = nil
	require.NoError(t, err)
	require.Equal(t, 7, exitCode)
	require.Equal(t, "first-second", stdout)
	require.Equal(t, "diagnostic", stderr)
	require.Equal(t, stdout, liveOut.String())
	require.Equal(t, stderr, liveErr.String())
	requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1")
	require.Equal(t, sb.ExecStreamRequest{ContainerID: "container-1", WorkingDir: "/workspace/sub", Command: argv, Env: env, Stdin: stdin}, host.execs[0])
}

func TestSandboxRPCSofaWorkerExecutorPreservesInjectedEngine(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	proxy := rpcCutoverProxy{socket: filepath.Join(t.TempDir(), "proxy.sock")}
	embedded := &rpcCutoverEmbeddedEngine{}
	tempRoot := t.TempDir()
	pluginCache := t.TempDir()
	bundle := prepareRPCWorker(t, &SofaWorkerExecutor{SandboxEngine: embedded}, rpcCutoverRuntime{host: host, proxy: proxy}, SofaWorkerTaskPayload{
		TempRoot: tempRoot, PluginResolve: SofaPluginResolvePayload{CacheRoot: pluginCache},
	})
	_, err := bundle.deps.SandboxEngine.StartManagedContainer(t.Context(), sandboxruntime.ManagedContainerSpec{ContainerName: "embedded"})
	require.NoError(t, err)
	require.Equal(t, "embedded", embedded.seen.ContainerName)
	require.Equal(t, proxy.SocketPath(), embedded.seen.LLMProxySocketPath)
	require.Equal(t, tempRoot, bundle.request.TempRoot)
	require.Equal(t, pluginCache, bundle.request.PluginResolveOpts.CacheRoot)
	rel, err := filepath.Rel(host.caps.ScratchDir, bundle.request.BundleDir)
	require.NoError(t, err)
	require.False(t, filepath.IsLocal(rel), "embedded bundle was relocated to scratch")
	requireRPCCalls(t, host)
}

func TestSandboxRPCEngineExecBoundsCaptureWithoutTruncatingLiveOutput(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	capBytes := sandboxruntime.DefaultMaxCapturedStdioBytes + 1
	data := bytes.Repeat([]byte("z"), capBytes+32)
	host.onExec = func(_ context.Context, _ sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		var wg sync.WaitGroup
		var stderrErr error
		wg.Go(func() { stderrErr = send(sb.ExecStreamChunk{Stream: "stderr", Data: []byte("diagnostic")}) })
		stdoutErr := send(sb.ExecStreamChunk{Stream: "stdout", Data: data})
		wg.Wait()
		return sb.ExecStreamResult{}, errors.Join(stdoutErr, stderrErr)
	}
	var liveStdout, liveStderr bytes.Buffer
	require.Empty(t, host.calls)
	result, err := engine.ExecStream(t.Context(), "", host.caps.ScratchDir, []string{"fixture"}, nil, nil, &liveStdout, &liveStderr)
	require.NoError(t, err)
	require.NoError(t, engine.Close(t.Context()))
	require.Len(t, result.Stdout, capBytes)
	require.True(t, bytes.Equal(data[:capBytes], []byte(result.Stdout)))
	require.True(t, bytes.Equal(data, liveStdout.Bytes()))
	require.Equal(t, "diagnostic", result.Stderr)
	require.Equal(t, result.Stderr, liveStderr.String())
}

type rpcTrackedFile struct {
	content string
	mode    os.FileMode
}

type rpcTrackedWorktreeGit struct {
	base     map[string]rpcTrackedFile
	calls    []string
	reverted []string
}

func (g *rpcTrackedWorktreeGit) StatusPaths(_ context.Context, dir string) ([]corespec.ChangedPath, error) {
	g.calls = append(g.calls, "status")
	rels := make([]string, 0, len(g.base))
	for rel := range g.base {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	var changed []corespec.ChangedPath
	for _, rel := range rels {
		head := g.base[rel]
		full := filepath.Join(dir, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) {
			changed = append(changed, corespec.ChangedPath{Path: rel})
			continue
		}
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, err
		}
		if string(data) != head.content || info.Mode().Perm() != head.mode {
			changed = append(changed, corespec.ChangedPath{Path: rel})
		}
	}
	return changed, nil
}

func (g *rpcTrackedWorktreeGit) RevertPaths(_ context.Context, dir string, paths []string) error {
	g.calls = append(g.calls, "revert")
	g.reverted = append(g.reverted, paths...)
	for _, rel := range paths {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		head, ok := g.base[rel]
		if !ok {
			_ = os.Remove(full)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(full, []byte(head.content), head.mode); err != nil {
			return err
		}
		if err := os.Chmod(full, head.mode); err != nil {
			return err
		}
	}
	return nil
}

type rpcScriptedWorktreeGit struct {
	statuses [][]corespec.ChangedPath
	calls    []string
	reverted []string
}

func (g *rpcScriptedWorktreeGit) StatusPaths(context.Context, string) ([]corespec.ChangedPath, error) {
	g.calls = append(g.calls, "status")
	if len(g.statuses) == 0 {
		return nil, nil
	}
	next := g.statuses[0]
	g.statuses = g.statuses[1:]
	return next, nil
}

func (g *rpcScriptedWorktreeGit) RevertPaths(_ context.Context, _ string, paths []string) error {
	g.calls = append(g.calls, "revert")
	g.reverted = append(g.reverted, paths...)
	return nil
}

func TestSandboxRPCEngineRequireCleanWorktreeDelta(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(string) error
		wantDirty bool
	}{
		{name: "no-op", mutate: func(string) error { return nil }},
		{name: "write-head-content", mutate: func(path string) error {
			return os.WriteFile(path, []byte("base\n"), 0o640)
		}, wantDirty: true},
		{name: "mode-only", mutate: func(path string) error {
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			mode := info.Mode().Perm()
			if runtime.GOOS == "windows" {
				if mode&0o200 != 0 {
					return os.Chmod(path, 0o444) //nolint:tmgocheck // Windows branch intentionally maps the read-only bit to 0o444
				}
				return os.Chmod(path, 0o666)
			}
			return os.Chmod(path, 0o755)
		}, wantDirty: true},
	}
	for _, mode := range []string{"host", "docker"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				testRPCRunTrackedWorktreeDelta(t, mode, tc.mutate, tc.wantDirty)
			})
		}
	}
}

func testRPCRunTrackedWorktreeDelta(t *testing.T, mode string, mutate func(string) error, wantDirty bool) {
	t.Helper()
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	workspace := rpcTestDir(t, scratch, "workspace")
	rpcTestDir(t, workspace, "sub")
	rpcTestDir(t, workspace, ".git")
	tracked := filepath.Join(workspace, "tracked.txt")
	require.NoError(t, os.WriteFile(tracked, []byte("edit\n"), 0o640))
	require.NoError(t, os.Chmod(tracked, 0o640))
	before, err := os.Stat(tracked)
	require.NoError(t, err)
	baselinePerm := before.Mode().Perm()
	ga := &rpcTrackedWorktreeGit{base: map[string]rpcTrackedFile{
		"tracked.txt": {content: "base\n", mode: baselinePerm},
	}}
	batch := rpcWorktreeBatch(t, host, mode, workspace)
	host.onExec = func(context.Context, sb.ExecStreamRequest, func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		return sb.ExecStreamResult{}, mutate(tracked)
	}
	engine := newSandboxRPCEngine(host, ga, false, sandboxRPCEngineOptions{})
	failure, err := engine.RunCommands(t.Context(), batch)
	require.NoError(t, err)
	if wantDirty {
		require.NotNil(t, failure)
		require.Equal(t, []string{"tracked.txt"}, failure.DirtyPaths)
	} else {
		require.Nil(t, failure)
		after, statErr := os.Stat(tracked)
		require.NoError(t, statErr)
		require.True(t, after.ModTime().Equal(before.ModTime()), "no-op guard must not touch the file")
	}
	data, readErr := os.ReadFile(tracked)
	require.NoError(t, readErr)
	require.Equal(t, "edit\n", string(data))
	info, statErr := os.Stat(tracked)
	require.NoError(t, statErr)
	require.Equal(t, baselinePerm, info.Mode().Perm())
	require.Empty(t, ga.reverted)
	if mode == "host" {
		require.NoError(t, engine.Close(t.Context()))
	}
}

func rpcWorktreeBatch(t *testing.T, host *recordingSandboxRPC, mode, workspace string) sandboxruntime.CommandBatchSpec {
	t.Helper()
	scratch := host.caps.ScratchDir
	sandboxCfg := sandboxspec.SandboxConfig{Runtime: mode, Network: "host"}
	if mode == "docker" {
		sandboxCfg = sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge"}
	}
	return sandboxruntime.CommandBatchSpec{
		Sandbox:          sandboxCfg,
		HostWorkspaceDir: workspace,
		BundleDir:        rpcTestDir(t, scratch, "plan"),
		ImportsDir:       rpcTestDir(t, scratch, "imports"),
		ArtifactsDir:     rpcTestDir(t, scratch, "artifacts"),
		ContainerRoot:    "/.sofa",
		Commands: []sandboxruntime.CommandSpec{{
			Name: "guard", Timeout: "10s", Command: []string{"true"}, WorkingDir: "sub", RequireCleanWorktree: true,
		}},
	}
}

func TestSandboxRPCEngineRequireCleanWorktreeRenameCounterpart(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	workspace := rpcTestDir(t, scratch, "workspace")
	rpcTestDir(t, workspace, "sub")
	rpcTestDir(t, workspace, ".git")
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "tracked.txt"), []byte("edit"), 0o600))
	ga := &rpcScriptedWorktreeGit{statuses: [][]corespec.ChangedPath{
		{{Path: "tracked.txt"}},
		{{Path: "moved.txt", OldPath: "clean.txt"}},
	}}
	batch := rpcWorktreeBatch(t, host, "host", workspace)
	engine := newSandboxRPCEngine(host, ga, false, sandboxRPCEngineOptions{})
	failure, err := engine.RunCommands(t.Context(), batch)
	require.NoError(t, err)
	require.NotNil(t, failure)
	require.Equal(t, []string{"clean.txt", "moved.txt"}, failure.DirtyPaths)
	require.Equal(t, []string{"clean.txt", "moved.txt"}, ga.reverted)
	require.NoError(t, engine.Close(t.Context()))
}

func TestSandboxRPCEngineRequireCleanWorktreeLiteralPath(t *testing.T) {
	for _, mode := range []string{"host", "docker"} {
		t.Run(mode+"/rewrite-spaced-file", func(t *testing.T) {
			testRPCLiteralPathRewrite(t, mode)
		})
		t.Run(mode+"/restore-preexisting-spaced-edit", func(t *testing.T) {
			testRPCLiteralPathRestorePreEdit(t, mode)
		})
	}
}

const (
	rpcSpacedWorktreeRel  = " report.txt"
	rpcSiblingWorktreeRel = "report.txt"
)

type rpcLiteralWorktreeFixture struct {
	host      *recordingSandboxRPC
	engine    *sandboxRPCEngine
	git       *rpcTrackedWorktreeGit
	workspace string
	spaced    string
	sibling   string
}

func newRPCLiteralWorktreeFixture(t *testing.T) rpcLiteralWorktreeFixture {
	t.Helper()
	host := newRecordingSandboxRPC(t)
	workspace := rpcTestDir(t, host.caps.ScratchDir, "workspace")
	rpcTestDir(t, workspace, "sub")
	rpcTestDir(t, workspace, ".git")
	spaced := filepath.Join(workspace, rpcSpacedWorktreeRel)
	sibling := filepath.Join(workspace, rpcSiblingWorktreeRel)
	require.NoError(t, os.WriteFile(spaced, []byte("base"), 0o600))
	require.NoError(t, os.Chmod(spaced, 0o600))
	require.NoError(t, os.WriteFile(sibling, []byte("sibling"), 0o600))
	require.NoError(t, os.Chmod(sibling, 0o600))
	gitAdapter := &rpcTrackedWorktreeGit{base: map[string]rpcTrackedFile{
		rpcSpacedWorktreeRel:  {content: "base", mode: 0o600},
		rpcSiblingWorktreeRel: {content: "sibling", mode: 0o600},
	}}
	engine := newSandboxRPCEngine(host, gitAdapter, false, sandboxRPCEngineOptions{})
	t.Cleanup(func() { _ = engine.Close(context.Background()) })
	return rpcLiteralWorktreeFixture{
		host: host, engine: engine, git: gitAdapter, workspace: workspace, spaced: spaced, sibling: sibling,
	}
}

func testRPCLiteralPathRewrite(t *testing.T, mode string) {
	t.Helper()
	fixture := newRPCLiteralWorktreeFixture(t)
	fixture.host.onExec = func(context.Context, sb.ExecStreamRequest, func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		return sb.ExecStreamResult{}, os.WriteFile(fixture.spaced, []byte("formatter output"), 0o600)
	}
	batch := rpcWorktreeBatch(t, fixture.host, mode, fixture.workspace)
	failure, err := fixture.engine.RunCommands(t.Context(), batch)
	require.NoError(t, err)
	require.NotNil(t, failure)
	require.Equal(t, []string{rpcSpacedWorktreeRel}, failure.DirtyPaths)
	requireRPCFileContent(t, fixture.spaced, "base")
	requireRPCFileContent(t, fixture.sibling, "sibling")
	require.Equal(t, []string{rpcSpacedWorktreeRel}, fixture.git.reverted)
}

func testRPCLiteralPathRestorePreEdit(t *testing.T, mode string) {
	t.Helper()
	fixture := newRPCLiteralWorktreeFixture(t)
	require.NoError(t, os.WriteFile(fixture.spaced, []byte("preexisting edit"), 0o600))
	require.NoError(t, os.Chmod(fixture.spaced, 0o600))
	fixture.host.onExec = func(context.Context, sb.ExecStreamRequest, func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		return sb.ExecStreamResult{}, os.WriteFile(fixture.spaced, []byte("base"), 0o600)
	}
	batch := rpcWorktreeBatch(t, fixture.host, mode, fixture.workspace)
	failure, err := fixture.engine.RunCommands(t.Context(), batch)
	require.NoError(t, err)
	require.NotNil(t, failure)
	require.Equal(t, []string{rpcSpacedWorktreeRel}, failure.DirtyPaths)
	requireRPCFileContent(t, fixture.spaced, "preexisting edit")
	requireRPCFileContent(t, fixture.sibling, "sibling")
	require.Empty(t, fixture.git.reverted)
}

func requireRPCFileContent(t *testing.T, fullPath, want string) {
	t.Helper()
	data, err := os.ReadFile(fullPath)
	require.NoError(t, err)
	require.Equal(t, want, string(data))
}

func TestRPCWorktreeRelPreservesLiteralPaths(t *testing.T) {
	for _, raw := range []string{rpcSpacedWorktreeRel, "report.txt ", "dir /file ", " report.txt ", " "} {
		rel, err := rpcWorktreeRel(raw)
		require.NoError(t, err, "raw=%q", raw)
		require.Equal(t, raw, rel, "raw=%q", raw)
	}
	rel, err := rpcWorktreeRel("dir/")
	require.NoError(t, err)
	require.Equal(t, "dir", rel)
	if runtime.GOOS == "windows" {
		_, err = rpcWorktreeRel(`dir\file`)
		require.Error(t, err)
	} else {
		rel, err = rpcWorktreeRel(`dir\file`)
		require.NoError(t, err)
		require.Equal(t, `dir\file`, rel)
	}
	for _, raw := range []string{
		"", "/abs", "C:/drive", "C:relative", "../escape", "a/../b", "./a",
		"a//b", ".git", ".git/config", "sub/.git/x", "a/b//",
	} {
		_, err := rpcWorktreeRel(raw)
		require.Error(t, err, "raw=%q", raw)
	}
}

type rpcArgParityEnv struct {
	host                                  *recordingSandboxRPC
	workspace, bundle, imports, artifacts string
}

func newRPCArgParityEnv(t *testing.T) rpcArgParityEnv {
	t.Helper()
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	workspace := rpcTestDir(t, scratch, "workspace")
	rpcTestDir(t, workspace, ".git")
	bundle := rpcTestDir(t, scratch, "plan")
	rpcTestDir(t, bundle, "config")
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "check.sh"), []byte("exit 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "ready"), []byte("ready\n"), 0o600))
	imports := rpcTestDir(t, scratch, "imports")
	require.NoError(t, os.WriteFile(filepath.Join(imports, "item.txt"), []byte("import\n"), 0o600))
	artifacts := rpcTestDir(t, scratch, "artifacts")
	require.NoError(t, os.WriteFile(filepath.Join(artifacts, "out.txt"), []byte("artifact\n"), 0o600))
	return rpcArgParityEnv{host: host, workspace: workspace, bundle: bundle, imports: imports, artifacts: artifacts}
}

func TestSandboxRPCEngineRunCommandsArgParity(t *testing.T) {
	t.Run("long-lived-dual-root", testRPCLongLivedArgParity)
	t.Run("ephemeral-canonical", testRPCEphemeralArgParity)
	t.Run("host", testRPCHostArgParity)
}

func testRPCLongLivedArgParity(t *testing.T) {
	env := newRPCArgParityEnv(t)
	managed := rpcManagedSpec(t, env.host)
	managed.HostWorkspaceDir = env.workspace
	engine := newSandboxRPCEngine(env.host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.StartManagedContainer(t.Context(), managed)
	require.NoError(t, err)
	batch := sandboxruntime.CommandBatchSpec{
		Sandbox: managed.Sandbox, ContainerName: managed.ContainerName,
		HostWorkspaceDir: env.workspace, BundleDir: env.bundle, ImportsDir: env.imports, ArtifactsDir: env.artifacts,
		ContainerRoot: "/.sofa", ContainerBundleRoot: sandboxruntime.ContainerROBundleDir,
		Commands: []sandboxruntime.CommandSpec{{Name: "args", Timeout: "10s", Command: []string{
			"sh", "config/check.sh", "ready", "/.sofa/imports/item.txt", "/.sofa/artifacts/out.txt",
		}}},
	}
	_, err = engine.RunCommands(t.Context(), batch)
	require.NoError(t, err)
	require.Equal(t, []string{
		"sh", "/.sofa/ro/bundle/config/check.sh", "ready", "/.sofa/ro/imports/item.txt", "/.sofa/rw/artifacts/out.txt",
	}, env.host.execs[0].Command)
}

func testRPCEphemeralArgParity(t *testing.T) {
	env := newRPCArgParityEnv(t)
	engine := newSandboxRPCEngine(env.host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.RunCommands(t.Context(), sandboxruntime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge"},
		HostWorkspaceDir: env.workspace, BundleDir: env.bundle, ImportsDir: env.imports, ArtifactsDir: env.artifacts,
		ContainerRoot: "/.sofa",
		Commands: []sandboxruntime.CommandSpec{{Name: "args", Timeout: "10s", Command: []string{
			"sh", "config/check.sh", "ready", "/.sofa/ro/imports/item.txt", "/.sofa/rw/artifacts/out.txt",
		}}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"sh", "/.sofa/bundle/config/check.sh", "ready", "/.sofa/imports/item.txt", "/.sofa/artifacts/out.txt",
	}, env.host.execs[0].Command)
}

func testRPCHostArgParity(t *testing.T) {
	env := newRPCArgParityEnv(t)
	engine := newSandboxRPCEngine(env.host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.RunCommands(t.Context(), sandboxruntime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
		HostWorkspaceDir: env.workspace, BundleDir: env.bundle, ImportsDir: env.imports, ArtifactsDir: env.artifacts,
		ContainerRoot: "/.sofa",
		Commands: []sandboxruntime.CommandSpec{{Name: "args", Timeout: "10s", Command: []string{
			"sh", "config/check.sh", "ready", "/.sofa/imports/item.txt", "/.sofa/artifacts/out.txt",
		}}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"sh", filepath.Join(env.bundle, "config", "check.sh"), "ready",
		filepath.Join(env.imports, "item.txt"), filepath.Join(env.artifacts, "out.txt"),
	}, env.host.execs[0].Command)
	require.NoError(t, engine.Close(t.Context()))
}

func TestSandboxRPCEngineScratchRelativeWorkDir(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	workspace := rpcTestDir(t, scratch, "workspace")
	rpcTestDir(t, workspace, "sub")
	subAbs, err := sandboxruntime.ResolveHostWorkingDir(workspace, "sub")
	require.NoError(t, err)
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	_, err = engine.ExecStream(t.Context(), "", subAbs, []string{"fixture"}, nil, nil, nil, nil)
	require.NoError(t, err)
	_, err = engine.Exec(t.Context(), "", scratch, []string{"root"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "workspace/sub", host.execs[0].WorkingDir)
	require.Equal(t, ".", host.execs[1].WorkingDir)
	sibling := rpcTestDir(t, filepath.Dir(scratch), "sibling")
	_, err = engine.Exec(t.Context(), "", sibling, []string{"no"}, nil, nil)
	require.Error(t, err)
	_, err = engine.Exec(t.Context(), "", "C:relative", []string{"no"}, nil, nil)
	require.Error(t, err)
	if runtime.GOOS == "windows" {
		other := "D:" + string(filepath.Separator) + "other"
		if strings.HasPrefix(strings.ToUpper(scratch), "D:") {
			other = "E:" + string(filepath.Separator) + "other"
		}
		_, err = engine.Exec(t.Context(), "", other, []string{"no"}, nil, nil)
		require.Error(t, err)
	}
	require.Len(t, host.execs, 2)
	require.NoError(t, engine.Close(t.Context()))
}

func rpcMountByTarget(t *testing.T, mounts []sb.ContainerMount, target string) sb.ContainerMount {
	t.Helper()
	for _, mount := range mounts {
		if mount.ContainerPath == target {
			return mount
		}
	}
	require.FailNowf(t, "missing mount", "target %q", target)
	return sb.ContainerMount{}
}

func TestSandboxRPCEngineEphemeralMountIsolation(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	scratch := host.caps.ScratchDir
	workspace := rpcTestDir(t, scratch, "workspace")
	rpcTestDir(t, workspace, ".git")
	bundle := rpcTestDir(t, scratch, "bundle")
	imports := rpcTestDir(t, scratch, "imports")
	artifacts := rpcTestDir(t, scratch, "artifacts")
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.RunCommands(t.Context(), sandboxruntime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge"},
		HostWorkspaceDir: workspace, BundleDir: bundle, ImportsDir: imports, ArtifactsDir: artifacts,
		ContainerRoot: "/.sofa", ContainerBundleRoot: "/.sofa/plan-bundle",
		Commands: []sandboxruntime.CommandSpec{{Name: "mounts", Timeout: "10s", Command: []string{"true"}}},
	})
	require.NoError(t, err)
	mounts := host.containers[0].Mounts
	require.Equal(t, sb.ContainerMount{
		HostSubpath: "bundle", ContainerPath: "/.sofa/plan-bundle", ReadOnly: true,
	}, rpcMountByTarget(t, mounts, "/.sofa/plan-bundle"))
	require.True(t, rpcMountByTarget(t, mounts, "/.sofa/imports").ReadOnly)
	require.True(t, rpcMountByTarget(t, mounts, "/.sofa/artifacts").ReadOnly)
	require.False(t, rpcMountByTarget(t, mounts, "/workspace").ReadOnly)
}

func TestSandboxRPCEngineCleanupDeadlines(t *testing.T) {
	t.Run("managed-stop-retains-live-deadline", testRPCManagedStopDeadline)
	t.Run("rollback-after-canceled-start", testRPCRollbackCleanupDeadline)
	t.Run("close-gets-detached-deadline", testRPCCloseDeadline)
}

func testRPCManagedStopDeadline(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	spec := rpcManagedSpec(t, host)
	_, err := engine.StartManagedContainer(t.Context(), spec)
	require.NoError(t, err)
	start := len(host.calls)
	stopCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stopDeadline, ok := stopCtx.Deadline()
	require.True(t, ok)
	require.NoError(t, engine.StopManagedContainer(stopCtx, spec.ContainerName))
	calls := host.calls[start:]
	require.Len(t, calls, 2)
	require.Equal(t, "remove", calls[0].method)
	require.Equal(t, "destroy", calls[1].method)
	for _, call := range calls {
		require.NoError(t, call.ctxErr)
		require.True(t, call.hasDeadline)
		require.WithinDuration(t, stopDeadline, call.deadline, time.Millisecond)
	}
}

func testRPCRollbackCleanupDeadline(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	spec := rpcManagedSpec(t, host)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host.fault = func(method string) error {
		switch method {
		case "start":
			cancel()
			return context.Canceled
		case "remove":
			return errors.New("simulated remove failure")
		default:
			return nil
		}
	}
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.StartManagedContainer(ctx, spec)
	require.ErrorIs(t, err, context.Canceled)
	methods := make([]string, len(host.calls))
	for i, call := range host.calls {
		methods[i] = call.method
	}
	require.Equal(t, []string{"sandbox", "container", "start", "remove", "destroy"}, methods)
	now := time.Now()
	for _, call := range host.calls[3:] {
		require.NoError(t, call.ctxErr)
		require.True(t, call.hasDeadline)
		require.True(t, call.deadline.After(now))
		require.WithinDuration(t, now.Add(rpcCleanupTimeout), call.deadline, 2*time.Second)
	}
}

func testRPCCloseDeadline(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	engine := newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})
	_, err := engine.Exec(t.Context(), "", host.caps.ScratchDir, []string{"fixture"}, nil, nil)
	require.NoError(t, err)
	start := len(host.calls)
	require.NoError(t, engine.Close(context.Background()))
	calls := host.calls[start:]
	require.Len(t, calls, 2)
	require.Equal(t, "remove", calls[0].method)
	require.Equal(t, "destroy", calls[1].method)
	for _, call := range calls {
		require.NoError(t, call.ctxErr)
		require.True(t, call.hasDeadline)
	}
}

func writeRPCCachedReleaseHarness(t *testing.T, cacheRoot string) nibharness.PluginLockFile {
	t.Helper()
	const sum = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cacheDir := filepath.Join(cacheRoot, "github.com", "acme", "fixture", "1.2.3", "linux_amd64")
	rpcTestDir(t, cacheDir)
	binary := filepath.Join(cacheDir, "sofa-harness-fixture")
	require.NoError(t, os.WriteFile(binary, []byte("cached release fixture"), 0o700))
	require.NoError(t, os.Chmod(binary, 0o700))
	marker := filepath.Join(cacheDir, ".verified.sha256")
	require.NoError(t, os.WriteFile(marker, []byte(sum+"\n"), 0o600))
	require.NoError(t, os.Chmod(marker, 0o600))
	return nibharness.PluginLockFile{
		FormatVersion: nibharness.LockFormatVersion,
		Plugins: []nibharness.PluginLockEntry{{
			Name: "fixture", Source: "github.com/acme/fixture", Version: "1.2.3",
			VerifiedSignature: "none",
			Assets: map[string]nibharness.PluginAsset{
				"linux_amd64": {Filename: "sofa-harness-fixture_linux_amd64.zip", SHA256: sum},
			},
		}},
	}
}

func TestSandboxRPCSofaWorkerExecutorStagesCachedReleaseHarness(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	installRPCHarnessDispatcher(t)
	externalCache := t.TempDir()
	lockFile := writeRPCCachedReleaseHarness(t, externalCache)
	bundle := prepareRPCWorker(t, &SofaWorkerExecutor{}, rpcCutoverRuntime{host: host}, SofaWorkerTaskPayload{
		RepoURL: "https://repo.example.invalid", BasedSource: "main", SystemPrompt: "fixture prompt",
		Worker:    workerspec.Config{Sandbox: rpcWorkerRef("sandbox.rpc"), Harness: rpcWorkerRef("harness.fixture")},
		Sandboxes: map[string]sandboxspec.SandboxConfig{"sandbox.rpc": {Runtime: "docker", Network: "bridge", Image: "alpine:3"}},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.fixture": {
			Name: "fixture", Source: "github.com/acme/fixture", Version: "1.2.3", Signature: harnessspec.SignatureModeNone,
		}},
		TargetPlatform: &harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		PluginResolve:  SofaPluginResolvePayload{CacheRoot: externalCache, LockFile: lockFile},
	})
	require.Equal(t, externalCache, bundle.request.PluginResolveOpts.CacheRoot)
	runner, err := NewWorkerRunner(bundle.deps)
	require.NoError(t, err)
	st, cleanup := prepareRPCWorkerEpoch(t, runner, bundle.request)
	startErr := runner.prepareRunWorkspace(withRPCHarnessScratch(t.Context(), host.caps.ScratchDir), bundle.request, st, cleanup)
	require.NoError(t, startErr)
	mount := rpcMountByTarget(t, host.containers[0].Mounts, "/.sofa/harness/h0")
	source := filepath.Join(host.caps.ScratchDir, filepath.FromSlash(mount.HostSubpath))
	requireRPCUnderScratch(t, host.caps.ScratchDir, source)
	require.True(t, mount.ReadOnly)
	data, err := os.ReadFile(filepath.Join(source, "sofa-harness-fixture"))
	require.NoError(t, err)
	require.Equal(t, "cached release fixture", string(data))
}
