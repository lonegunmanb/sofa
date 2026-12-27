package worker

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
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const sandboxFixtureImage = "unit.test/sandbox:fixture"
const sandboxFixtureDockerHost = "tcp://dind.unit.test:2376"

type sandboxEngineCall struct {
	op, name string
	ctxErr   error
}

type sandboxEngineSpy struct {
	mu         sync.Mutex
	calls      []sandboxEngineCall
	started    []sandboxruntime.GenericContainerSpec
	dindSpecs  []sandboxruntime.GenericDinDSpec
	startHook  func(context.Context) error
	dindHook   func(context.Context) error
	removeHook func(context.Context)
	execHook   func(context.Context, io.Reader, io.Writer, io.Writer) (sandboxruntime.ExecResult, error)
}

var _ sandboxruntime.GenericSandboxEngine = (*sandboxEngineSpy)(nil)

func (e *sandboxEngineSpy) record(ctx context.Context, op, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, sandboxEngineCall{op: op, name: name, ctxErr: ctx.Err()})
}

func (e *sandboxEngineSpy) snapshot() []sandboxEngineCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sandboxEngineCall(nil), e.calls...)
}

func (e *sandboxEngineSpy) CreateSandboxNetwork(ctx context.Context, _ sandboxruntime.ContainerBackend, name string) error {
	e.record(ctx, "create-network", name)
	return nil
}

func (e *sandboxEngineSpy) RemoveSandboxNetwork(ctx context.Context, _ sandboxruntime.ContainerBackend, name string) error {
	e.record(ctx, "remove-network", name)
	return nil
}

func (e *sandboxEngineSpy) StartSandboxDinDSidecar(ctx context.Context, spec sandboxruntime.GenericDinDSpec) (sandboxruntime.GenericDinDHandle, error) {
	e.record(ctx, "start-dind", spec.NetworkName)
	e.mu.Lock()
	e.dindSpecs = append(e.dindSpecs, spec)
	e.mu.Unlock()
	if e.dindHook != nil {
		if err := e.dindHook(ctx); err != nil {
			return sandboxruntime.GenericDinDHandle{}, err
		}
	}
	return sandboxruntime.GenericDinDHandle{
		SidecarName: "sidecar-" + spec.NetworkName, NetworkName: spec.NetworkName,
		DockerHost: sandboxFixtureDockerHost, ClientCertHostDir: spec.ClientExportHostDir, Backend: spec.Backend,
	}, nil
}

func (e *sandboxEngineSpy) StopSandboxDinDSidecar(ctx context.Context, handle sandboxruntime.GenericDinDHandle) error {
	e.record(ctx, "stop-dind", handle.SidecarName)
	return nil
}

func (e *sandboxEngineSpy) StartGenericContainer(ctx context.Context, spec sandboxruntime.GenericContainerSpec) (sandboxruntime.GenericContainerResult, error) {
	e.record(ctx, "start-container", spec.ContainerName)
	e.mu.Lock()
	e.started = append(e.started, spec)
	e.mu.Unlock()
	if e.startHook != nil {
		if err := e.startHook(ctx); err != nil {
			return sandboxruntime.GenericContainerResult{}, err
		}
	}
	ports := make(map[uint32]uint32, len(spec.ExposePorts))
	for _, port := range spec.ExposePorts {
		ports[port] = 18080
	}
	return sandboxruntime.GenericContainerResult{ContainerName: spec.ContainerName, ForwardedPorts: ports}, nil
}

func (e *sandboxEngineSpy) ExecStreamRaw(ctx context.Context, name, _ string, _ []string, _ map[string]string, stdin io.Reader, stdout, stderr io.Writer) (sandboxruntime.ExecResult, error) {
	e.record(ctx, "exec", name)
	if e.execHook == nil {
		return sandboxruntime.ExecResult{}, errors.New("unexpected engine exec")
	}
	return e.execHook(ctx, stdin, stdout, stderr)
}

func (e *sandboxEngineSpy) RemoveContainer(ctx context.Context, name string) error {
	e.record(ctx, "remove-container", name)
	if e.removeHook != nil {
		e.removeHook(ctx)
	}
	return nil
}

var sandboxFixtureOwner = model.OwnerRef{Namespace: "unit", Kind: "fixture", ID: "owner"}

func configureSandboxFixture(opts *Options, engine *sandboxEngineSpy, root string, policy NamespaceSandboxPolicy) {
	opts.SandboxEngine = engine
	runtimes := "docker,podman,nerdctl,katacontainer"
	if opts.Capacity.AllowHostSandbox {
		runtimes += ",host"
	}
	opts.Capacity.Attributes = map[string]string{"runtime": runtimes}
	opts.SandboxPolicy = WorkerSandboxPolicy{ScratchRoot: root, Namespaces: map[string]NamespaceSandboxPolicy{"unit": policy}}
}

func prepareSandboxFixture(t *testing.T, engine *sandboxEngineSpy, policy NamespaceSandboxPolicy, limits model.ResourceRequest, devices []model.AllocatedDevice, resolved *secrets.ResolvedSecrets, proxy *llmproxy.Attempt) (*TaskWorker, *activeTask, *taskSandboxManager) {
	t.Helper()
	return prepareSandboxFixtureWithHostSupport(t, engine, policy, limits, devices, resolved, proxy, true)
}

func prepareSandboxFixtureWithHostSupport(t *testing.T, engine *sandboxEngineSpy, policy NamespaceSandboxPolicy, limits model.ResourceRequest, devices []model.AllocatedDevice, resolved *secrets.ResolvedSecrets, proxy *llmproxy.Attempt, allowHost bool) (*TaskWorker, *activeTask, *taskSandboxManager) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "scratch")
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, noopExec(), func(opts *Options) {
		opts.Capacity.AllowHostSandbox = allowHost
		configureSandboxFixture(opts, engine, root, policy)
	})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	act := &activeTask{
		ctx: ctx, cancel: cancel, done: make(chan struct{}), pauseCh: make(chan struct{}),
		assign: executor.AssignedTask{
			TaskID: "task-sandbox", Generation: 3, Attempt: 2,
			Spec: model.TaskSpec{Owner: sandboxFixtureOwner, Resources: limits},
		},
		allocatedDevices: devices, secrets: resolved, proxy: proxy,
	}
	m, err := w.prepareTaskSandbox(act, resolved, proxy)
	require.NoError(t, err)
	require.NotNil(t, m)
	act.sandboxes = m
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	return w, act, m
}

func createSandboxFixture(t *testing.T, m executor.SandboxManager, req executor.SandboxCreateRequest) executor.SandboxHandle {
	t.Helper()
	sb, err := m.CreateSandbox(t.Context(), req)
	require.NoError(t, err)
	require.NotEmpty(t, sb.SandboxID)
	return sb
}

func createSandboxContainer(t *testing.T, m executor.SandboxManager, req executor.ContainerCreateRequest) executor.ContainerHandle {
	t.Helper()
	ctr, err := m.CreateContainer(t.Context(), req)
	require.NoError(t, err)
	require.NotEmpty(t, ctr.ContainerID)
	return ctr
}

func startSandboxContainer(t *testing.T, m executor.SandboxManager, ctr executor.ContainerHandle) executor.ContainerStartResult {
	t.Helper()
	res, err := m.StartContainer(t.Context(), ctr.ContainerID)
	require.NoError(t, err)
	require.Equal(t, ctr.ContainerID, res.ContainerID)
	return res
}

func startedSandboxContainer(t *testing.T, m executor.SandboxManager, sb executor.SandboxHandle, image string, ports ...uint32) executor.ContainerHandle {
	t.Helper()
	ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", Image: image, ExposePorts: ports})
	startSandboxContainer(t, m, ctr)
	return ctr
}

func TestTaskSandboxManagerRuntimeAndNetworkPolicy(t *testing.T) {
	invalid, denied := executor.ErrSandboxInvalidArgument, executor.ErrSandboxPermissionDenied
	for _, tc := range []struct {
		name, runtime, network string
		nesting, allowNesting  bool
		want                   error
	}{
		{name: "empty runtime", want: invalid},
		{name: "outside namespace allowlist", runtime: "podman", want: denied},
		{name: "container default", runtime: "docker"},
		{name: "container none", runtime: "docker", network: "none"},
		{name: "container bridge", runtime: "docker", network: "bridge"},
		{name: "container host denied", runtime: "docker", network: "host", want: denied},
		{name: "container custom denied", runtime: "docker", network: "container:other", want: denied},
		{name: "host default", runtime: "host"},
		{name: "host explicit", runtime: "host", network: "host"},
		{name: "host bridge rejected", runtime: "host", network: "bridge", want: invalid},
		{name: "host none rejected", runtime: "host", network: "none", want: invalid},
		{name: "host nesting always denied", runtime: "host", nesting: true, allowNesting: true, want: denied},
		{name: "nesting policy denied", runtime: "docker", network: "bridge", nesting: true, want: denied},
		{name: "nesting without network rejected", runtime: "docker", network: "none", nesting: true, allowNesting: true, want: invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sandboxEngineSpy{}
			policy := NamespaceSandboxPolicy{AllowedRuntimes: []string{"docker", "host"}, AllowDockerNesting: tc.allowNesting}
			_, _, m := prepareSandboxFixture(t, engine, policy, model.ResourceRequest{}, nil, nil, nil)
			scratch := m.Capabilities().ScratchDir
			sb, err := m.CreateSandbox(t.Context(), executor.SandboxCreateRequest{Runtime: tc.runtime, Network: tc.network, DockerNesting: tc.nesting})
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Empty(t, sb.SandboxID)
				require.Empty(t, engine.snapshot())
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, sb.SandboxID)
			assertSandboxScratch(t, scratch)
			if tc.runtime == "host" {
				require.Empty(t, engine.snapshot())
			}
		})
	}
}

