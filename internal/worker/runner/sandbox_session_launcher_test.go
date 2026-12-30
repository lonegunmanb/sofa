package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	sdk "github.com/lonegunmanb/nib/sdk/go"
	v2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// Probe 1: cancel Start and Wait independently, and stop while live pipe writes are blocked.
// Probe 2: four role sessions share one container but use the correct role ports.
// Probe 3: assert host RPC payloads, real pipe reads, plugin config, and harness wire requests.
// Probe 4: fail each allocation boundary and check exact cleanup and filesystem state.
// Probe 5: exercise actual Launch, Execute, and Interact, with container CLI canaries.
func TestSandboxSessionLauncherAdversarial(t *testing.T) {
	t.Run("environment", test288cEnvironment)
	t.Run("start_wait", test288cStartWait)
	t.Run("stop", test288cStop)
	t.Run("tcp_translation", test288cTCP)
	t.Run("uds_translation", test288cUDS)
	t.Run("shared_launch", test288cShared)
	t.Run("sidecar_create_and_close", test288cOwned)
	t.Run("sidecar_rollback", test288cRollback)
	t.Run("graceful_relaunch_reclaims", test288cRelaunchReclaims)
	t.Run("provision_cancellation", test288cProvisionCancellation)
	t.Run("sidecar_staged_harness", test288cStagedHarness)
	t.Run("plugin_config_and_relaunch", test288cOpener)
	t.Run("external_execute_and_ask", test288cExternal)
	t.Run("override_parity", test288cOverrides)
}

func context288c(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func runner288c(host sb.SandboxManager) *sandboxPluginRunner {
	return &sandboxPluginRunner{manager: host, id: "node-logical", containerID: "container-opaque",
		pidFile: "/tmp/work-fixture.pid", cmd: exec.Command("/fixture/harness", "fixture argument"),
		useTCP: true, containerPort: 19501, hostPort: 42001, containerPluginDir: "/.sofa/plugin"}
}

func lastExec288c(t *testing.T, host *recordingSandboxRPC) sb.ExecStreamRequest {
	t.Helper()
	host.mu.Lock()
	defer host.mu.Unlock()
	require.NotEmpty(t, host.execs)
	return host.execs[len(host.execs)-1]
}

func hostCounts288c(host *recordingSandboxRPC) (int, int) {
	host.mu.Lock()
	defer host.mu.Unlock()
	return len(host.sandboxes), len(host.containers)
}

func test288cEnvironment(t *testing.T) {
	for _, tcp := range []bool{true, false} {
		t.Run(fmt.Sprintf("tcp=%t", tcp), func(t *testing.T) {
			t.Parallel()
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			r := runner288c(host)
			r.useTCP = tcp
			r.cmd.Env = []string{"NIB_HARNESS_PLUGIN=1", "SOFA_HARNESS_PLUGIN=1", "PLUGIN_CLIENT_CERT=fixture-certificate", //nolint:tmgocheck // stubbed RPC records scrubbed child env; no Windows process is launched
				"PLUGIN_OTHER=kept", "PLUGIN_UNIX_SOCKET_DIR=/old-dir", "PLUGIN_MIN_PORT=1", "PLUGIN_MAX_PORT=2",
				"HOME=/home/inherited", "SOFA_LLM_PROXY_TOKEN=fixture", "NIB_LLM_PROXY_SOCKET=/old-proxy"}
			err := r.Start(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.ForceStop(ctx) })
			require.NoError(t, r.Wait(ctx))
			host.mu.Lock()
			defer host.mu.Unlock()
			require.Len(t, host.execs, 1)
			want := map[string]string{"NIB_HARNESS_PLUGIN": "1", "SOFA_HARNESS_PLUGIN": "1", "PLUGIN_CLIENT_CERT": "fixture-certificate", "PLUGIN_OTHER": "kept"}
			if tcp {
				want["PLUGIN_MIN_PORT"], want["PLUGIN_MAX_PORT"] = "19501", "19501"
			} else {
				want["PLUGIN_UNIX_SOCKET_DIR"] = "/.sofa/plugin"
			}
			require.Equal(t, want, host.execs[0].Env)
		})
	}
}

func test288cStartWait(t *testing.T) {
	t.Parallel()
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	entered := make(chan context.Context, 2)
	emit, exit := make(chan struct{}), make(chan struct{})
	host.onExec = func(streamCtx context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		if req.Env["PLUGIN_MIN_PORT"] == "" {
			return sb.ExecStreamResult{}, nil
		} // cleanup
		entered <- streamCtx
		select {
		case <-emit:
		case <-ctx.Done():
			return sb.ExecStreamResult{}, ctx.Err()
		}
		for _, c := range []sb.ExecStreamChunk{{Stream: "stdout", Data: []byte("1|2|tcp|0.0.0.0:19501|grpc\n")}, {Stream: "stderr", Data: []byte("fixture diagnostic\n")}} {
			if err := send(c); err != nil {
				return sb.ExecStreamResult{}, err
			}
		}
		select {
		case <-exit:
			return sb.ExecStreamResult{ExitCode: 7}, nil
		case <-ctx.Done():
			return sb.ExecStreamResult{}, ctx.Err()
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err := runner288c(host).Start(canceled)
	require.ErrorIs(t, err, context.Canceled)
	host.mu.Lock()
	before := len(host.execs)
	host.mu.Unlock()
	require.Zero(t, before)
	r := runner288c(host)
	starting, cancelStart := context.WithCancel(ctx)
	defer cancelStart()
	require.NoError(t, r.Start(starting))
	t.Cleanup(func() { _ = r.ForceStop(ctx) })
	streamCtx := sidecar285dReceive(t, ctx, entered)
	cancelStart()
	require.NoError(t, streamCtx.Err())
	out, diag := bufio.NewReader(r.Stdout()), bufio.NewReader(r.Stderr())
	close(emit)
	require288cRead(t, ctx, func() (string, error) { return out.ReadString('\n') }, "1|2|tcp|0.0.0.0:19501|grpc\n", nil)
	require288cRead(t, ctx, func() (string, error) { return diag.ReadString('\n') }, "fixture diagnostic\n", nil)
	require.Contains(t, r.Diagnose(ctx), "fixture diagnostic")
	waiting := make(chan error, 1)
	go func() { waiting <- r.Wait(canceled) }()
	require.ErrorIs(t, sidecar285dReceive(t, ctx, waiting), context.Canceled)
	require.NoError(t, streamCtx.Err())
	close(exit)
	require.Regexp(t, `(^|[^0-9])7([^0-9]|$)`, require288cError(t, r.Wait(ctx)).Error())
	require288cRead(t, ctx, func() (string, error) { return out.ReadString('\n') }, "", io.EOF)
	require288cRead(t, ctx, func() (string, error) { return diag.ReadString('\n') }, "", io.EOF)
}

func require288cError(t *testing.T, err error) error {
	t.Helper()
	require.Error(t, err)
	return err
}

func require288cRead(t *testing.T, ctx context.Context, read func() (string, error), want string, wantErr error) {
	t.Helper()
	type result struct {
		text string
		err  error
	}
	readDone := make(chan result, 1)
	go func() { text, err := read(); readDone <- result{text, err} }()
	got := sidecar285dReceive(t, ctx, readDone)
	require.Equal(t, want, got.text)
	require.ErrorIs(t, got.err, wantErr)
}

func test288cStop(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		stop         func(*sandboxPluginRunner, context.Context) error
		cancel       bool
	}{
		{"kill stdout", "stdout", (*sandboxPluginRunner).Kill, false},
		{"kill stderr canceled", "stderr", (*sandboxPluginRunner).Kill, true},
		{"force stdout canceled", "stdout", (*sandboxPluginRunner).ForceStop, true},
		{"force stderr", "stderr", (*sandboxPluginRunner).ForceStop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			finished := make(chan struct{})
			host.onExec = func(_ context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
				if req.Env["PLUGIN_MIN_PORT"] == "" {
					return sb.ExecStreamResult{}, nil
				}
				defer close(finished)
				err := send(sb.ExecStreamChunk{Stream: tc.stream, Data: []byte("blocked output")})
				return sb.ExecStreamResult{}, err
			}
			r := runner288c(host)
			err := r.Start(ctx)
			require.NoError(t, err)
			out, diag := r.Stdout(), r.Stderr()
			t.Cleanup(func() { _ = out.Close(); _ = diag.Close() })
			reader := out
			if tc.stream == "stderr" {
				reader = diag
			}
			// Read one byte; the io.Pipe write cannot return with the rest of its payload undrained.
			require288cRead(t, ctx, func() (string, error) {
				b := make([]byte, 1)
				n, err := io.ReadFull(reader, b)
				return string(b[:n]), err
			}, "b", nil)
			select {
			case <-finished:
				t.Fatal("stream callback returned before teardown")
			default:
			}
			stopCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if tc.cancel {
				cancel()
			}
			stopped := make(chan error, 1)
			go func() { stopped <- tc.stop(r, stopCtx) }()
			require.NoError(t, sidecar285dReceive(t, ctx, stopped))
			sidecar285dReceive(t, ctx, finished)
			waitDone := make(chan error, 1)
			go func() { waitDone <- r.Wait(ctx) }()
			waitErr := sidecar285dReceive(t, ctx, waitDone)
			require.NotErrorIs(t, waitErr, context.DeadlineExceeded)
			require.NoError(t, r.Kill(ctx)) // cleanup must be idempotent across stop methods
			host.mu.Lock()
			defer host.mu.Unlock()
			requireRPCCalls(t, host, "exec:container-opaque", "exec:container-opaque")
			require288cCleanupContext(t, host.calls[1])
			start, cleanup := host.execs[0], host.execs[1]
			require.Contains(t, strings.Join(start.Command, " "), "echo $$")
			require.Contains(t, strings.Join(start.Command, " "), r.pidFile)
			require.Contains(t, start.Command, "/fixture/harness")
			require.Contains(t, start.Command, "fixture argument")
			script := strings.Join(cleanup.Command, " ")
			for _, marker := range []string{"/proc/", "/stat", "kill", "rm -f", r.pidFile} {
				require.Contains(t, script, marker)
			}
		})
	}
}