func TestTaskSandboxManagerHostRuntimeMatchesWorkerAdvertisement(t *testing.T) {
	policy := NamespaceSandboxPolicy{AllowedRuntimes: []string{"host"}}
	for _, tc := range []struct {
		name      string
		allowHost bool
	}{
		{name: "enabled worker advertises host", allowHost: true},
		{name: "disabled worker omits host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, m := prepareSandboxFixtureWithHostSupport(t, &sandboxEngineSpy{}, policy, model.ResourceRequest{}, nil, nil, nil, tc.allowHost)
			sb, err := m.CreateSandbox(t.Context(), executor.SandboxCreateRequest{Runtime: "host"})
			if !tc.allowHost {
				require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
				require.Empty(t, sb.SandboxID)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, sb.SandboxID)
		})
	}
}

func assertSandboxScratch(t *testing.T, scratch string) {
	t.Helper()
	require.True(t, filepath.IsAbs(scratch))
	info, err := os.Stat(scratch)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	}
}

func TestTaskSandboxManagerResourceFences(t *testing.T) {
	devices := []model.AllocatedDevice{
		{ID: "unit-device-a", Type: "gpu", Vendor: "unit-a"},
		{ID: "unit-device-b", Type: "gpu", Vendor: "unit-b"},
	}
	invalid, denied := executor.ErrSandboxInvalidArgument, executor.ErrSandboxPermissionDenied
	for _, tc := range []struct {
		name                  string
		uncapped, unallocated bool
		req                   executor.SandboxResources
		cpu                   int64
		mem                   uint64
		devices               []model.AllocatedDevice
		want                  error
	}{
		{name: "inherit each dimension", cpu: 1200, mem: 4096, devices: devices},
		{name: "at ceiling", req: executor.SandboxResources{MilliCPU: 1200, MemoryBytes: 4096}, cpu: 1200, mem: 4096, devices: devices},
		{name: "lower limits and device subset", req: executor.SandboxResources{MilliCPU: 800, MemoryBytes: 1024, Devices: []string{devices[1].ID}}, cpu: 800, mem: 1024, devices: devices[1:]},
		{name: "CPU only override", req: executor.SandboxResources{MilliCPU: 800}, cpu: 800, mem: 4096, devices: devices},
		{name: "memory only override", req: executor.SandboxResources{MemoryBytes: 1024}, cpu: 1200, mem: 1024, devices: devices},
		{name: "zero ceilings pass through", uncapped: true, unallocated: true, req: executor.SandboxResources{MilliCPU: 2000, MemoryBytes: math.MaxUint64}, cpu: 2000, mem: math.MaxUint64},
		{name: "zero limits stay zero", uncapped: true, unallocated: true},
		{name: "negative CPU", req: executor.SandboxResources{MilliCPU: -1}, want: invalid},
		{name: "above CPU ceiling", req: executor.SandboxResources{MilliCPU: 1201}, want: denied},
		{name: "above memory ceiling", req: executor.SandboxResources{MemoryBytes: math.MaxUint64}, want: denied},
		{name: "above memory by one", req: executor.SandboxResources{MemoryBytes: 4097}, want: denied},
		{name: "empty device ID", req: executor.SandboxResources{Devices: []string{""}}, want: invalid},
		{name: "duplicate device ID", req: executor.SandboxResources{Devices: []string{devices[0].ID, devices[0].ID}}, want: invalid},
		{name: "mixed allocated and unallocated", req: executor.SandboxResources{Devices: []string{devices[0].ID, "unallocated"}}, want: denied},
		{name: "no allocation to subset", unallocated: true, req: executor.SandboxResources{Devices: []string{devices[0].ID}}, want: denied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := model.ResourceRequest{MilliCPU: 1200, MemoryBytes: 4096, GPUCount: 2}
			grant := devices
			if tc.uncapped {
				limits.MilliCPU, limits.MemoryBytes = 0, 0
			}
			if tc.unallocated {
				grant = nil
			}
			engine := &sandboxEngineSpy{}
			_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, limits, grant, nil, nil)
			sb, err := m.CreateSandbox(t.Context(), executor.SandboxCreateRequest{Runtime: "docker", Network: "none", Resources: tc.req})
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Empty(t, sb.SandboxID)
				require.Empty(t, engine.snapshot())
				return
			}
			require.NoError(t, err)
			startedSandboxContainer(t, m, sb, sandboxFixtureImage)
			require.Len(t, engine.started, 1)
			got := engine.started[0]
			require.Equal(t, tc.cpu, got.MilliCPU)
			require.Equal(t, tc.mem, got.MemoryBytes)
			require.ElementsMatch(t, tc.devices, got.AllocatedDevices)
		})
	}
}

func TestTaskSandboxManagerNestingRollback(t *testing.T) {
	sidecarErr := errors.New("fixture sidecar did not start")
	engine := &sandboxEngineSpy{dindHook: func(context.Context) error { return sidecarErr }}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	req := executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true}
	sb, err := m.CreateSandbox(t.Context(), req)
	require.ErrorIs(t, err, sidecarErr)
	require.Empty(t, sb.SandboxID)
	calls := engine.snapshot()
	require.Len(t, calls, 3)
	network := calls[0].name
	require.NotEmpty(t, network)
	require.Equal(t, []sandboxEngineCall{
		{op: "create-network", name: network}, {op: "start-dind", name: network}, {op: "remove-network", name: network},
	}, calls)
	engine.dindHook = nil
	replacement := createSandboxFixture(t, m, req)
	require.NotEmpty(t, replacement.NetworkName)
	require.NoError(t, m.Close(t.Context()))
	require.Len(t, engine.snapshot(), 7, "failed attempt must not leave cleanup entries")
}

func TestTaskSandboxManagerContainerPolicy(t *testing.T) {
	invalid, denied := executor.ErrSandboxInvalidArgument, executor.ErrSandboxPermissionDenied
	for _, tc := range []struct {
		name, runtime string
		req           executor.ContainerCreateRequest
		proxy         *llmproxy.Attempt
		want          error
	}{
		{name: "legacy reserved prefix", req: executor.ContainerCreateRequest{Env: map[string]string{"sOfA_LlM_pRoXy_token": "fixture"}}, want: denied},
		{name: "neutral reserved prefix", req: executor.ContainerCreateRequest{Env: map[string]string{"nIb_LlM_pRoXy_socket": "fixture"}}, want: denied},
		{name: "proxy absent", req: executor.ContainerCreateRequest{UseLLMProxy: true}, want: denied},
		{name: "proxy incomplete", req: executor.ContainerCreateRequest{UseLLMProxy: true}, proxy: &llmproxy.Attempt{}, want: denied},
		{name: "unregistered named mount", req: executor.ContainerCreateRequest{Mounts: []executor.ContainerMount{{NamedMount: "unregistered", ContainerPath: "/mnt/fixture", ReadOnly: true}}}, want: denied},
		{name: "host image", runtime: "host", req: executor.ContainerCreateRequest{Image: sandboxFixtureImage}, want: invalid},
		{name: "host mount", runtime: "host", req: executor.ContainerCreateRequest{Mounts: []executor.ContainerMount{{HostSubpath: "fixture", ContainerPath: "/mnt/fixture"}}}, want: invalid},
		{name: "host ports", runtime: "host", req: executor.ContainerCreateRequest{ExposePorts: []uint32{8080}}, want: invalid},
		{name: "host command", runtime: "host", req: executor.ContainerCreateRequest{Command: []string{"fixture"}}, want: invalid},
		{name: "host args", runtime: "host", req: executor.ContainerCreateRequest{Args: []string{"fixture"}}, want: invalid},
		{name: "host proxy", runtime: "host", req: executor.ContainerCreateRequest{UseLLMProxy: true}, want: invalid},
		{name: "host reserved environment", runtime: "host", req: executor.ContainerCreateRequest{Env: map[string]string{"nIb_LlM_pRoXy_token": "fixture"}}, want: denied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sandboxEngineSpy{}
			_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, tc.proxy)
			mode := tc.runtime
			req := tc.req
			if mode == "" {
				mode, req.Image = "docker", sandboxFixtureImage
			}
			sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: mode})
			req.SandboxID = sb.SandboxID
			req.RoleName = "fixture"
			before := engine.snapshot()
			ctr, err := m.CreateContainer(t.Context(), req)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, ctr.ContainerID)
			require.Equal(t, before, engine.snapshot())
		})
	}
}

func TestTaskSandboxManagerStartPreservesEntrypointAndMountsDinD(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
	require.Equal(t, sandboxFixtureDockerHost, sb.DockerHost)
	require.Len(t, engine.dindSpecs, 1)
	scratch := m.Capabilities().ScratchDir
	require.Equal(t, ".nib-sandbox/"+sb.SandboxID+"/engine-tls", filepath.ToSlash(sb.DockerTLSCertSubpath))
	export := filepath.Join(scratch, sb.DockerTLSCertSubpath)
	spec := engine.dindSpecs[0]
	require.Equal(t, export, spec.ClientExportHostDir)
	require.Equal(t, sb.NetworkName, spec.NetworkName)
	if spec.TLSTempRoot != "" {
		rel, err := filepath.Rel(scratch, spec.TLSTempRoot)
		require.True(t, err != nil || !filepath.IsLocal(rel), "private TLS staging must stay outside scratch")
	}
	env := map[string]string{"DOCKER_HOST": "caller", "DOCKER_TLS_VERIFY": "0", "DOCKER_CERT_PATH": "caller", "FIXTURE": "keep"}
	req := executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", Image: sandboxFixtureImage, Env: env}
	ctr := createSandboxContainer(t, m, req)
	require.Empty(t, engine.started, "creation should only register a handle")
	startSandboxContainer(t, m, ctr)
	require.Len(t, engine.started, 1)
	got := engine.started[0]
	require.False(t, got.KeepAlive)
	require.Empty(t, got.Command)
	require.Empty(t, got.Args)
	require.Equal(t, sandboxFixtureImage, got.Image)
	require.Equal(t, sb.NetworkName, got.Network)
	require.Contains(t, got.Mounts, sandboxruntime.BindMount{Source: export, Target: "/.nib/engine-tls", ReadOnly: true})
	require.Equal(t, map[string]string{"DOCKER_HOST": sb.DockerHost, "DOCKER_TLS_VERIFY": "1", "DOCKER_CERT_PATH": "/.nib/engine-tls", "FIXTURE": "keep"}, got.Env)
	require.Equal(t, "caller", env["DOCKER_HOST"])
	_, err := m.StartContainer(t.Context(), ctr.ContainerID)
	require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
	require.Len(t, engine.started, 1)
}

// Probe 1: Close takes effect while an engine call is in flight.
// Probe 2: port forwarding checks ownership even for handles sharing a role name.
// Probe 3: the engine spy verifies exactly which resources are removed, and when.
// Probe 4: rollback after late success leaves no live handle or duplicate cleanup.
// Probe 5: TestTaskSandboxWorkerWiring crosses the JSON admission boundary.
func TestTaskSandboxManagerAdversarial(t *testing.T) {
	t.Run("close during sandbox creation", testTaskSandboxCloseDuringCreate)
	t.Run("double start and close during container start", testTaskSandboxCloseDuringStart)
	t.Run("forwarding ownership", testTaskSandboxForwardingOwnership)
}

func sandboxIOBarrier(t *testing.T) (<-chan struct{}, func(), func(context.Context) error) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	signal := sync.OnceFunc(func() { close(entered) })
	return entered, unblock, func(context.Context) error {
		signal()
		<-release // simulate an engine that can succeed even after cancellation
		return nil
	}
}

func awaitSandboxIO(t *testing.T, entered <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("operation returned before reaching engine: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not reach engine")
	}
}

func closeSandboxDuringIO(t *testing.T, m *taskSandboxManager) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- m.Close(t.Context()) }()
	require.NoError(t, awaitInteract(t, done), "Close must complete while the engine is still blocked")
}

func testTaskSandboxCloseDuringCreate(t *testing.T) {
	entered, unblock, hook := sandboxIOBarrier(t)
	engine := &sandboxEngineSpy{dindHook: hook}
	_, act, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	defer unblock()
	done := make(chan error, 1)
	var sb executor.SandboxHandle
	go func() {
		var err error
		sb, err = m.CreateSandbox(act.ctx, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
		done <- err
	}()
	awaitSandboxIO(t, entered, done)
	act.cancel()
	closeSandboxDuringIO(t, m)
	unblock()
	require.ErrorIs(t, awaitInteract(t, done), context.Canceled)
	require.Empty(t, sb.SandboxID)
	require.NoError(t, m.Close(t.Context()))
	calls := engine.snapshot()
	require.Len(t, calls, 4)
	network := calls[0].name
	require.Equal(t, []sandboxEngineCall{
		{op: "create-network", name: network}, {op: "start-dind", name: network},
		{op: "stop-dind", name: "sidecar-" + network}, {op: "remove-network", name: network},
	}, calls, "late resources need detached, exactly-once rollback")
}

func testTaskSandboxCloseDuringStart(t *testing.T) {
	entered, unblock, hook := sandboxIOBarrier(t)
	engine := &sandboxEngineSpy{startHook: hook}
	_, act, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	defer unblock()
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", Image: sandboxFixtureImage})
	done := make(chan error, 1)
	go func() { _, err := m.StartContainer(act.ctx, ctr.ContainerID); done <- err }()
	awaitSandboxIO(t, entered, done)
	duplicate := make(chan error, 1)
	go func() { _, err := m.StartContainer(t.Context(), ctr.ContainerID); duplicate <- err }()
	require.ErrorIs(t, awaitInteract(t, duplicate), executor.ErrSandboxInvalidArgument)
	act.cancel()
	closeSandboxDuringIO(t, m)
	unblock()
	require.ErrorIs(t, awaitInteract(t, done), context.Canceled)
	require.NoError(t, m.Close(t.Context()))
	calls := engine.snapshot()
	require.Len(t, calls, 2)
	require.NotEmpty(t, calls[0].name)
	require.Equal(t, sandboxEngineCall{op: "start-container", name: calls[0].name}, calls[0])
	require.Equal(t, sandboxEngineCall{op: "remove-container", name: calls[0].name}, calls[1])
	removed, err := m.RemoveContainer(t.Context(), ctr.ContainerID)
	require.NoError(t, err)
	require.False(t, removed)
}

func TestTaskSandboxManagerDestroyOrderAndIdempotence(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
	first := startedSandboxContainer(t, m, sb, sandboxFixtureImage)
	second := startedSandboxContainer(t, m, sb, sandboxFixtureImage)
	removed := startedSandboxContainer(t, m, sb, sandboxFixtureImage)
	require.Len(t, engine.started, 3)
	assertSandboxRemoval(t, m.RemoveContainer, removed.ContainerID, true, nil)
	assertSandboxRemoval(t, m.RemoveContainer, removed.ContainerID, false, nil)
	assertSandboxRemoval(t, m.RemoveContainer, "", false, executor.ErrSandboxInvalidArgument)
	assertSandboxRemoval(t, m.DestroySandbox, "", false, executor.ErrSandboxInvalidArgument)
	assertSandboxRemoval(t, m.DestroySandbox, "not-a-sandbox", false, nil)
	scratch := m.Capabilities().ScratchDir
	before := len(engine.snapshot())
	assertSandboxRemoval(t, m.DestroySandbox, sb.SandboxID, true, nil)
	assertSandboxRemoval(t, m.DestroySandbox, sb.SandboxID, false, nil)
	assertSandboxRemoval(t, m.RemoveContainer, first.ContainerID, false, nil)
	assertSandboxRemoval(t, m.RemoveContainer, second.ContainerID, false, nil)
	require.NoError(t, m.Close(t.Context()))
	calls := engine.snapshot()[before:]
	require.Len(t, calls, 4)
	require.ElementsMatch(t, []sandboxEngineCall{
		{op: "remove-container", name: engine.started[0].ContainerName},
		{op: "remove-container", name: engine.started[1].ContainerName},
	}, calls[:2])
	require.Equal(t, sandboxEngineCall{op: "stop-dind", name: "sidecar-" + sb.NetworkName}, calls[2])
	require.Equal(t, sandboxEngineCall{op: "remove-network", name: sb.NetworkName}, calls[3])
	require.NoDirExists(t, scratch)
}

func assertSandboxRemoval(t *testing.T, remove func(context.Context, string) (bool, error), id string, changed bool, want error) {
	t.Helper()
	got, err := remove(t.Context(), id)
	require.ErrorIs(t, err, want)
	require.Equal(t, changed, got)
}

func testTaskSandboxForwardingOwnership(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	other := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	ctr := startedSandboxContainer(t, m, sb, sandboxFixtureImage, 8080)
	foreign := startedSandboxContainer(t, m, other, sandboxFixtureImage, 8080)
	_, err := m.CreateContainer(t.Context(), executor.ContainerCreateRequest{SandboxID: "unknown", RoleName: "fixture", Image: sandboxFixtureImage})
	require.ErrorIs(t, err, executor.ErrSandboxNotFound)
	invalid, notFound := executor.ErrSandboxInvalidArgument, executor.ErrSandboxNotFound
	for _, tc := range []struct {
		name string
		req  executor.ForwardEndpointRequest
		want error
	}{
		{name: "neither mode", req: executor.ForwardEndpointRequest{SandboxID: sb.SandboxID}, want: invalid},
		{name: "both modes", req: executor.ForwardEndpointRequest{SandboxID: sb.SandboxID, ContainerID: ctr.ContainerID, ContainerPort: 8080, ScratchUDSSubpath: "plugin.sock"}, want: invalid},
		{name: "unknown sandbox", req: executor.ForwardEndpointRequest{SandboxID: "unknown", ScratchUDSSubpath: "plugin.sock"}, want: notFound},
		{name: "wrong sandbox", req: executor.ForwardEndpointRequest{SandboxID: sb.SandboxID, ContainerID: foreign.ContainerID, ContainerPort: 8080}, want: notFound},
		{name: "unpublished container port", req: executor.ForwardEndpointRequest{SandboxID: sb.SandboxID, ContainerID: ctr.ContainerID, ContainerPort: 8081}},
		{name: "published container port", req: executor.ForwardEndpointRequest{SandboxID: sb.SandboxID, ContainerID: ctr.ContainerID, ContainerPort: 8080}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := m.ForwardEndpoint(t.Context(), tc.req)
			if tc.req.ContainerPort == 8081 {
				require.Error(t, err) // blueprint does not prescribe a sentinel for an unpublished port
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			if err != nil {
				require.Empty(t, got)
				return
			}
			require.Equal(t, executor.ForwardEndpointResult{HostEndpoint: "127.0.0.1:18080", ContainerEndpoint: "127.0.0.1:8080"}, got)
		})
	}
}

func TestTaskSandboxManagerForwardUDS(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	for _, mode := range []string{"docker", "katacontainer"} {
		t.Run(mode, func(t *testing.T) {
			sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: mode, Network: "bridge"})
			req := executor.ForwardEndpointRequest{SandboxID: sb.SandboxID, ScratchUDSSubpath: "sockets/plugin.sock", ContainerPort: 8080}
			_, err := m.ForwardEndpoint(t.Context(), req)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
			req.ContainerPort = 0
			endpoint, err := m.ForwardEndpoint(t.Context(), req)
			if mode == "katacontainer" || runtime.GOOS != "linux" {
				require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "unix://"+filepath.Join(m.Capabilities().ScratchDir, "sockets", "plugin.sock"), endpoint.HostEndpoint)
			require.Empty(t, endpoint.ContainerEndpoint)
			req.ScratchUDSSubpath = "../plugin.sock"
			_, err = m.ForwardEndpoint(t.Context(), req)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
			link := filepath.Join(m.Capabilities().ScratchDir, "linked")
			require.NoError(t, os.Symlink(t.TempDir(), link))
			req.ScratchUDSSubpath = "linked/plugin.sock"
			_, err = m.ForwardEndpoint(t.Context(), req)
			require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
		})
	}
}

const sandboxSecretSource = "UNIT_SANDBOX_TEST_SECRET"

var sandboxSecretRef = model.SecretRef{Name: "canary", Source: sandboxSecretSource, Scope: model.SecretScopeRedactOnly}