func test288cTCP(t *testing.T) {
	for _, tc := range []struct {
		in, out         string
		port, published int
	}{
		{"127.0.0.1:19500", "127.0.0.1:42000", 19500, 42000},
		{"0.0.0.0:19501", "127.0.0.1:42001", 19501, 42001},
		{"[::]:19502", "127.0.0.1:42002", 19502, 42002},
		{"[::1]:19500", "127.0.0.1:42000", 19500, 42000},
		{":19500", "127.0.0.1:42000", 19500, 42000},
	} {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			r := runner288c(nil)
			r.containerPort, r.hostPort = tc.port, tc.published
			network, addr, err := r.PluginToHost("tcp", tc.in)
			require.NoError(t, err)
			require.Equal(t, "tcp", network)
			require.Equal(t, tc.out, addr)
			network, addr, err = r.HostToPlugin("tcp", tc.out)
			require.NoError(t, err)
			require.Equal(t, "tcp", network)
			require.Equal(t, "127.0.0.1:"+strconv.Itoa(tc.port), addr)
			for _, unrelated := range []string{"0.0.0.0:19499", "other.invalid:" + strconv.Itoa(tc.port)} {
				network, addr, err = r.PluginToHost("tcp", unrelated)
				require.NoError(t, err)
				require.Equal(t, "tcp", network)
				require.Equal(t, unrelated, addr)
			}
			for _, unrelated := range []string{"127.0.0.1:41999", "other.invalid:" + strconv.Itoa(tc.published)} {
				network, addr, err = r.HostToPlugin("tcp", unrelated)
				require.NoError(t, err)
				require.Equal(t, "tcp", network)
				require.Equal(t, unrelated, addr)
			}
		})
	}
}