func sandboxSecretResolver(value string) secrets.SecretResolver {
	return secrets.NewHostResolver(secrets.HostResolverOptions{LookupEnv: func(key string) (string, bool) {
		return value, key == sandboxSecretSource
	}})
}

func resolveSandboxSecret(t *testing.T, value string) *secrets.ResolvedSecrets {
	t.Helper()
	resolved, err := sandboxSecretResolver(value).Resolve(t.Context(), sandboxFixtureOwner, []model.SecretRef{sandboxSecretRef})
	require.NoError(t, err)
	require.Equal(t, redact.Placeholder, resolved.ScrubStrict(value))
	t.Cleanup(resolved.Clear)
	return resolved
}

func sandboxExecContainer(t *testing.T, m executor.SandboxManager) executor.ContainerHandle {
	t.Helper()
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	return startedSandboxContainer(t, m, sb, sandboxFixtureImage)
}

func TestTaskSandboxManagerExecIndependentStrictStreamsAndFlush(t *testing.T) {
	const outValue, errValue = "qZ7", "rY8"
	resolved := resolveSandboxSecret(t, outValue)
	resolved.AddRedactionValues([]string{errValue})
	require.Equal(t, redact.Placeholder, resolved.ScrubStrict(errValue))
	engine := &sandboxEngineSpy{execHook: func(_ context.Context, stdin io.Reader, stdout, stderr io.Writer) (sandboxruntime.ExecResult, error) {
		if stdin == nil {
			return sandboxruntime.ExecResult{}, errors.New("stdin missing")
		}
		if body, err := io.ReadAll(stdin); err != nil || string(body) != "fixture input" {
			return sandboxruntime.ExecResult{}, errors.New("stdin fixture was not delivered")
		}
		return sandboxruntime.ExecResult{ExitCode: 7}, writeSandboxStreams(stdout, stderr, outValue, errValue)
	}}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, resolved, nil)
	ctr := sandboxExecContainer(t, m)
	streams := map[string]string{} // deliberately unlocked: the manager must serialize delivery
	req := executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}, Stdin: []byte("fixture input")}
	res, err := m.ExecStream(t.Context(), req, func(chunk executor.ExecStreamChunk) error {
		streams[chunk.Stream] += string(chunk.Data)
		return nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 7, res.ExitCode)
	require.Equal(t, map[string]string{
		"stdout": "out: " + redact.Placeholder + " tail " + outValue[:2],
		"stderr": "err: " + redact.Placeholder + " tail " + errValue[:2],
	}, streams)
}

func writeSandboxStreams(stdout, stderr io.Writer, outValue, errValue string) error {
	if _, err := io.WriteString(stdout, "out: "+outValue[:2]); err != nil {
		return err
	}
	if _, err := io.WriteString(stderr, "err: "+errValue[:2]); err != nil {
		return err
	}
	errorsOut := make(chan error, 2)
	go func() { _, err := io.WriteString(stdout, outValue[2:]+" tail "+outValue[:2]); errorsOut <- err }()
	go func() { _, err := io.WriteString(stderr, errValue[2:]+" tail "+errValue[:2]); errorsOut <- err }()
	return errors.Join(<-errorsOut, <-errorsOut)
}

func TestTaskSandboxManagerExecSanitizesDiagnostic(t *testing.T) {
	const value = "unit-diagnostic-canary"
	resolved := resolveSandboxSecret(t, value)
	engine := &sandboxEngineSpy{execHook: func(context.Context, io.Reader, io.Writer, io.Writer) (sandboxruntime.ExecResult, error) {
		diagnostic := "fixture: " + value + string([]byte{0xff})
		return sandboxruntime.ExecResult{ExitCode: -1, Stderr: diagnostic}, errors.New(diagnostic)
	}}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, resolved, nil)
	ctr := sandboxExecContainer(t, m)
	res, err := m.ExecStream(t.Context(), executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}}, nil)
	require.NotContains(t, res.ErrorMessage, value)
	require.True(t, utf8.ValidString(res.ErrorMessage))
	if err != nil {
		require.NotContains(t, err.Error(), value)
	}
	require.Contains(t, res.ErrorMessage, redact.Placeholder)
}

func TestTaskSandboxManagerExecValidationAndNilCallback(t *testing.T) {
	engine := &sandboxEngineSpy{execHook: func(_ context.Context, _ io.Reader, stdout, _ io.Writer) (sandboxruntime.ExecResult, error) {
		_, err := io.WriteString(sandboxruntime.NewSafeStreamWriter(stdout), "fixture output")
		return sandboxruntime.ExecResult{}, err
	}}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", Image: sandboxFixtureImage})
	req := executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}}
	_, err := m.ExecStream(t.Context(), req, nil)
	require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
	startSandboxContainer(t, m, ctr)
	before := engine.snapshot()
	checkSandboxExecValidation(t, m, req)
	require.Equal(t, before, engine.snapshot(), "invalid requests must not reach raw exec")
	_, err = m.ExecStream(t.Context(), req, nil)
	require.NoError(t, err, "nil callback must discard output safely")
}

func TestTaskSandboxManagerExecRejectingCallbackCancelsEngine(t *testing.T) {
	const output = "fixture output"
	stop := errors.New("callback stopped")
	canceled := make(chan error, 1)
	writeSucceeded := make(chan bool, 1)
	engine := &sandboxEngineSpy{execHook: func(ctx context.Context, _ io.Reader, stdout, _ io.Writer) (sandboxruntime.ExecResult, error) {
		n, err := io.WriteString(sandboxruntime.NewSafeStreamWriter(stdout), output)
		writeSucceeded <- err == nil && n == len(output)
		select {
		case <-ctx.Done():
			canceled <- ctx.Err()
			return sandboxruntime.ExecResult{}, ctx.Err()
		case <-time.After(5 * time.Second):
			canceled <- context.DeadlineExceeded
			return sandboxruntime.ExecResult{}, errors.New("callback did not cancel the engine context")
		}
	}}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	ctr := sandboxExecContainer(t, m)
	req := executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}}
	calls := 0
	_, err := m.ExecStream(t.Context(), req, func(executor.ExecStreamChunk) error { calls++; return stop })
	require.Error(t, err)
	require.Equal(t, 1, calls)
	require.True(t, awaitInteract(t, writeSucceeded), "engine writer must acknowledge the callback write")
	require.ErrorIs(t, awaitInteract(t, canceled), context.Canceled)
}

func checkSandboxExecValidation(t *testing.T, m executor.SandboxManager, base executor.ExecStreamRequest) {
	t.Helper()
	invalid, denied := executor.ErrSandboxInvalidArgument, executor.ErrSandboxPermissionDenied
	for _, tc := range []struct {
		change func(*executor.ExecStreamRequest)
		want   error
	}{
		{func(req *executor.ExecStreamRequest) { req.Command = nil }, invalid},
		{func(req *executor.ExecStreamRequest) { req.Command[0] = "  " }, invalid},
		{func(req *executor.ExecStreamRequest) { req.TimeoutSeconds = -1 }, invalid},
		{func(req *executor.ExecStreamRequest) { req.ContainerID = "not-a-container" }, executor.ErrSandboxNotFound},
		{func(req *executor.ExecStreamRequest) { req.Env = map[string]string{"sOfA_LlM_pRoXy_TOKEN": "fixture"} }, denied},
		{func(req *executor.ExecStreamRequest) { req.Env = map[string]string{"nIb_LlM_pRoXy_SOCKET": "fixture"} }, denied},
	} {
		req := base
		req.Command = append([]string(nil), base.Command...)
		tc.change(&req)
		_, err := m.ExecStream(t.Context(), req, nil)
		require.ErrorIs(t, err, tc.want)
	}
}

func TestTaskSandboxManagerExecHostWorkingDir(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "host"})
	scratch := m.Capabilities().ScratchDir
	work := filepath.Join(scratch, "work")
	require.NoError(t, os.Mkdir(work, 0o700))
	ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", WorkingDir: "work"})
	startSandboxContainer(t, m, ctr)
	command := []string{"/bin/pwd", "-P"}
	if runtime.GOOS == "windows" {
		command = []string{"cmd.exe", "/d", "/c", "cd"}
	}
	req := executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: command}
	assertSandboxHostCWD(t, m, req, work)
	req.WorkingDir = "."
	assertSandboxHostCWD(t, m, req, scratch)
	req.WorkingDir = ".."
	_, err := m.ExecStream(t.Context(), req, nil)
	require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(scratch, "linked")))
		req.WorkingDir = "linked"
		_, err = m.ExecStream(t.Context(), req, nil)
		require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
	}
	require.Empty(t, engine.snapshot())
}

func assertSandboxHostCWD(t *testing.T, m executor.SandboxManager, req executor.ExecStreamRequest, expected string) {
	t.Helper()
	var stdout strings.Builder
	res, err := m.ExecStream(t.Context(), req, func(chunk executor.ExecStreamChunk) error {
		if chunk.Stream == "stdout" {
			_, _ = stdout.Write(chunk.Data)
		}
		return nil
	})
	require.NoError(t, err)
	require.Zero(t, res.ExitCode)
	info, err := os.Stat(strings.TrimSpace(stdout.String()))
	require.NoError(t, err)
	target, err := os.Stat(expected)
	require.NoError(t, err)
	require.True(t, os.SameFile(info, target))
}

func TestTaskSandboxManagerExecEStopRedaction(t *testing.T) {
	const value = "unit-stopped-stream-canary"
	for _, lateWrite := range []bool{false, true} {
		name := "discard pending flush and diagnostic"
		if lateWrite {
			name = "discard writes after clear"
		}
		t.Run(name, func(t *testing.T) { testSandboxExecEStop(t, value, lateWrite) })
	}
}

func testSandboxExecEStop(t *testing.T, value string, lateWrite bool) {
	entered, unblock, hook := sandboxIOBarrier(t)
	resolved := resolveSandboxSecret(t, value)
	engine := &sandboxEngineSpy{execHook: func(ctx context.Context, _ io.Reader, stdout, stderr io.Writer) (sandboxruntime.ExecResult, error) {
		_, _ = io.WriteString(stdout, "before "+value[:len(value)-1])
		_, _ = io.WriteString(stderr, "before "+value[:len(value)-1])
		_ = hook(ctx)
		if lateWrite {
			_, _ = io.WriteString(stdout, value[len(value)-1:]+" late "+value)
			_, _ = io.WriteString(stderr, value[len(value)-1:]+" late "+value)
		}
		return sandboxruntime.ExecResult{ExitCode: -1, Stderr: value}, errors.New(value)
	}}
	w, act, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, resolved, nil)
	defer unblock()
	ctr := sandboxExecContainer(t, m)
	done := make(chan error, 1)
	var terminal executor.ExecStreamResult
	var output strings.Builder
	keptSending := false
	go func() {
		var err error
		terminal, err = m.ExecStream(t.Context(), executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}}, func(chunk executor.ExecStreamChunk) error {
			if act.ctx.Err() != nil {
				keptSending = true
			}
			_, _ = output.Write(chunk.Data)
			return nil
		})
		done <- err
	}()
	awaitSandboxIO(t, entered, done)
	w.cancelStoppedWork([]handleStopSnapshot{{act: act}}, nil)
	require.ErrorIs(t, act.ctx.Err(), context.Canceled)
	act.clearSecrets()
	require.Equal(t, value, resolved.ScrubStrict(value), "prove the redactor has been cleared while the raw stream is live")
	unblock()
	err := awaitInteract(t, done)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, keptSending, "nothing may be emitted after cancellation")
	require.NotContains(t, output.String(), value[:len(value)-1])
	require.Empty(t, terminal.ErrorMessage)
	require.NotContains(t, err.Error(), value)
}

func TestTaskSandboxWorkerWiring(t *testing.T) {
	assertAllocatedDevicesWireEncoding(t)
	t.Run("nil engine preserves runtime", func(t *testing.T) {
		_, act, rt, finish := startSandboxWorkerTask(t, nil, nil)
		require.True(t, rt.Sandboxes() == nil, "nil engine must expose a nil SandboxManager interface")
		finish()
		awaitInteract(t, act.done)
	})
	t.Run("JSON allocation and LIFO cleanup", func(t *testing.T) {
		synctest.Test(t, testTaskSandboxWorkerLIFO)
	})
}

func assertAllocatedDevicesWireEncoding(t *testing.T) {
	t.Helper()
	grant := []model.AllocatedDevice{{ID: "scheduler-device-17", Type: "gpu", Vendor: "fixture"}}
	raw, err := json.Marshal(StartTaskReq{AllocatedDevices: grant})
	require.NoError(t, err)
	var populated map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &populated))
	require.Contains(t, populated, "allocated_devices")
	var got []model.AllocatedDevice
	require.NoError(t, json.Unmarshal(populated["allocated_devices"], &got))
	require.Equal(t, grant, got)
	for _, devices := range [][]model.AllocatedDevice{nil, {}} {
		raw, err := json.Marshal(StartTaskReq{AllocatedDevices: devices})
		require.NoError(t, err)
		var empty map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &empty))
		require.NotContains(t, empty, "allocated_devices")
	}
}

func sandboxTaskWireWithLiteralAllocation(t *testing.T, req StartTaskReq, devices []model.AllocatedDevice) map[string]json.RawMessage {
	t.Helper()
	req.AllocatedDevices = nil
	base, err := json.Marshal(req)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(base, &wire))
	if devices != nil {
		// Spell the public protocol key independently of StartTaskReq's struct tag.
		wire["allocated_devices"], err = json.Marshal(devices)
		require.NoError(t, err)
	}
	return wire
}

func startSandboxWorkerTask(t *testing.T, engine *sandboxEngineSpy, devices []model.AllocatedDevice) (*TaskWorker, *activeTask, executor.Runtime, func()) {
	t.Helper()
	entered := make(chan executor.Runtime, 1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	run := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		entered <- rt
		select {
		case <-release:
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	root := filepath.Join(t.TempDir(), "scratch")
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, run, func(opts *Options) {
		opts.SecretResolver = sandboxSecretResolver("unit-lifo-canary")
		if engine != nil {
			configureSandboxFixture(opts, engine, root, NamespaceSandboxPolicy{})
		}
	})
	t.Cleanup(finish)
	req := startTaskRequest("proc-1", "sandbox-worker-task", "sandbox-worker-lease")
	req.Spec.Owner = sandboxFixtureOwner
	req.Spec.SecretRefs = []model.SecretRef{sandboxSecretRef}
	res := postJSON(t, w.Mux(), "/start_task", sandboxTaskWireWithLiteralAllocation(t, req, devices))
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	rt := awaitInteract(t, entered)
	w.mu.Lock()
	act := w.findActiveTaskLocked(req.TaskID)
	w.mu.Unlock()
	require.NotNil(t, act)
	t.Cleanup(func() { finish(); awaitInteract(t, act.done) })
	return w, act, rt, finish
}

func testTaskSandboxWorkerLIFO(t *testing.T) {
	engine := &sandboxEngineSpy{}
	grant := []model.AllocatedDevice{{ID: "worker-fixture-device", Type: "gpu", Vendor: "fixture"}}
	w, act, rt, finish := startSandboxWorkerTask(t, engine, grant)
	m := rt.Sandboxes()
	require.NotNil(t, m, "real executor runtime must expose the sandbox manager")
	scratch := m.Capabilities().ScratchDir
	assertSandboxScratch(t, scratch)
	sandboxExecContainer(t, m)
	require.Len(t, engine.started, 1)
	require.Equal(t, grant, engine.started[0].AllocatedDevices, "the scheduler grant must survive JSON admission")
	assertSandboxWorkerExitOrder(t, w, act, engine, finish)
	require.NoDirExists(t, scratch)
	require.Equal(t, "unit-lifo-canary", act.secrets.ScrubStrict("unit-lifo-canary"), "done must follow secret clearing")
}

func assertSandboxWorkerExitOrder(t *testing.T, w *TaskWorker, act *activeTask, engine *sandboxEngineSpy, finish func()) {
	t.Helper()
	interactCanceled := make(chan bool, 1)
	interactDone := make(chan struct{})
	teardown := make(chan sandboxExitObservation, 1)
	act.interactMu.Lock()
	act.interactWG.Add(1)
	act.interacts = map[uint64]*interactEntry{1: {cancel: func() {
		w.mu.Lock()
		settled := w.active[act.key] == nil
		w.mu.Unlock()
		interactCanceled <- settled
	}}}
	act.interactMu.Unlock()
	completeInteraction := sync.OnceFunc(func() { close(interactDone); act.interactWG.Done() })
	defer completeInteraction()
	engine.removeHook = func(ctx context.Context) {
		_, bounded := ctx.Deadline()
		teardown <- sandboxExitObservation{ctx.Err(), bounded, interactClosed(interactDone), interactClosed(act.done), act.secrets.ScrubStrict("unit-lifo-canary")}
	}
	beforeTeardown := engine.snapshot()
	finish()
	select {
	case settled := <-interactCanceled:
		require.True(t, settled, "settleActive must run before interaction cancellation")
	case <-teardown:
		t.Fatal("sandbox teardown ran before interaction cancellation")
	case <-time.After(5 * time.Second):
		t.Fatal("task did not reach interaction cancellation")
	}
	// Give a teardown that skips the interaction wait a chance to finish while
	// the interaction is still held. A correct teardown blocks at the drain.
	synctest.Wait()
	require.Equal(t, beforeTeardown, engine.snapshot(), "engine removal must wait for interaction drain")
	require.False(t, interactClosed(act.done), "task completion must wait for interaction drain")
	completeInteraction()
	got := awaitInteract(t, teardown)
	require.Equal(t, sandboxExitObservation{bounded: true, interactDone: true, scrubbed: redact.Placeholder}, got)
	awaitInteract(t, act.done)
}

type sandboxExitObservation struct {
	ctxErr                          error
	bounded, interactDone, taskDone bool
	scrubbed                        string
}

func TestTaskSandboxWorkerEStopSnapshotsBeforeClearingActive(t *testing.T) {
	engine := &sandboxEngineSpy{}
	w, act, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
	startedSandboxContainer(t, m, sb, sandboxFixtureImage)
	scratch := m.Capabilities().ScratchDir
	before := len(engine.snapshot())
	planCalls := 0
	w.opts.EmergencyWorkloadCleanupPlan = func() func(context.Context) int {
		return func(context.Context) int { planCalls++; return 0 }
	}
	w.mu.Lock()
	act.key = "sandbox-estop-fixture"
	w.active[act.key] = act
	w.mu.Unlock()
	defer act.closeDone()
	snaps, ids, oneShots, _, stale := w.fenceActiveForEmergencyStop(1)
	require.False(t, stale)
	require.Equal(t, []string{act.assign.TaskID}, ids)
	require.Len(t, snaps, 1)
	w.mu.Lock()
	remaining := len(w.active)
	w.mu.Unlock()
	require.Zero(t, remaining)
	require.Len(t, engine.snapshot(), before, "fencing must capture handles without engine I/O")
	w.cancelStoppedWork(snaps, oneShots)
	w.runEmergencyCleanup(t.Context(), w.captureEmergencyCleanupPlan(), snaps)
	require.Equal(t, 1, planCalls)
	calls := engine.snapshot()[before:]
	require.Len(t, calls, 3, "snapshotted teardown must run even with an explicit workload plan")
	require.Equal(t, sandboxEngineCall{op: "remove-container", name: engine.started[0].ContainerName}, calls[0])
	require.Equal(t, sandboxEngineCall{op: "stop-dind", name: "sidecar-" + sb.NetworkName}, calls[1])
	require.Equal(t, sandboxEngineCall{op: "remove-network", name: sb.NetworkName}, calls[2])
	require.NoDirExists(t, scratch)
	require.NoError(t, m.Close(t.Context()))
	require.Len(t, engine.snapshot(), before+3, "normal close must not repeat E-Stop cleanup")
}

func TestTaskSandboxManagerProxyMountAndRevokedToken(t *testing.T) {
	const syntheticValue = "unit-proxy-canary"
	engine := &sandboxEngineSpy{}
	proxy := newSandboxProxyAttempt(t, syntheticValue)
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, proxy)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	req := executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", Image: sandboxFixtureImage, UseLLMProxy: true, Env: map[string]string{"FIXTURE": "keep"}}
	ctr := createSandboxContainer(t, m, req)
	startSandboxContainer(t, m, ctr)
	require.Len(t, engine.started, 1)
	got := engine.started[0]
	require.Contains(t, got.Mounts, sandboxruntime.BindMount{Source: proxy.SocketPath(), Target: proxy.ContainerSocketPath(), ReadOnly: true})
	require.Equal(t, "keep", got.Env["FIXTURE"])
	for _, entry := range proxy.ContainerEnv() {
		key, expected, ok := strings.Cut(entry, "=")
		require.True(t, ok)
		require.True(t, expected != "" && got.Env[key] == expected, "missing or incorrect proxy environment key %s", key)
	}
	for key, value := range got.Env {
		require.False(t, strings.Contains(value, syntheticValue), "resolver fixture must not reach container key %s", key)
	}
	require.NoError(t, proxy.Revoke())
	require.NotEmpty(t, proxy.SocketPath(), "socket still exists after token revocation")
	req.RoleName = "second"
	denied, err := m.CreateContainer(t.Context(), req)
	require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
	require.Empty(t, denied.ContainerID)
}