func test288cUDS(t *testing.T) {
	t.Parallel()
	ctx := context288c(t)
	dir := rpcTestDir(t, t.TempDir(), strings.Repeat("nested", 20))
	const name = "plugin123"
	require.Greater(t, len(filepath.Join(dir, name)), 108)
	r := runner288c(nil)
	r.useTCP, r.dialSocketDir = false, dir
	address := path.Join(r.containerPluginDir, name)
	network, dial, err := r.PluginToHost("unix", address)
	require.NoError(t, err)
	require.Equal(t, "unix", network)
	require.Equal(t, filepath.Join(dir, name), dial)
	require.NotContains(t, dial, "unix://")
	network, reverse, err := r.HostToPlugin("unix", dial)
	require.NoError(t, err)
	require.Equal(t, "unix", network)
	require.Equal(t, address, reverse)
	for _, bad := range []string{r.containerPluginDir, r.containerPluginDir + "/..", r.containerPluginDir + "/nested/plugin123", r.containerPluginDir + "/bad\x00name"} {
		_, got, err := r.PluginToHost("unix", bad)
		if err == nil {
			require.Equal(t, bad, got, "invalid listener must not be rewritten")
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	alias, err := shortNodePluginSocketDir(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(alias) })
	r.dialSocketDir = alias
	network, dial, err = r.PluginToHost("unix", address)
	require.NoError(t, err)
	require.Equal(t, "unix", network)
	require.Equal(t, filepath.Join(alias, name), dial)
	require.LessOrEqual(t, len(dial)+1, 108)
	server, err := net.Listen("unix", filepath.Join(alias, name))
	require.NoError(t, err)
	defer func() { _ = server.Close() }()
	conn, err := (&net.Dialer{}).DialContext(ctx, network, dial)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	network, reverse, err = r.HostToPlugin("unix", dial)
	require.NoError(t, err)
	require.Equal(t, "unix", network)
	require.Equal(t, address, reverse)
}

func require288cCleanupContext(t *testing.T, call rpcEngineCall) {
	t.Helper()
	require.NoError(t, call.ctxErr)
	require.True(t, call.hasDeadline)
	require.LessOrEqual(t, time.Until(call.deadline), 15*time.Second)
}

func request288c(t *testing.T, host *recordingSandboxRPC, tcp bool) (SessionLaunchRequest, *sandboxRPCSessionLauncher) {
	t.Helper()
	scratch := host.caps.ScratchDir
	plugins := rpcTestDir(t, scratch, "plugins")
	stage288cHarness(t, plugins, "claude", "")
	host.caps.NamedHostMounts = []string{"fixture-cache"}
	cfg := sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge"}
	if tcp {
		cfg.Runtime = sandboxspec.KataRuntime
		host.caps.SupportedRuntimes = append(host.caps.SupportedRuntimes, sandboxspec.KataRuntime)
	}
	req := SessionLaunchRequest{Phase: "sidecar", Sandbox: cfg, Harness: harnessspec.HarnessConfig{Name: "claude"},
		Platform:    harnessinstaller.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
		ResolveOpts: harnessinstaller.ResolveOptions{PluginDir: plugins, CacheRoot: rpcTestDir(t, scratch, "cache")}, StartTimeout: 12 * time.Second,
		MountLayout: sandboxruntime.SessionMountLayout{HostOS: runtime.GOOS, HostWorkspaceDir: rpcTestDir(t, scratch, "workspace"),
			BundleDir: rpcTestDir(t, scratch, "bundle"), ImportsDir: rpcTestDir(t, scratch, "imports"),
			ArtifactsDir: rpcTestDir(t, scratch, "artifacts"), ReadOnlyWorkspace: true, ReadOnlyArtifacts: true,
			SessionStoreDir: rpcTestDir(t, scratch, "sessions"), LLMProxySocketPath: filepath.Join(t.TempDir(), "host-proxy.sock"),
			LLMProxyToken: "synthetic-fixture", LLMProxyUpstreamHost: "model.example.invalid"}}
	req.Sandbox.Mounts = append(req.Sandbox.Mounts, sandboxspec.MountSpec{Source: "named:fixture-cache", Target: "/fixture-cache", ReadOnly: true})
	return req, &sandboxRPCSessionLauncher{engine: newSandboxRPCEngine(host, nil, true, sandboxRPCEngineOptions{}), useLLMProxy: true}
}

func test288cShared(t *testing.T) {
	t.Parallel()
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, l := request288c(t, host, true)
	workPort, expert1Port, expert2Port := port288c(t), port288c(t), port288c(t)
	host.forwarded = map[uint32]uint32{19500: workPort, 19501: expert1Port, 19502: expert2Port}
	host.onExec = loopback288c(t, host, "")
	spec := rpcManagedSpec(t, host)
	spec.PublishPluginPort, spec.ExtraPluginPorts = true, []int{19501, 19502}
	managed, err := l.engine.StartManagedContainer(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, "work-node", managed.ContainerName)
	req.NodeContainer = &NodeContainerTarget{ContainerName: managed.ContainerName, HostOS: "linux", UseTCPPlugin: true, HostPluginPort: int(workPort), ExtraHostPluginPorts: map[int]int{19501: int(expert1Port), 19502: int(expert2Port)}}
	firstGroup := []struct{ role, port string }{{"work", "19500"}, {NodeExpert1Role, "19501"}, {NodeExpert2Role, "19502"}}
	exerciseSharedRoles288c(t, ctx, l, req, firstGroup)
	qcGroup := []struct{ role, port string }{{"qc", "19500"}}
	exerciseSharedRoles288c(t, ctx, l, req, qcGroup)
	sandboxCount, containerCount := hostCounts288c(host)
	require.Equal(t, 1, sandboxCount)
	require.Equal(t, 1, containerCount)
	allRoles := append(append([]struct{ role, port string }{}, firstGroup...), qcGroup...)
	pluginExecs := snapshotPluginExecs288c(host)
	require.Len(t, pluginExecs, len(allRoles))
	for _, row := range allRoles {
		requireSharedPluginExec288c(t, pluginExecs, req, row.role, row.port)
	}
	require.Len(t, snapshotToolExecs288c(t, host), len(allRoles))
	for _, call := range host.calls {
		require.NotContains(t, []string{"remove", "destroy"}, call.method)
	}
}

func exerciseSharedRoles288c(t *testing.T, ctx context.Context, launcher *sandboxRPCSessionLauncher, req SessionLaunchRequest, roles []struct{ role, port string }) {
	t.Helper()
	handles := launchSharedRoles288c(t, ctx, launcher, req, roles)
	for i := range roles {
		require.Equal(t, req.NodeContainer.ContainerName, handles[i].ContainerID())
		tool := toolExecFactoryFor(launcher.engine, launcher.engine)(handles[i].ContainerID())
		out, _, code, err := tool(ctx, ".", []string{"fixture-tool"}, nil, nil)
		require.NoError(t, err)
		require.Zero(t, code)
		require.Equal(t, "tool routed", out)
		require.NoError(t, handles[i].Close())
	}
}

func launchSharedRoles288c(t *testing.T, ctx context.Context, launcher *sandboxRPCSessionLauncher, req SessionLaunchRequest, roles []struct{ role, port string }) []SessionHandle {
	t.Helper()
	handles := make([]SessionHandle, len(roles))
	errs := make([]error, len(roles))
	var wg sync.WaitGroup
	for i, row := range roles {
		i, row := i, row
		wg.Add(1)
		go func() {
			defer wg.Done()
			roleReq := req
			roleReq.Phase = row.role
			handles[i], errs[i] = launcher.Launch(ctx, roleReq)
		}()
	}
	wg.Wait()
	for i := range roles {
		require.NoError(t, errs[i])
		require.NotNil(t, handles[i])
	}
	return handles
}

func snapshotPluginExecs288c(host *recordingSandboxRPC) []sb.ExecStreamRequest {
	host.mu.Lock()
	defer host.mu.Unlock()
	var out []sb.ExecStreamRequest
	for _, exec := range host.execs {
		if exec.Env["PLUGIN_MIN_PORT"] != "" {
			out = append(out, exec)
		}
	}
	return out
}

func requireSharedPluginExec288c(t *testing.T, execs []sb.ExecStreamRequest, req SessionLaunchRequest, role, port string) {
	t.Helper()
	matches := 0
	for _, exec := range execs {
		if exec.Env["PLUGIN_MIN_PORT"] != port || exec.Env["PLUGIN_MAX_PORT"] != port {
			continue
		}
		if !strings.Contains(strings.Join(exec.Command, " "), req.NodeContainer.HarnessDirForRole(role)) {
			continue
		}
		require.Equal(t, "container-1", exec.ContainerID)
		matches++
	}
	require.Equal(t, 1, matches)
}

func snapshotToolExecs288c(t *testing.T, host *recordingSandboxRPC) []sb.ExecStreamRequest {
	t.Helper()
	host.mu.Lock()
	defer host.mu.Unlock()
	var out []sb.ExecStreamRequest
	for _, exec := range host.execs {
		if len(exec.Command) == 1 && exec.Command[0] == "fixture-tool" {
			require.Equal(t, "container-1", exec.ContainerID)
			out = append(out, exec)
		}
	}
	return out
}

func test288cOwned(t *testing.T) {
	modes := []bool{true}
	if runtime.GOOS == "linux" {
		modes = append(modes, false)
	}
	for _, tcp := range modes {
		t.Run(fmt.Sprintf("tcp=%t", tcp), func(t *testing.T) {
			t.Parallel()
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			req, l := request288c(t, host, tcp)
			aliases := watch288cAliases(t)
			host.forwarded = map[uint32]uint32{19500: port288c(t)}
			host.onExec = loopback288c(t, host, "")
			if tcp {
				req.MountLayout.ToolsDir = rpcTestDir(t, host.caps.ScratchDir, "tools")
				req.GoTools = []plan.ToolSpec{{ID: "fixture-tool", Name: "fixture-tool", Kind: "go", Source: "type Input struct{}\nfunc Invoke(_ _nibcontext.Context, _ Input) (ToolResponse[any], error) { var out any; return ToolResponse[any]{Accepted: true, Output: &out}, nil }"}}
			}
			h, err := l.Launch(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, h)
			t.Cleanup(func() { _ = h.Close() })
			require.Equal(t, "host-assigned-name", h.ContainerID())
			requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1")
			container := host.containers[0]
			socket := require288cSidecarMounts(t, host, req, container, tcp)
			if socket != "" {
				info, err := os.Stat(socket)
				require.NoError(t, err)
				require.True(t, info.IsDir())
				require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
			}
			require.NoError(t, h.Close())
			require.NoError(t, h.Close())
			requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "exec:container-1", "remove:container-1", "destroy:sandbox-1")
			for _, call := range host.calls[4:] {
				require288cCleanupContext(t, call)
			}
			if socket != "" {
				require.NoDirExists(t, socket)
			}
			aliases(host.caps.ScratchDir)
		})
	}
}