func newSandboxProxyAttempt(t *testing.T, syntheticValue string) *llmproxy.Attempt {
	t.Helper()
	gateway, err := llmproxy.NewManager(llmproxy.Config{
		Resolver: sandboxSecretResolver(syntheticValue), SocketRoot: shortWorkerLLMProxySocketRoot(t),
		Upstreams: []llmproxy.Upstream{{Host: "sandbox-fixture.test", BaseURL: "https://sandbox-fixture.test", SecretName: sandboxSecretRef.Name}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gateway.Close()) })
	ref := sandboxSecretRef
	ref.Scope = model.SecretScopeLLMProxy
	attempt, err := gateway.StartAttempt(t.Context(), llmproxy.AttemptRequest{
		AttemptID: "sandbox-proxy-attempt", TaskKey: "sandbox-proxy-task", Owner: sandboxFixtureOwner, SecretRefs: []model.SecretRef{ref},
	})
	require.NoError(t, err)
	require.NotEmpty(t, attempt.SocketPath())
	return attempt
}

type s286dTeardownEngine struct {
	*sandboxEngineSpy
	mu                sync.Mutex
	failSidecar       int
	failNetwork       int
	removedContainers int
}

func (e *s286dTeardownEngine) RemoveContainer(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	e.removedContainers++
	e.mu.Unlock()
	return e.sandboxEngineSpy.RemoveContainer(ctx, name)
}

func (e *s286dTeardownEngine) StopSandboxDinDSidecar(ctx context.Context, handle sandboxruntime.GenericDinDHandle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := e.sandboxEngineSpy.StopSandboxDinDSidecar(ctx, handle)
	e.mu.Lock()
	fail := e.failSidecar > 0
	if fail {
		e.failSidecar--
	}
	e.mu.Unlock()
	if fail {
		return errors.New("one-shot sidecar removal failure")
	}
	return err
}

func (e *s286dTeardownEngine) RemoveSandboxNetwork(ctx context.Context, backend sandboxruntime.ContainerBackend, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := e.sandboxEngineSpy.RemoveSandboxNetwork(ctx, backend, name)
	e.mu.Lock()
	fail := e.failNetwork > 0
	if fail {
		e.failNetwork--
	}
	e.mu.Unlock()
	if fail {
		return errors.New("one-shot network removal failure")
	}
	return err
}

func (e *s286dTeardownEngine) removedCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.removedContainers
}

func TestS286dRemoveContainerRetriesAfterCanceledContext(t *testing.T) {
	engine := &s286dTeardownEngine{sandboxEngineSpy: &sandboxEngineSpy{}}
	_, _, m := prepareSandboxFixture(t, engine.sandboxEngineSpy, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	m.engine = engine
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	ctr := startedSandboxContainer(t, m, sb, sandboxFixtureImage)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	removed, err := m.RemoveContainer(ctx, ctr.ContainerID)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, removed)
	require.Zero(t, engine.removedCount())
	removed, err = m.RemoveContainer(t.Context(), ctr.ContainerID)
	require.NoError(t, err)
	require.True(t, removed)
	require.Equal(t, 1, engine.removedCount())
}

func TestS286dTeardownRetriesOnlyUnfinishedResources(t *testing.T) {
	t.Run("sidecar", func(t *testing.T) { testS286dPartialTeardown(t, true) })
	t.Run("network", func(t *testing.T) { testS286dPartialTeardown(t, false) })
}

func testS286dPartialTeardown(t *testing.T, failSidecar bool) {
	engine := &s286dTeardownEngine{sandboxEngineSpy: &sandboxEngineSpy{}}
	if failSidecar {
		engine.failSidecar = 1
	} else {
		engine.failNetwork = 1
	}
	_, _, m := prepareSandboxFixture(t, engine.sandboxEngineSpy, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	m.engine = engine
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
	startedSandboxContainer(t, m, sb, sandboxFixtureImage)
	before := len(engine.snapshot())
	_, err := m.DestroySandbox(t.Context(), sb.SandboxID)
	require.Error(t, err)
	first := engine.snapshot()[before:]
	require.Equal(t, 1, s286dCountCalls(first, "remove-container"))
	require.Equal(t, 1, s286dCountCalls(first, "stop-dind"))
	if failSidecar {
		require.Zero(t, s286dCountCalls(first, "remove-network"))
	} else {
		require.Equal(t, 1, s286dCountCalls(first, "remove-network"))
	}
	require.NoError(t, m.Close(t.Context()))
	all := engine.snapshot()[before:]
	require.Equal(t, 1, s286dCountCalls(all, "remove-container"))
	require.Equal(t, 1, engine.removedCount())
	if failSidecar {
		require.Equal(t, 2, s286dCountCalls(all, "stop-dind"))
		require.Equal(t, 1, s286dCountCalls(all, "remove-network"))
	} else {
		require.Equal(t, 1, s286dCountCalls(all, "stop-dind"))
		require.Equal(t, 2, s286dCountCalls(all, "remove-network"))
	}
}

func s286dCountCalls(calls []sandboxEngineCall, op string) int {
	count := 0
	for _, call := range calls {
		if call.op == op {
			count++
		}
	}
	return count
}

type s286dOrderedStartEngine struct {
	*sandboxEngineSpy
	mu          sync.Mutex
	attached    bool
	liveNetwork bool
	order       []string
	attachedCh  chan struct{}
	releaseCh   chan struct{}
}

func (e *s286dOrderedStartEngine) CreateSandboxNetwork(ctx context.Context, backend sandboxruntime.ContainerBackend, name string) error {
	if err := e.sandboxEngineSpy.CreateSandboxNetwork(ctx, backend, name); err != nil {
		return err
	}
	e.mu.Lock()
	e.liveNetwork = true
	e.mu.Unlock()
	return nil
}

func (e *s286dOrderedStartEngine) StartGenericContainer(ctx context.Context, spec sandboxruntime.GenericContainerSpec) (sandboxruntime.GenericContainerResult, error) {
	e.mu.Lock()
	e.attached = true
	e.order = append(e.order, "attach")
	e.mu.Unlock()
	close(e.attachedCh)
	<-e.releaseCh
	return e.sandboxEngineSpy.StartGenericContainer(ctx, spec)
}

func (e *s286dOrderedStartEngine) RemoveContainer(context.Context, string) error {
	e.mu.Lock()
	e.attached = false
	e.order = append(e.order, "remove-container")
	e.mu.Unlock()
	return nil
}

func (e *s286dOrderedStartEngine) StopSandboxDinDSidecar(context.Context, sandboxruntime.GenericDinDHandle) error {
	e.mu.Lock()
	e.order = append(e.order, "stop-dind")
	e.mu.Unlock()
	return nil
}

func (e *s286dOrderedStartEngine) RemoveSandboxNetwork(context.Context, sandboxruntime.ContainerBackend, string) error {
	e.mu.Lock()
	e.order = append(e.order, "remove-network")
	attached := e.attached
	if !attached {
		e.liveNetwork = false
	}
	e.mu.Unlock()
	if attached {
		return errors.New("network has an active endpoint")
	}
	return nil
}

func (e *s286dOrderedStartEngine) snapshotOrder() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.order...)
}

func (e *s286dOrderedStartEngine) networkLive() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.liveNetwork
}

func TestS286dDestroyWaitsForAttachedStartingContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spy := &sandboxEngineSpy{}
		_, _, m := prepareSandboxFixture(t, spy, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
		engine := &s286dOrderedStartEngine{
			sandboxEngineSpy: spy, attachedCh: make(chan struct{}), releaseCh: make(chan struct{}),
		}
		m.engine = engine
		sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
		ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID, Image: sandboxFixtureImage})
		startErr := make(chan error, 1)
		go func() {
			_, err := m.StartContainer(t.Context(), ctr.ContainerID)
			startErr <- err
		}()
		<-engine.attachedCh
		destroyErr := make(chan error, 1)
		go func() {
			_, err := m.DestroySandbox(t.Context(), sb.SandboxID)
			destroyErr <- err
		}()
		synctest.Wait()
		close(engine.releaseCh)
		require.ErrorIs(t, <-startErr, context.Canceled)
		require.NoError(t, <-destroyErr)
		require.NoError(t, m.Close(t.Context()))
		require.False(t, engine.networkLive())
		require.Equal(t, []string{"attach", "remove-container", "stop-dind", "remove-network"}, engine.snapshotOrder())
	})
}

type s286dLiveCtxEngine struct {
	*sandboxEngineSpy
	mu         sync.Mutex
	removed    int
	lastCtxErr error
	removedCh  chan struct{}
}

func (e *s286dLiveCtxEngine) RemoveContainer(ctx context.Context, name string) error {
	e.mu.Lock()
	e.lastCtxErr = ctx.Err()
	e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.sandboxEngineSpy.RemoveContainer(ctx, name); err != nil {
		return err
	}
	e.mu.Lock()
	e.removed++
	e.mu.Unlock()
	select {
	case e.removedCh <- struct{}{}:
	default:
	}
	return nil
}

func (e *s286dLiveCtxEngine) counts() (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.removed, e.lastCtxErr
}

func TestS286dEStopSandboxCleanupGetsIndependentBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spy := &sandboxEngineSpy{}
		w, act, m := prepareSandboxFixture(t, spy, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
		engine := &s286dLiveCtxEngine{sandboxEngineSpy: spy, removedCh: make(chan struct{}, 1)}
		m.engine = engine
		sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "bridge", DockerNesting: true})
		startedSandboxContainer(t, m, sb, sandboxFixtureImage)
		scratch := m.Capabilities().ScratchDir
		before := len(engine.snapshot())
		w.opts.EmergencyHarnessKiller = func(context.Context) int { return 0 }
		cleanupStarted := make(chan struct{})
		workloadDeadlineReached := make(chan struct{})
		w.opts.EmergencyWorkloadCleanupPlan = func() func(context.Context) int {
			return func(ctx context.Context) int {
				close(cleanupStarted)
				<-ctx.Done()
				close(workloadDeadlineReached)
				return 0
			}
		}
		w.mu.Lock()
		act.key = "s286d-estop-budget"
		w.active[act.key] = act
		w.mu.Unlock()
		defer act.closeDone()
		ack := make(chan EmergencyStopResp, 1)
		go func() { ack <- w.EmergencyStop(t.Context(), EmergencyStopReq{Generation: 1}) }()
		select {
		case resp := <-ack:
			require.True(t, resp.Accepted)
		case <-time.After(time.Second):
			t.Fatal("E-Stop acknowledgment waited for workload cleanup")
		}
		<-cleanupStarted
		<-workloadDeadlineReached
		select {
		case <-engine.removedCh:
		case <-time.After(2 * emergencyCleanupTimeout):
			t.Fatal("sandbox cleanup did not remove container after shared budget expired")
		}
		removed, ctxErr := engine.counts()
		require.Equal(t, 1, removed)
		require.NoError(t, ctxErr)
		calls := engine.snapshot()[before:]
		require.Equal(t, 1, s286dCountCalls(calls, "remove-container"))
		require.Equal(t, 1, s286dCountCalls(calls, "stop-dind"))
		require.Equal(t, 1, s286dCountCalls(calls, "remove-network"))
		require.NoError(t, m.Close(t.Context()))
		require.NoDirExists(t, scratch)
		require.Len(t, engine.snapshot(), before+3, "ordinary Close must not duplicate successful E-Stop cleanup")
	})
}

func TestS286dSnapshotCleanupOrdersScratchAfterExecDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := &sandboxEngineSpy{}
		_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
		sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
		ctr := startedSandboxContainer(t, m, sb, sandboxFixtureImage)
		scratch := m.Capabilities().ScratchDir
		execStarted := make(chan struct{})
		execRelease := make(chan struct{})
		engine.execHook = func(context.Context, io.Reader, io.Writer, io.Writer) (sandboxruntime.ExecResult, error) {
			close(execStarted)
			<-execRelease
			return sandboxruntime.ExecResult{}, nil
		}
		observed := make(chan error, 1)
		removals := 0
		engine.removeHook = func(context.Context) {
			removals++
			_, err := os.Stat(scratch)
			observed <- err
		}
		execDone := make(chan error, 1)
		go func() {
			_, err := m.ExecStream(t.Context(), executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}}, nil)
			execDone <- err
		}()
		<-execStarted
		cleanup := m.SnapshotCleanup()
		closeDone := make(chan error, 1)
		go func() { closeDone <- m.Close(t.Context()) }()
		synctest.Wait()
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			cleanup(t.Context())
		}()
		synctest.Wait()
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned before snapshot cleanup and exec drain: %v", err)
		default:
		}
		select {
		case <-cleanupDone:
			t.Fatal("snapshot cleanup returned while exec was still active")
		default:
		}
		close(execRelease)
		require.ErrorIs(t, <-execDone, context.Canceled)
		require.NoError(t, <-closeDone)
		<-cleanupDone
		require.Equal(t, 1, removals)
		require.NoError(t, <-observed, "scratch must exist at container removal")
		require.NoDirExists(t, scratch)
		require.NoError(t, m.Close(t.Context()))
		require.Equal(t, 1, removals, "second Close must not duplicate removal")
	})
}

type s286dNetworkAckEngine struct {
	*sandboxEngineSpy
	mu            sync.Mutex
	cancel        context.CancelFunc
	live          string
	createdName   string
	removals      []string
	removeCtxErrs []error
	failRemovals  int
	dindStarts    int
}

func (e *s286dNetworkAckEngine) CreateSandboxNetwork(_ context.Context, _ sandboxruntime.ContainerBackend, name string) error {
	e.mu.Lock()
	e.createdName = name
	e.live = name
	cancel := e.cancel
	e.mu.Unlock()
	cancel()
	return context.Canceled
}

func (e *s286dNetworkAckEngine) StartSandboxDinDSidecar(ctx context.Context, spec sandboxruntime.GenericDinDSpec) (sandboxruntime.GenericDinDHandle, error) {
	e.mu.Lock()
	e.dindStarts++
	e.mu.Unlock()
	return e.sandboxEngineSpy.StartSandboxDinDSidecar(ctx, spec)
}

func (e *s286dNetworkAckEngine) RemoveSandboxNetwork(ctx context.Context, _ sandboxruntime.ContainerBackend, name string) error {
	e.mu.Lock()
	e.removals = append(e.removals, name)
	e.removeCtxErrs = append(e.removeCtxErrs, ctx.Err())
	fail := e.failRemovals > 0
	if fail {
		e.failRemovals--
	}
	e.mu.Unlock()
	if fail {
		return errors.New("network removal failed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.live == name {
		e.live = ""
	}
	e.mu.Unlock()
	return nil
}

func (e *s286dNetworkAckEngine) snapshotNetwork() (string, string, []string, []error, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.live, e.createdName, append([]string(nil), e.removals...), append([]error(nil), e.removeCtxErrs...), e.dindStarts
}

func TestS286dNetworkCreateAmbiguousAckReconcilesExactBridge(t *testing.T) {
	spy := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, spy, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := &s286dNetworkAckEngine{sandboxEngineSpy: spy, cancel: cancel}
	m.engine = engine
	_, err := m.CreateSandbox(ctx, executor.SandboxCreateRequest{Runtime: "docker", DockerNesting: true})
	require.ErrorIs(t, err, context.Canceled)
	live, created, removals, ctxErrs, dindStarts := engine.snapshotNetwork()
	require.Empty(t, live)
	require.Equal(t, []string{created}, removals)
	require.Len(t, ctxErrs, 1)
	require.NoError(t, ctxErrs[0])
	require.Zero(t, dindStarts, "sidecar must not launch after network creation failure")
	require.NoError(t, m.Close(t.Context()))
	_, _, removals, _, _ = engine.snapshotNetwork()
	require.Equal(t, []string{created}, removals)
}

func TestS286dNetworkCreateAmbiguousAckRetainsFailedCleanup(t *testing.T) {
	spy := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, spy, NamespaceSandboxPolicy{AllowDockerNesting: true}, model.ResourceRequest{}, nil, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := &s286dNetworkAckEngine{sandboxEngineSpy: spy, cancel: cancel, failRemovals: 1}
	m.engine = engine
	_, err := m.CreateSandbox(ctx, executor.SandboxCreateRequest{Runtime: "docker", DockerNesting: true})
	require.ErrorIs(t, err, context.Canceled)
	live, created, removals, _, dindStarts := engine.snapshotNetwork()
	require.Equal(t, created, live)
	require.Equal(t, []string{created}, removals)
	require.Zero(t, dindStarts)
	require.NoError(t, m.Close(t.Context()))
	live, _, removals, ctxErrs, dindStarts := engine.snapshotNetwork()
	require.Empty(t, live)
	require.Equal(t, []string{created, created}, removals)
	require.Len(t, ctxErrs, 2)
	require.NoError(t, ctxErrs[0])
	require.NoError(t, ctxErrs[1])
	require.Zero(t, dindStarts)
}

func TestS286dHostHandleCleanupNeverCallsContainerEngine(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	createStartedHost := func() (executor.SandboxHandle, executor.ContainerHandle) {
		sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "host"})
		ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID})
		startSandboxContainer(t, m, ctr)
		return sb, ctr
	}
	_, ctrRemoved := createStartedHost()
	sbDestroyed, _ := createStartedHost()
	_, ctrClosed := createStartedHost()
	removed, err := m.RemoveContainer(t.Context(), ctrRemoved.ContainerID)
	require.NoError(t, err)
	require.True(t, removed)
	removed, err = m.RemoveContainer(t.Context(), ctrRemoved.ContainerID)
	require.NoError(t, err)
	require.False(t, removed)
	destroyed, err := m.DestroySandbox(t.Context(), sbDestroyed.SandboxID)
	require.NoError(t, err)
	require.True(t, destroyed)
	destroyed, err = m.DestroySandbox(t.Context(), sbDestroyed.SandboxID)
	require.NoError(t, err)
	require.False(t, destroyed)
	require.NoError(t, m.Close(t.Context()))
	removed, err = m.RemoveContainer(t.Context(), ctrClosed.ContainerID)
	require.NoError(t, err)
	require.False(t, removed)
	require.Empty(t, engine.snapshot())
}