func require288cSidecarMounts(t *testing.T, host *recordingSandboxRPC, req SessionLaunchRequest, c sb.ContainerCreateRequest, tcp bool) string {
	t.Helper()
	require.Equal(t, []string{"/bin/sh"}, c.Command)
	require.Equal(t, []string{"-c", sandboxruntime.NodeContainerBlockingScript}, c.Args)
	require.Equal(t, "/workspace", c.WorkingDir)
	require.Equal(t, map[string]string{"HOME": "/tmp/sofa-home", "TMPDIR": "/tmp", "GIT_OPTIONAL_LOCKS": "0"}, c.Env)
	require.True(t, c.UseLLMProxy)
	mounts := map[string]sb.ContainerMount{}
	for _, m := range c.Mounts {
		require.NotContains(t, mounts, m.ContainerPath)
		mounts[m.ContainerPath] = m
		require.NotContains(t, m.ContainerPath, "llm-proxy.sock")
		require.NotEqual(t, req.MountLayout.LLMProxySocketPath, m.HostSubpath)
		if m.NamedMount == "" {
			require.True(t, filepath.IsLocal(m.HostSubpath))
			require.False(t, filepath.IsAbs(m.HostSubpath))
		}
	}
	for _, m := range []sb.ContainerMount{
		{HostSubpath: "workspace", ContainerPath: "/workspace", ReadOnly: true},
		{HostSubpath: "artifacts", ContainerPath: "/.sofa/artifacts", ReadOnly: true},
		{HostSubpath: "bundle", ContainerPath: "/.sofa/bundle", ReadOnly: true},
		{HostSubpath: "imports", ContainerPath: "/.sofa/imports", ReadOnly: true},
		{HostSubpath: "sessions", ContainerPath: "/.sofa/session-store"},
		{NamedMount: "fixture-cache", ContainerPath: "/fixture-cache", ReadOnly: true},
	} {
		require.Equal(t, m, mounts[m.ContainerPath])
	}
	require.True(t, mounts["/.sofa/harness"].ReadOnly)
	if req.MountLayout.ToolsDir != "" {
		require.Equal(t, sb.ContainerMount{HostSubpath: "tools", ContainerPath: "/.sofa/tools", ReadOnly: true}, mounts["/.sofa/tools"])
	}
	socket := mounts[sandboxruntime.ContainerPluginDirForRoot("/.sofa")]
	if tcp {
		require.Equal(t, []uint32{19500}, c.ExposePorts)
		require.Empty(t, socket)
		return ""
	}
	require.Empty(t, c.ExposePorts)
	require.NotEmpty(t, socket.HostSubpath)
	require.False(t, socket.ReadOnly)
	require.True(t, strings.HasPrefix(filepath.Base(socket.HostSubpath), "sidecar-pl-"))
	return filepath.Join(host.caps.ScratchDir, socket.HostSubpath)
}

func watch288cAliases(t *testing.T) func(string) {
	t.Helper()
	aliases := func(root string) []string {
		var found []string
		for _, base := range []string{os.TempDir(), "/tmp"} {
			paths, err := filepath.Glob(filepath.Join(base, "sofa-pl-*"))
			require.NoError(t, err)
			for _, alias := range paths {
				if target, err := os.Readlink(alias); err == nil && strings.HasPrefix(target, root+string(os.PathSeparator)) {
					found = append(found, alias)
				}
			}
		}
		return found
	}
	return func(root string) { t.Helper(); require.Empty(t, aliases(root), "reclaimed socket aliases") }
}

func test288cRollback(t *testing.T) {
	failure := errors.New("stage 288c injected allocation failure")
	for _, row := range []struct {
		name, fail  string
		tcp, cancel bool
		calls       []string
	}{
		{"sandbox", "sandbox", false, false, []string{"sandbox:"}},
		{"container", "container", false, true, []string{"sandbox:", "container:sandbox-1", "destroy:sandbox-1"}},
		{"start", "start", false, true, []string{"sandbox:", "container:sandbox-1", "start:container-1", "remove:container-1", "destroy:sandbox-1"}},
		{"missing forwarded port", "", true, false, []string{"sandbox:", "container:sandbox-1", "start:container-1", "remove:container-1", "destroy:sandbox-1"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context288c(t))
			defer cancel()
			host := newRecordingSandboxRPC(t)
			req, l := request288c(t, host, row.tcp)
			aliases := watch288cAliases(t)
			var socketAllocated []string
			host.fault = func(method string) error {
				if method == row.fail {
					if runtime.GOOS == "linux" && method != "sandbox" {
						socketAllocated, _ = filepath.Glob(filepath.Join(host.caps.ScratchDir, "sidecar-pl-*"))
					}
					if row.cancel {
						cancel()
					}
					return failure
				}
				return nil
			}
			h, err := l.Launch(ctx, req)
			require.Nil(t, h)
			if row.fail != "" {
				require.ErrorContains(t, err, failure.Error())
			} else {
				require.ErrorContains(t, err, "19500")
			}
			requireRPCCalls(t, host, row.calls...)
			require.Empty(t, host.execs)
			for _, call := range host.calls {
				if call.method == "remove" || call.method == "destroy" {
					require288cCleanupContext(t, call)
				}
			}
			if runtime.GOOS == "linux" && (row.fail == "container" || row.fail == "start") {
				require.Len(t, socketAllocated, 1)
			}
			for _, socket := range socketAllocated {
				require.NoDirExists(t, socket)
			}
			remaining, err := filepath.Glob(filepath.Join(host.caps.ScratchDir, "sidecar-pl-*"))
			require.NoError(t, err)
			require.Empty(t, remaining)
			aliases(host.caps.ScratchDir)
		})
	}
}

func test288cRelaunchReclaims(t *testing.T) {
	t.Parallel()
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, launcher := request288c(t, host, true)
	host.forwarded = map[uint32]uint32{19500: port288c(t)}
	host.onExec = loopback288c(t, host, "")
	handle, err := launcher.Launch(ctx, req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })
	relauncher, ok := handle.Opener().(harnessruntime.Relauncher)
	require.True(t, ok)
	require.NoError(t, relauncher.Relaunch(ctx))
	require.Equal(t, []string{"remove:container-1", "destroy:sandbox-1"}, rpcOwnedCleanupCalls288c(host))
	host.mu.Lock()
	require.Len(t, host.containers, 2)
	require.Len(t, host.sandboxes, 2)
	host.mu.Unlock()
	require.NoError(t, handle.Close())
	require.Equal(t, []string{"remove:container-1", "destroy:sandbox-1", "remove:container-2", "destroy:sandbox-2"}, rpcOwnedCleanupCalls288c(host))
}

func rpcOwnedCleanupCalls288c(host *recordingSandboxRPC) []string {
	host.mu.Lock()
	defer host.mu.Unlock()
	var calls []string
	for _, call := range host.calls {
		if call.method == "remove" || call.method == "destroy" {
			calls = append(calls, call.method+":"+call.id)
		}
	}
	return calls
}

type stalledStart288c struct {
	*recordingSandboxRPC
	entered chan context.Context
}

func (m *stalledStart288c) StartContainer(ctx context.Context, id string) (sb.ContainerStartResult, error) {
	m.mu.Lock()
	err := m.record(ctx, "start", id)
	m.mu.Unlock()
	if err != nil {
		return sb.ContainerStartResult{}, err
	}
	m.entered <- ctx
	<-ctx.Done()
	return sb.ContainerStartResult{}, ctx.Err()
}

func test288cProvisionCancellation(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context288c(t))
		defer cancel()
		waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer waitCancel()
		host := newRecordingSandboxRPC(t)
		manager := &stalledStart288c{recordingSandboxRPC: host, entered: make(chan context.Context, 1)}
		r := &sandboxPluginRunner{manager: manager, sidecar: &sandboxSidecarPlan{useTCP: true}, startBudget: time.Minute}
		done := make(chan error, 1)
		go func() { done <- r.Start(ctx) }()
		provisionCtx := sidecar285dReceive(t, waitCtx, manager.entered)
		cancel()
		require.ErrorIs(t, provisionCtx.Err(), context.Canceled)
		require.ErrorIs(t, sidecar285dReceive(t, waitCtx, done), context.Canceled)
		requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "remove:container-1", "destroy:sandbox-1")
		require288cLiveCleanupCalls(t, host)
	})
	t.Run("launch", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context288c(t))
		defer cancel()
		waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer waitCancel()
		host := newRecordingSandboxRPC(t)
		req, _ := request288c(t, host, true)
		manager := &stalledStart288c{recordingSandboxRPC: host, entered: make(chan context.Context, 1)}
		launcher := &sandboxRPCSessionLauncher{
			engine:      newSandboxRPCEngine(manager, nil, true, sandboxRPCEngineOptions{}),
			useLLMProxy: true,
		}
		done := make(chan error, 1)
		go func() {
			_, err := launcher.Launch(ctx, req)
			done <- err
		}()
		provisionCtx := sidecar285dReceive(t, waitCtx, manager.entered)
		cancel()
		require.ErrorIs(t, provisionCtx.Err(), context.Canceled)
		require.ErrorIs(t, sidecar285dReceive(t, waitCtx, done), context.Canceled)
		requireRPCCalls(t, host, "sandbox:", "container:sandbox-1", "start:container-1", "remove:container-1", "destroy:sandbox-1")
		require288cLiveCleanupCalls(t, host)
	})
}

func require288cLiveCleanupCalls(t *testing.T, host *recordingSandboxRPC) {
	t.Helper()
	host.mu.Lock()
	defer host.mu.Unlock()
	seen := 0
	for _, call := range host.calls {
		if call.method != "remove" && call.method != "destroy" {
			continue
		}
		seen++
		require288cCleanupContext(t, call)
	}
	require.Positive(t, seen)
}

func test288cStagedHarness(t *testing.T) {
	for _, tc := range []struct {
		name     string
		external bool
	}{{name: "default_home"}, {name: "external_plugin_dir", external: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			req, launcher := request288c(t, host, true)
			home := t.TempDir()
			plugins := filepath.Join(home, ".sofa", "plugins")
			if tc.external {
				plugins = filepath.Join(t.TempDir(), "external-plugins")
			}
			entry := stage288cHarness(t, plugins, "claude", "")
			entryName := filepath.Base(entry)
			req.ResolveOpts.PluginDir = ""
			req.ResolveOpts.UserHomeDir = home
			if tc.external {
				req.ResolveOpts.PluginDir = plugins
			}
			req.ResolveOpts.LookupEnv = func(string) (string, bool) { return "", false }
			req.MountLayout.ReadOnlyWorkspace = false
			host.forwarded = map[uint32]uint32{19500: port288c(t)}
			host.onExec = loopback288c(t, host, "")
			handle, err := launcher.Launch(ctx, req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = handle.Close() })
			host.mu.Lock()
			container := host.containers[0]
			host.mu.Unlock()
			mounts := make(map[string]sb.ContainerMount, len(container.Mounts))
			for _, mount := range container.Mounts {
				mounts[mount.ContainerPath] = mount
			}
			harnessMount, ok := mounts["/.sofa/harness"]
			require.True(t, ok)
			require.True(t, harnessMount.ReadOnly)
			require.True(t, filepath.IsLocal(harnessMount.HostSubpath))
			stagedDir := filepath.Join(host.caps.ScratchDir, harnessMount.HostSubpath)
			require.FileExists(t, filepath.Join(stagedDir, entryName))
			require.NotEqual(t, filepath.Join(plugins, "sofa-harness-claude"), stagedDir)
			workspace, ok := mounts["/workspace"]
			require.True(t, ok)
			require.True(t, workspace.ReadOnly)
			exec := lastExec288c(t, host)
			require.Contains(t, strings.Join(exec.Command, " "), "/.sofa/harness/"+entryName)
		})
	}
	t.Run("reuse_across_restarts", test288cStagedHarnessReuse)
	t.Run("provision_failure_reuses_stage", test288cStagedHarnessProvisionFailure)
	t.Run("reinstall_replaces_stage", test288cStagedHarnessReinstall)
}

func stagedDefaultHome288c(t *testing.T, host *recordingSandboxRPC) (SessionLaunchRequest, *sandboxRPCSessionLauncher, string, string) {
	t.Helper()
	req, launcher := request288c(t, host, true)
	home := t.TempDir()
	entry := stage288cHarness(t, filepath.Join(home, ".sofa", "plugins"), "claude", "")
	req.ResolveOpts.PluginDir = ""
	req.ResolveOpts.UserHomeDir = home
	req.ResolveOpts.LookupEnv = func(string) (string, bool) { return "", false }
	host.forwarded = map[uint32]uint32{19500: port288c(t)}
	host.onExec = loopback288c(t, host, "")
	return req, launcher, entry, filepath.Base(entry)
}

func sidecarHarnessMount288c(t *testing.T, host *recordingSandboxRPC, index int) sb.ContainerMount {
	t.Helper()
	host.mu.Lock()
	defer host.mu.Unlock()
	require.Greater(t, len(host.containers), index)
	for _, mount := range host.containers[index].Mounts {
		if mount.ContainerPath == "/.sofa/harness" {
			return mount
		}
	}
	t.Fatalf("container %d has no /.sofa/harness mount", index)
	return sb.ContainerMount{}
}

func test288cStagedHarnessReuse(t *testing.T) {
	t.Parallel()
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, launcher, entry, entryName := stagedDefaultHome288c(t, host)
	staged := map[string]struct{}{}
	for i := 0; i < 3; i++ {
		handle, err := launcher.Launch(ctx, req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = handle.Close() })
		mount := sidecarHarnessMount288c(t, host, i)
		require.True(t, mount.ReadOnly)
		require.True(t, filepath.IsLocal(mount.HostSubpath))
		stagedDir := filepath.Join(host.caps.ScratchDir, filepath.FromSlash(mount.HostSubpath))
		require.FileExists(t, filepath.Join(stagedDir, entryName))
		staged[stagedDir] = struct{}{}
		require.NoError(t, handle.Close())
	}
	require.Len(t, staged, 1, "sidecar restarts must reuse one staged harness tree")
	for stagedDir := range staged {
		require.FileExists(t, filepath.Join(stagedDir, entryName))
	}
	require.FileExists(t, entry, "the source harness install must remain intact")
	require.Len(t, rpcOwnedCleanupCalls288c(host), 6)
	tmp, err := filepath.Glob(filepath.Join(host.caps.ScratchDir, "harness", "sidecar", "*-tmp-*"))
	require.NoError(t, err)
	require.Empty(t, tmp)
}