func TestS286dHostExecCleanupCancelsOnlyRemovedHandle(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "host"})
	ctrA := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID})
	ctrB := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: sb.SandboxID})
	startSandboxContainer(t, m, ctrA)
	startSandboxContainer(t, m, ctrB)
	scratch := m.Capabilities().ScratchDir
	readyA, readyB := filepath.Join(scratch, "host-a.ready"), filepath.Join(scratch, "host-b.ready")
	startExec := func(ctr executor.ContainerHandle, ready string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := m.ExecStream(t.Context(), executor.ExecStreamRequest{
				ContainerID: ctr.ContainerID,
				Command:     []string{os.Args[0], "-test.run=^TestS286dSandboxHostExecHelper$"},
				Env: map[string]string{
					"S286D_HOST_EXEC_HELPER": "1", "S286D_HOST_EXEC_READY": ready,
				},
			}, nil)
			done <- err
		}()
		return done
	}
	doneA := startExec(ctrA, readyA)
	doneB := startExec(ctrB, readyB)
	require.Eventually(t, func() bool {
		_, errA := os.Stat(readyA)
		_, errB := os.Stat(readyB)
		return errA == nil && errB == nil
	}, 10*time.Second, 10*time.Millisecond)
	removed, err := m.RemoveContainer(t.Context(), ctrA.ContainerID)
	require.NoError(t, err)
	require.True(t, removed)
	require.ErrorIs(t, awaitInteract(t, doneA), context.Canceled)
	select {
	case err := <-doneB:
		t.Fatalf("removing one host handle canceled its sibling exec: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	removed, err = m.RemoveContainer(t.Context(), ctrB.ContainerID)
	require.NoError(t, err)
	require.True(t, removed)
	require.ErrorIs(t, awaitInteract(t, doneB), context.Canceled)
	require.NoError(t, m.Close(t.Context()))
	require.Empty(t, engine.snapshot())
}

func TestS286dSandboxEnvValidationAtBothEntryPoints(t *testing.T) {
	for _, tc := range []struct{ name, key string }{
		{name: "empty", key: ""},
		{name: "equals", key: "A=B"},
		{name: "nul", key: "A\x00B"},
		{name: "newline", key: "A\nB"},
		{name: "malformed reserved", key: "sOfA_lLm_pRoXy_bad=key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sandboxEngineSpy{}
			_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
			sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
			_, err := m.CreateContainer(t.Context(), executor.ContainerCreateRequest{
				SandboxID: sb.SandboxID, RoleName: "fixture", Image: sandboxFixtureImage,
				Env: map[string]string{tc.key: "fixture"},
			})
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
			require.Empty(t, engine.snapshot())
		})
	}
	for _, runtimeName := range []string{"docker", "host"} {
		t.Run("exec "+runtimeName, func(t *testing.T) {
			engine := &sandboxEngineSpy{}
			_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
			network := "none"
			if runtimeName == "host" {
				network = "host"
			}
			sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: runtimeName, Network: network})
			req := executor.ContainerCreateRequest{SandboxID: sb.SandboxID, RoleName: "fixture", Image: sandboxFixtureImage}
			if runtimeName == "host" {
				req.Image = ""
			}
			ctr := createSandboxContainer(t, m, req)
			startSandboxContainer(t, m, ctr)
			before := len(engine.snapshot())
			_, err := m.ExecStream(t.Context(), executor.ExecStreamRequest{
				ContainerID: ctr.ContainerID, Command: []string{"fixture"},
				Env: map[string]string{"A=B": "fixture"},
			}, nil)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
			_, err = m.ExecStream(t.Context(), executor.ExecStreamRequest{
				ContainerID: ctr.ContainerID, Command: []string{"fixture"},
				Env: map[string]string{"nIb_LlM_pRoXy_token": "fixture"},
			}, nil)
			require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
			require.Len(t, engine.snapshot(), before)
		})
	}
}

func TestS286dHostExecEnvOverrideIsCaseInsensitive(t *testing.T) {
	got := mergeHostEnvMap(map[string]string{"Path": "default"}, map[string]string{"PATH": "override"})
	require.Equal(t, map[string]string{"PATH": "override"}, got)
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "host"})
	ctr := createSandboxContainer(t, m, executor.ContainerCreateRequest{
		SandboxID: sb.SandboxID,
		Env:       map[string]string{"Host_Case_Precedence_Fixture": "default"},
	})
	startSandboxContainer(t, m, ctr)
	var stdout strings.Builder
	res, err := m.ExecStream(t.Context(), executor.ExecStreamRequest{
		ContainerID: ctr.ContainerID,
		Command:     []string{os.Args[0], "-test.run=^TestS286dSandboxHostExecHelper$"},
		Env: map[string]string{
			"S286D_HOST_EXEC_HELPER":       "1",
			"S286D_HOST_EXEC_ENV_KEY":      "HOST_CASE_PRECEDENCE_FIXTURE",
			"HOST_CASE_PRECEDENCE_FIXTURE": "override",
		},
	}, func(chunk executor.ExecStreamChunk) error {
		if chunk.Stream == "stdout" {
			_, _ = stdout.Write(chunk.Data)
		}
		return nil
	})
	require.NoError(t, err)
	require.Zero(t, res.ExitCode)
	require.Contains(t, stdout.String(), "HOST_ENV_COUNT=1 VALUE=override")
}

func TestS286dSandboxHostExecHelper(t *testing.T) {
	if os.Getenv("S286D_HOST_EXEC_HELPER") != "1" {
		return
	}
	if ready := os.Getenv("S286D_HOST_EXEC_READY"); ready != "" {
		if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if key := os.Getenv("S286D_HOST_EXEC_ENV_KEY"); key != "" {
		var values []string
		for _, entry := range os.Environ() {
			name, value, ok := strings.Cut(entry, "=")
			if ok && strings.EqualFold(name, key) {
				values = append(values, value)
			}
		}
		if _, err := fmt.Fprintf(os.Stdout, "HOST_ENV_COUNT=%d VALUE=%s\n", len(values), strings.Join(values, ",")); err != nil {
			t.Fatal(err)
		}
		return
	}
	<-time.After(time.Hour)
}

var errS286dRemoveFailure = errors.New("transient backend remove failure")

type s286dOneShotRemoveFailEngine struct {
	*sandboxEngineSpy
	mu     sync.Mutex
	failed bool
}

func (e *s286dOneShotRemoveFailEngine) RemoveContainer(ctx context.Context, name string) error {
	e.mu.Lock()
	fail := !e.failed
	e.failed = true
	e.mu.Unlock()
	if fail {
		return errS286dRemoveFailure
	}
	return e.sandboxEngineSpy.RemoveContainer(ctx, name)
}

func s286dRemovedNames(calls []sandboxEngineCall) []string {
	var names []string
	for _, call := range calls {
		if call.op == "remove-container" {
			names = append(names, call.name)
		}
	}
	return names
}

func TestS286dLateStartDoesNotPreemptPendingSnapshot(t *testing.T) {
	engine := &sandboxEngineSpy{}
	_, _, m := prepareSandboxFixture(t, engine, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
	readySB := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	ready := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: readySB.SandboxID, Image: sandboxFixtureImage})
	startSandboxContainer(t, m, ready)
	lateSB := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
	late := createSandboxContainer(t, m, executor.ContainerCreateRequest{SandboxID: lateSB.SandboxID, Image: sandboxFixtureImage})
	entered, complete := make(chan struct{}), make(chan struct{})
	startFailed := errors.New("runtime could not pull image")
	engine.startHook = func(ctx context.Context) error {
		close(entered)
		select {
		case <-complete:
			return startFailed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	startDone := make(chan error, 1)
	go func() {
		_, err := m.StartContainer(t.Context(), late.ContainerID)
		startDone <- err
	}()
	<-entered
	cleanup := m.SnapshotCleanup()
	require.NotNil(t, cleanup)
	close(complete)
	require.ErrorIs(t, <-startDone, startFailed)
	require.Empty(t, s286dRemovedNames(engine.snapshot()), "late start must not tear down sibling before Priority #2")
	count := cleanup(t.Context())
	require.GreaterOrEqual(t, count, 1)
	require.Equal(t, []string{ready.ContainerName}, s286dRemovedNames(engine.snapshot()))
	require.NoError(t, m.Close(t.Context()))
	require.Equal(t, []string{ready.ContainerName}, s286dRemovedNames(engine.snapshot()))
}

func TestS286dCloseDrainsExecOnTeardownError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, canceled, reap := make(chan struct{}), make(chan struct{}), make(chan struct{})
		spy := &sandboxEngineSpy{execHook: func(ctx context.Context, _ io.Reader, _ io.Writer, _ io.Writer) (sandboxruntime.ExecResult, error) {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-reap
			return sandboxruntime.ExecResult{}, ctx.Err()
		}}
		_, _, m := prepareSandboxFixture(t, spy, NamespaceSandboxPolicy{}, model.ResourceRequest{}, nil, nil, nil)
		engine := &s286dOneShotRemoveFailEngine{sandboxEngineSpy: spy}
		m.engine = engine
		sb := createSandboxFixture(t, m, executor.SandboxCreateRequest{Runtime: "docker", Network: "none"})
		ctr := startedSandboxContainer(t, m, sb, sandboxFixtureImage)
		scratch := m.Capabilities().ScratchDir
		execDone, closeDone := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := m.ExecStream(t.Context(), executor.ExecStreamRequest{ContainerID: ctr.ContainerID, Command: []string{"fixture"}}, nil)
			execDone <- err
		}()
		<-entered
		go func() { closeDone <- m.Close(t.Context()) }()
		<-canceled
		synctest.Wait()
		select {
		case err := <-closeDone:
			close(reap)
			require.ErrorIs(t, <-execDone, context.Canceled)
			t.Fatalf("Close returned before exec reaped: %v", err)
		default:
		}
		close(reap)
		require.ErrorIs(t, <-execDone, context.Canceled)
		require.ErrorIs(t, <-closeDone, errS286dRemoveFailure)
		require.DirExists(t, scratch)
		removed, err := m.RemoveContainer(t.Context(), ctr.ContainerID)
		require.NoError(t, err)
		require.True(t, removed)
		require.Equal(t, []string{ctr.ContainerName}, s286dRemovedNames(engine.snapshot()))
		require.NoError(t, m.Close(t.Context()))
		require.NoDirExists(t, scratch)
	})
}