func test288cStagedHarnessProvisionFailure(t *testing.T) {
	t.Parallel()
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, launcher, entry, entryName := stagedDefaultHome288c(t, host)
	failure := errors.New("stage 288c provisioning failure")
	host.fault = func(method string) error {
		if method == "start" {
			return failure
		}
		return nil
	}
	for i := 0; i < 2; i++ {
		handle, err := launcher.Launch(ctx, req)
		require.Nil(t, handle)
		require.ErrorContains(t, err, failure.Error())
	}
	entries, err := os.ReadDir(filepath.Join(host.caps.ScratchDir, "harness", "sidecar"))
	require.NoError(t, err)
	var stagedDirs []string
	for _, entry := range entries {
		require.NotContains(t, entry.Name(), "-tmp-")
		stagedDirs = append(stagedDirs, entry.Name())
	}
	require.Len(t, stagedDirs, 1, "failed provisioning must not accumulate staged harness copies")
	require.FileExists(t, filepath.Join(host.caps.ScratchDir, "harness", "sidecar", stagedDirs[0], entryName))
	require.FileExists(t, entry, "the source harness install must remain intact")
	require.Len(t, rpcOwnedCleanupCalls288c(host), 4)
}

func test288cStagedHarnessReinstall(t *testing.T) {
	t.Parallel()
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, launcher := request288c(t, host, true)
	home := t.TempDir()
	plugins := filepath.Join(home, ".sofa", "plugins")
	initial := stage288cHarness(t, plugins, "claude", "")
	bundle := filepath.Dir(initial)
	const payload = "runtime-version.txt"
	require.NoError(t, os.WriteFile(filepath.Join(bundle, payload), []byte("v1"), 0o600))
	req.ResolveOpts.PluginDir = ""
	req.ResolveOpts.UserHomeDir = home
	req.ResolveOpts.LookupEnv = func(string) (string, bool) { return "", false }
	host.forwarded = map[uint32]uint32{19500: port288c(t)}
	host.onExec = loopback288c(t, host, "")
	require.Equal(t, "v1", launchAndReadPayload288c(t, ctx, host, launcher, req, 0, payload))

	// Reinstall into the same local discovery path, as install-local-plugins does.
	replacement := stage288cHarness(t, filepath.Join(plugins, ".install-stage"), "claude", "")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(replacement), payload), []byte("v2"), 0o600))
	require.NoError(t, os.Rename(bundle, filepath.Join(plugins, ".previous-bundle")))
	require.NoError(t, os.Rename(filepath.Dir(replacement), bundle))
	require.FileExists(t, initial)
	require.Equal(t, "v2", launchAndReadPayload288c(t, ctx, host, launcher, req, 1, payload),
		"a new sidecar must mount the reinstalled bundle")

	entries, err := os.ReadDir(filepath.Join(host.caps.ScratchDir, "harness", "sidecar"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "reinstall must keep one bounded staged harness tree")
	staged := filepath.Join(host.caps.ScratchDir, "harness", "sidecar", entries[0].Name())
	require.FileExists(t, filepath.Join(staged, payload))
	body, err := os.ReadFile(filepath.Join(staged, payload))
	require.NoError(t, err)
	require.Equal(t, "v2", string(body))
	require.FileExists(t, filepath.Join(bundle, payload), "the reinstalled source harness must remain intact")
}

func launchAndReadPayload288c(
	t *testing.T,
	ctx context.Context,
	host *recordingSandboxRPC,
	launcher *sandboxRPCSessionLauncher,
	req SessionLaunchRequest,
	index int,
	payload string,
) string {
	t.Helper()
	handle, err := launcher.Launch(ctx, req)
	require.NoError(t, err)
	mount := sidecarHarnessMount288c(t, host, index)
	require.True(t, mount.ReadOnly)
	require.True(t, filepath.IsLocal(mount.HostSubpath))
	body, err := os.ReadFile(filepath.Join(host.caps.ScratchDir, filepath.FromSlash(mount.HostSubpath), payload))
	require.NoError(t, err)
	require.NoError(t, handle.Close())
	return string(body)
}

func test288cOpener(t *testing.T) {
	// Allow two real AutoMTLS plugin starts under package-level parallel load.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute+15*time.Second)
	t.Cleanup(cancel)
	host := newRecordingSandboxRPC(t)
	req, l := request288c(t, host, true)
	req.StartTimeout = time.Minute
	root, err := os.MkdirTemp("/tmp", "288c-opener-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	t.Setenv("TMPDIR", root) //nolint:tmgocheck // POSIX short UDS path fixture redirects os.TempDir via TMPDIR
	host.forwarded = map[uint32]uint32{19500: port288c(t)}
	host.onExec = loopback288c(t, host, "")
	cfg, err := l.clientConfig(req, harnessruntime.OpenerOptions{StartTimeout: req.StartTimeout})
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.True(t, cfg.AutoMTLS)
	require.True(t, cfg.SkipHostEnv)
	require.Equal(t, sdk.Handshake, cfg.HandshakeConfig)
	require.Equal(t, []plugin.Protocol{plugin.ProtocolGRPC}, cfg.AllowedProtocols)
	require.Implements(t, (*plugin.GRPCPlugin)(nil), cfg.Plugins[sdk.PluginName])
	require.NotNil(t, cfg.RunnerFunc)
	a, err := cfg.RunnerFunc(hclog.NewNullLogger(), exec.Command("fixture"), root)
	require.NoError(t, err)
	b, err := cfg.RunnerFunc(hclog.NewNullLogger(), exec.Command("fixture"), root)
	require.NoError(t, err)
	require.IsType(t, &sandboxPluginRunner{}, a)
	require.IsType(t, &sandboxPluginRunner{}, b)
	require.NotSame(t, a, b)
	h, err := l.Launch(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, h)
	t.Cleanup(func() { _ = h.Close() })
	opener, ok := h.Opener().(harnessruntime.Relauncher)
	require.True(t, ok)
	require.NoError(t, opener.Relaunch(ctx))
	caps, err := h.Opener().Capabilities(ctx)
	require.NoError(t, err)
	require.True(t, caps.SupportsSessionFork)
	require.NoError(t, h.Close())
	host.mu.Lock()
	defer host.mu.Unlock()
	require.Len(t, host.execs, 2, "both independent generations must start")
	for _, e := range host.execs {
		require.NotEmpty(t, e.Env["PLUGIN_CLIENT_CERT"])
		require.NotContains(t, e.Env, "PLUGIN_UNIX_SOCKET_DIR")
	}
	paths, err := filepath.Glob(filepath.Join(root, "s-*"))
	require.NoError(t, err)
	require.Empty(t, paths)
}

const pluginFixture288c = "TestSandbox288cSDKProcess"
const mainID288c = "288c-main"
const forkID288c = "288c-fork"

func shellWord288c(word string) string { return "'" + strings.ReplaceAll(word, "'", "'\"'\"'") + "'" }

func stage288cHarness(t *testing.T, plugins, name, report string) string {
	t.Helper()
	dir := rpcTestDir(t, plugins, "sofa-harness-"+name)
	entry := filepath.Join(dir, "sofa-harness-"+name)
	executable, err := os.Executable()
	require.NoError(t, err)
	script := "#!/bin/sh\nexport SOFA_288C_FIXTURE=1 SOFA_288C_REPORT=" + shellWord288c(report) + "\nexec " + shellWord288c(executable) + " -test.run=^" + pluginFixture288c + "$\n"
	if runtime.GOOS == "windows" {
		entry += ".cmd"
		script = "@echo off\r\nset SOFA_288C_FIXTURE=1\r\nset SOFA_288C_REPORT=" + report + "\r\n\"" + executable + "\" -test.run=" + pluginFixture288c + "\r\n"
	}
	require.NoError(t, os.WriteFile(entry, []byte(script), 0o700))
	return entry
}

var (
	port288cMu   sync.Mutex
	port288cUsed        = map[uint32]struct{}{}
	port288cNext uint32 = 20000
)

func port288c(t *testing.T) uint32 {
	t.Helper()
	port288cMu.Lock()
	defer port288cMu.Unlock()
	// Allocate below Linux's default ephemeral range (32768-60999) so parallel
	// package tests using :0 cannot grab the port between our probe and the
	// plugin child's bind.
	for candidate := port288cNext; candidate < 30000; candidate++ {
		if _, used := port288cUsed[candidate]; used {
			continue
		}
		l, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", candidate))
		if err != nil {
			continue
		}
		require.NoError(t, l.Close())
		port288cUsed[candidate] = struct{}{}
		port288cNext = candidate + 1
		return candidate
	}
	for {
		l, err := net.Listen("tcp4", "0.0.0.0:0")
		require.NoError(t, err)
		port := uint32(l.Addr().(*net.TCPAddr).Port)
		require.NoError(t, l.Close())
		if _, used := port288cUsed[port]; used {
			continue
		}
		port288cUsed[port] = struct{}{}
		return port
	}
}

type wire288c struct {
	Kind, ID, Fork, Socket, Upstream, GitLocks string
	VirtualAuth                                bool
}

type sdkHarness288c struct {
	v2.UnimplementedAgentHarnessServer
}

func TestSandbox288cSDKProcess(t *testing.T) {
	if os.Getenv("SOFA_288C_FIXTURE") != "1" {
		return
	}
	sdk.Serve(sdkHarness288c{})
	os.Exit(0) // stdout is the go-plugin protocol, not testing's PASS line.
}

func (sdkHarness288c) GetCapabilities(context.Context, *v2.GetCapabilitiesRequest) (*v2.GetCapabilitiesResponse, error) {
	return &v2.GetCapabilitiesResponse{
		HarnessName: "claude", HarnessVersion: "test", ProtocolVersion: 2, SupportsSessionFork: true,
		SupportedProviderTypes: []string{"openai"},
		BuiltinTools:           []*v2.BuiltinToolSpec{{Name: "Read", Category: v2.ToolCategory_TOOL_CATEGORY_READ}},
	}, nil
}

func report288c(ctx context.Context, event wire288c) error {
	endpoint := os.Getenv("SOFA_288C_REPORT")
	if endpoint == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", endpoint)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return json.NewEncoder(conn).Encode(event)
}

func (sdkHarness288c) OpenSession(ctx context.Context, req *v2.OpenSessionRequest) (*v2.OpenSessionResponse, error) {
	id := mainID288c
	if req.GetForkFromSessionId() != "" {
		id = forkID288c
	}
	env := req.GetHarnessEnv()
	event := wire288c{Kind: "open", ID: id, Fork: req.GetForkFromSessionId(), Socket: env[harnessruntime.EnvLLMProxySocket],
		Upstream: env[harnessruntime.EnvLLMProxyUpstream], GitLocks: os.Getenv("GIT_OPTIONAL_LOCKS"),
		VirtualAuth: req.GetProvider().GetApiKey() == (rpcCutoverProxy{}).VirtualToken() && env[harnessruntime.EnvLLMProxyToken] == (rpcCutoverProxy{}).VirtualToken()}
	if err := report288c(ctx, event); err != nil {
		return nil, err
	}
	return &v2.OpenSessionResponse{SessionId: id}, nil
}

func (sdkHarness288c) RunTurn(stream v2.AgentHarness_RunTurnServer) error {
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	start := frame.GetStartTurn()
	if start == nil {
		return errors.New("expected StartTurn")
	}
	if err := report288c(stream.Context(), wire288c{Kind: "turn", ID: start.GetSessionId()}); err != nil {
		return err
	}
	if start.GetSessionId() == mainID288c {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	return stream.Send(&v2.PluginTurnFrame{Payload: &v2.PluginTurnFrame_TurnResult{TurnResult: &v2.TurnResult{TurnId: start.GetTurnId(), FinalContent: "288c wire answer"}}})
}

func (sdkHarness288c) CloseSession(context.Context, *v2.CloseSessionRequest) (*v2.CloseSessionResponse, error) {
	return &v2.CloseSessionResponse{}, nil
}

// The fixture substitutes local sockets for the manager's published endpoints. It
// preserves the container address in the handshake and leaves the TLS bytes intact.
func loopback288c(t *testing.T, host *recordingSandboxRPC, report string) func(context.Context, sb.ExecStreamRequest, func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	return func(ctx context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult, error) {
		if _, ok := req.Env[sdk.Handshake.MagicCookieKey]; !ok {
			if len(req.Command) == 1 && req.Command[0] == "fixture-tool" {
				return sb.ExecStreamResult{}, send(sb.ExecStreamChunk{Stream: "stdout", Data: []byte("tool routed")})
			}
			return sb.ExecStreamResult{}, nil
		}
		env, translate, cleanup, err := endpoint288c(host, req)
		if err != nil {
			return sb.ExecStreamResult{}, err
		}
		defer cleanup()
		ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, executable, "-test.run=^"+pluginFixture288c+"$")
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.Env = append(cmd.Env, "SOFA_288C_FIXTURE=1", "SOFA_288C_REPORT="+report)
		cmd.Stdout = &handshakeWriter288c{translate: translate, send: send}
		cmd.Stderr = writeFunc288c(func(p []byte) (int, error) { return len(p), send(sb.ExecStreamChunk{Stream: "stderr", Data: p}) })
		err = cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			return sb.ExecStreamResult{ExitCode: int32(exit.ExitCode())}, nil
		}
		return sb.ExecStreamResult{}, err
	}
}

func endpoint288c(host *recordingSandboxRPC, req sb.ExecStreamRequest) (map[string]string, func(string) string, func(), error) {
	env := make(map[string]string, len(req.Env))
	for k, v := range req.Env {
		env[k] = v
	}
	if port := env["PLUGIN_MIN_PORT"]; port != "" {
		n, err := strconv.ParseUint(port, 10, 32)
		if err != nil {
			return nil, nil, nil, err
		}
		published := host.forwarded[uint32(n)]
		if published == 0 {
			return nil, nil, nil, fmt.Errorf("no fixture port for %s", port)
		}
		env["PLUGIN_MIN_PORT"], env["PLUGIN_MAX_PORT"] = strconv.Itoa(int(published)), strconv.Itoa(int(published))
		return env, func(string) string { return "0.0.0.0:" + port }, func() {}, nil
	}
	containerDir := env["PLUGIN_UNIX_SOCKET_DIR"]
	host.mu.Lock()
	var mount string
	for i, c := range host.containers {
		if req.ContainerID != fmt.Sprintf("container-%d", i+1) {
			continue
		}
		for _, m := range c.Mounts {
			if m.ContainerPath == containerDir {
				mount = m.HostSubpath
				break
			}
		}
	}
	host.mu.Unlock()
	if containerDir == "" || mount == "" {
		return nil, nil, nil, fmt.Errorf("no plugin socket mount for %q in %s", containerDir, req.ContainerID)
	}
	root, err := os.MkdirTemp("/tmp", "288c-plugin-")
	if err != nil {
		return nil, nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	alias := filepath.Join(root, "s")
	if err := os.Symlink(filepath.Join(host.caps.ScratchDir, mount), alias); err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	env["PLUGIN_UNIX_SOCKET_DIR"] = alias
	return env, func(address string) string { return path.Join(containerDir, filepath.Base(address)) }, cleanup, nil
}

type writeFunc288c func([]byte) (int, error)

func (f writeFunc288c) Write(p []byte) (int, error) { return f(p) }

type handshakeWriter288c struct {
	pending   []byte
	sent      bool
	translate func(string) string
	send      func(sb.ExecStreamChunk) error
}

func (w *handshakeWriter288c) Write(p []byte) (int, error) {
	payload := p
	if !w.sent {
		w.pending = append(w.pending, p...)
		line, rest, ok := strings.Cut(string(w.pending), "\n")
		if !ok {
			return len(p), nil
		}
		fields := strings.Split(line, "|")
		if len(fields) < 5 {
			return 0, fmt.Errorf("invalid SDK handshake frame")
		}
		fields[3] = w.translate(fields[3])
		payload = []byte(strings.Join(fields, "|") + "\n" + rest)
		w.pending = nil
		w.sent = true
	}
	if err := w.send(sb.ExecStreamChunk{Stream: "stdout", Data: payload}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func wireReceiver288c(t *testing.T) (string, <-chan wire288c) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	events := make(chan wire288c, 16)
	done := make(chan struct{})
	t.Cleanup(func() { _ = l.Close(); <-done })
	go func() {
		defer close(done)
		defer close(events)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			var e wire288c
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			err = json.NewDecoder(conn).Decode(&e)
			_ = conn.Close()
			if err != nil {
				t.Error("decode sandbox harness observation:", err)
				return
			}
			select {
			case events <- e:
			default:
				t.Error("unexpected excess harness observations")
				return
			}
		}
	}()
	return l.Addr().String(), events
}

func test288cExternal(t *testing.T) {
	host := newRecordingSandboxRPC(t)
	origPrepareNodeHarnessDir := prepareNodeHarnessDir
	prepareNodeHarnessDir = dispatchRPCPrepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = origPrepareNodeHarnessDir })
	report, events := wireReceiver288c(t)
	plugins := rpcTestDir(t, host.caps.ScratchDir, "external-plugins")
	_ = stage288cHarness(t, plugins, "claude", report)
	host.forwarded = map[uint32]uint32{19500: port288c(t)}
	host.onExec = loopback288c(t, host, report)
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	executor := &SofaWorkerExecutor{GitAdapter: &roundDisciplineGitAdapter{}, BlobStore: store}
	runtime := rpcCutoverRuntime{host: host, proxy: rpcCutoverProxy{socket: filepath.Join(t.TempDir(), "host-proxy.sock")}}
	req := worker288cRequest(t)
	req.RunID, req.NodeAddr = "288c-external", "worker.288c"
	req.TempRoot = host.caps.ScratchDir
	req.Sandboxes["sandbox.work"] = sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Image: "alpine:3", Network: "bridge"}
	req.Harnesses["harness.claude"] = harnessspec.HarnessConfig{Name: "claude"}
	req.Worker.Sandbox = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.work")})
	req.Worker.Harness = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.claude")})
	providerName := "model_provider.openai"
	req.Worker.ModelProvider = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(providerName)})
	req.ModelProviders = map[string]provider.Config{providerName: {Type: provider.TypeOpenAI, Endpoint: "https://api.openai.com/v1", APIKey: func() *string { v := (rpcCutoverProxy{}).VirtualToken(); return &v }()}}
	req.PluginResolveOpts.PluginDir = plugins
	canaryLog := rpcContainerCLICanary(t)
	task := worker288cTask(t, req, "288c-external")
	// Let the executor's own plugin startup timeout surface before the test deadline.
	runCtx, cancelRun := context.WithTimeout(t.Context(), 90*time.Second)
	runDone := make(chan struct{})
	var outcome sb.Outcome
	var runErr error
	go func() {
		defer close(runDone)
		outcome, runErr = executor.Execute(runCtx, task, runtime)
	}()
	t.Cleanup(func() {
		cancelRun()
		select {
		case <-runDone:
		case <-time.After(15 * time.Second):
			t.Error("executor did not stop after cancellation")
		}
	})
	select {
	case event, ok := <-events:
		require.True(t, ok, "wire receiver stopped before OpenSession")
		require.Equal(t, "open", event.Kind)
		require.Equal(t, mainID288c, event.ID)
	case <-runDone:
		t.Fatalf("executor exited before OpenSession: status=%s message=%q error=%v", outcome.Status, outcome.ErrorMessage, runErr)
	case <-runCtx.Done():
		t.Fatalf("waiting for OpenSession: %v", runCtx.Err())
	}
	require.NotEmpty(t, snapshotPluginExecs288c(host))
	require.NoFileExists(t, canaryLog)
	require.NotEmpty(t, rpcContainerCLICanary(t))
}

func test288cOverrides(t *testing.T) {
	for _, row := range []struct {
		name     string
		engine   bool
		launcher bool
	}{{"engine", true, false}, {"launcher", false, true}} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			_, host := context288c(t), newRecordingSandboxRPC(t)
			executor := &SofaWorkerExecutor{}
			explicit := &sandboxRPCSessionLauncher{engine: newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})}
			if row.engine {
				executor.SandboxEngine = &rpcCutoverEmbeddedEngine{}
			}
			if row.launcher {
				executor.SessionLauncher = explicit
			}
			launcher, _ := executor.resolveRunLaunchers(nil, rpcRunPreparation{}, nil)
			wrapped, ok := launcher.(*llmProxySessionLauncher)
			require.True(t, ok)
			if row.engine {
				dispatch, ok := wrapped.inner.(*DispatchSessionLauncher)
				require.True(t, ok)
				require.IsType(t, &ContainerSessionLauncher{}, dispatch.Container)
				require.Nil(t, executor.SessionLauncher)
				return
			}
			require.Same(t, explicit, wrapped.inner)
		})
	}
}

func worker288cRequest(t *testing.T) NodeExecutionRequest {
	t.Helper()
	return NodeExecutionRequest{RunID: "288c", NodeAddr: "worker.288c", Epoch: 1, RepoURL: "https://example.invalid/repo.git", BasedSource: "main", BaseSHA: strings.Repeat("a", 40), TempRoot: t.TempDir(),
		Sandboxes:      map[string]sandboxspec.SandboxConfig{"sandbox.work": {Runtime: sandboxspec.KataRuntime, Image: "alpine:3", Network: "bridge"}},
		Harnesses:      map[string]harnessspec.HarnessConfig{"harness.claude": {Name: "claude"}},
		ModelProviders: map[string]provider.Config{"model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://api.openai.com/v1"}},
		Worker:         workerspec.Config{Sandbox: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.work")}), Harness: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.claude")}), ModelProvider: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("model_provider.openai")}), Model: "gpt-test", SystemPrompt: cty.StringVal("system"), Prompt: cty.StringVal("work")}}
}

func worker288cTask(t *testing.T, req NodeExecutionRequest, id string) sb.AssignedTask {
	t.Helper()
	task := sb.AssignedTask{TaskID: id, Generation: 1, Attempt: 1, LeaseID: "lease-" + id}
	task.Spec = model.TaskSpec{TaskID: id, Executor: SofaWorkerExecutorName, Generation: 1}
	task.Spec.Payload, _ = EncodeSofaWorkerTaskPayload(NewSofaWorkerTaskPayload(task, req))
	return task
}
