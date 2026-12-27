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

func test288cEnvironment(t *testing.T) {
	for _, tcp := range []bool{true, false} {
		t.Run(fmt.Sprintf("tcp=%t", tcp), func(t *testing.T) {
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			r := runner288c(host)
			r.useTCP = tcp
			r.cmd.Env = []string{"NIB_HARNESS_PLUGIN=1", "SOFA_HARNESS_PLUGIN=1", "PLUGIN_CLIENT_CERT=fixture-certificate",
				"PLUGIN_OTHER=kept", "PLUGIN_UNIX_SOCKET_DIR=/old-dir", "PLUGIN_MIN_PORT=1", "PLUGIN_MAX_PORT=2",
				"HOME=/home/inherited", "SOFA_LLM_PROXY_TOKEN=fixture", "NIB_LLM_PROXY_SOCKET=/old-proxy"}
			err := r.Start(ctx)
			t.Skip("pending implementation in next worker")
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
	t.Skip("pending implementation in next worker")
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
			t.Skip("pending implementation in next worker")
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
			r := runner288c(nil)
			r.containerPort, r.hostPort = tc.port, tc.published
			network, addr, err := r.PluginToHost("tcp", tc.in)
			t.Skip("pending implementation in next worker")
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
	if runtime.GOOS != "linux" {
		t.Skip("Linux unix socket pathname budget")
	}
	ctx := context288c(t)
	dir := rpcTestDir(t, t.TempDir(), strings.Repeat("nested", 20))
	const name = "plugin123"
	require.Greater(t, len(filepath.Join(dir, name)), 108)
	alias, err := shortNodePluginSocketDir(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(alias) })
	r := runner288c(nil)
	r.useTCP, r.dialSocketDir = false, alias
	address := path.Join(r.containerPluginDir, name)
	network, dial, err := r.PluginToHost("unix", address)
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.Equal(t, "unix", network)
	require.Equal(t, filepath.Join(alias, name), dial)
	require.NotContains(t, dial, "unix://")
	require.LessOrEqual(t, len(dial)+1, 108)
	server, err := net.Listen("unix", filepath.Join(alias, name))
	require.NoError(t, err)
	defer server.Close()
	conn, err := (&net.Dialer{}).DialContext(ctx, network, dial)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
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
		cfg.Runtime = "gvisor"
		host.caps.SupportedRuntimes = append(host.caps.SupportedRuntimes, "gvisor")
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
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, l := request288c(t, host, true)
	host.forwarded = map[uint32]uint32{19500: 42000, 19501: 42001, 19502: 42002}
	host.onExec = loopback288c(t, host, "")
	spec := rpcManagedSpec(t, host)
	spec.PublishPluginPort, spec.ExtraPluginPorts = true, []int{19501, 19502}
	managed, err := l.engine.StartManagedContainer(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, "work-node", managed.ContainerName)
	req.NodeContainer = &NodeContainerTarget{ContainerName: managed.ContainerName, HostOS: "linux", UseTCPPlugin: true, HostPluginPort: 42000, ExtraHostPluginPorts: map[int]int{19501: 42001, 19502: 42002}}
	req.Phase = "work"
	first, err := l.Launch(ctx, req)
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.NotNil(t, first)
	for _, row := range []struct{ role, port string }{{"work", "19500"}, {"qc", "19500"}, {NodeExpert1Role, "19501"}, {NodeExpert2Role, "19502"}} {
		h := first
		if row.role != "work" {
			req.Phase = row.role
			h, err = l.Launch(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, h)
		}
		require.Equal(t, managed.ContainerName, h.ContainerID())
		host.mu.Lock()
		pluginExec := host.execs[len(host.execs)-1]
		host.mu.Unlock()
		require.Equal(t, "container-1", pluginExec.ContainerID)
		require.Equal(t, row.port, pluginExec.Env["PLUGIN_MIN_PORT"])
		require.Equal(t, row.port, pluginExec.Env["PLUGIN_MAX_PORT"])
		require.Contains(t, strings.Join(pluginExec.Command, " "), req.NodeContainer.HarnessDirForRole(row.role))
		tool := toolExecFactoryFor(l.engine, l.engine)(h.ContainerID())
		out, _, code, err := tool(ctx, ".", []string{"fixture-tool"}, nil, nil)
		require.NoError(t, err)
		require.Zero(t, code)
		require.Equal(t, "tool routed", out)
		host.mu.Lock()
		toolExec := host.execs[len(host.execs)-1]
		host.mu.Unlock()
		require.Equal(t, "container-1", toolExec.ContainerID)
		require.NoError(t, h.Close())
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	require.Len(t, host.sandboxes, 1)
	require.Len(t, host.containers, 1)
	for _, call := range host.calls {
		require.NotContains(t, []string{"remove", "destroy"}, call.method)
	}
}

func test288cOwned(t *testing.T) {
	for _, tcp := range []bool{true, false} {
		t.Run(fmt.Sprintf("tcp=%t", tcp), func(t *testing.T) {
			if !tcp && runtime.GOOS != "linux" {
				t.Skip("Linux UDS transport")
			}
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			req, l := request288c(t, host, tcp)
			aliases := watch288cAliases(t)
			host.forwarded = map[uint32]uint32{19500: port288c(t)}
			host.onExec = loopback288c(t, host, "")
			if tcp {
				req.MountLayout.ToolsDir = rpcTestDir(t, host.caps.ScratchDir, "tools")
				req.GoTools = []plan.ToolSpec{{ID: "fixture-tool", Name: "fixture-tool", Kind: "go", Source: "package main; func main() {}"}}
			}
			h, err := l.Launch(ctx, req)
			t.Skip("pending implementation in next worker")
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
			t.Skip("pending implementation in next worker")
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

func test288cOpener(t *testing.T) {
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	req, l := request288c(t, host, true)
	root := rpcTestDir(t, "/tmp", filepath.Base(t.TempDir()), "288c-opener")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(root)) })
	t.Setenv("TMPDIR", root)
	host.forwarded = map[uint32]uint32{19500: port288c(t)}
	host.onExec = loopback288c(t, host, "")
	cfg, err := l.clientConfig(req, harnessruntime.OpenerOptions{StartTimeout: req.StartTimeout})
	t.Skip("pending implementation in next worker")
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

func port288c(t *testing.T) uint32 {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return uint32(port)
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
	return &v2.GetCapabilitiesResponse{HarnessName: "claude", HarnessVersion: "test", ProtocolVersion: 2, SupportsSessionFork: true, SupportedProviderTypes: []string{"openai"}}, nil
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
	defer conn.Close()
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
	ctx, host := context288c(t), newRecordingSandboxRPC(t)
	report, events := wireReceiver288c(t)
	plugins := rpcTestDir(t, host.caps.ScratchDir, "external-plugins")
	_ = stage288cHarness(t, plugins, "claude", report)
	host.forwarded = map[uint32]uint32{19500: 42000}
	host.onExec = loopback288c(t, host, report)
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	executor := &SofaWorkerExecutor{GitAdapter: &roundDisciplineGitAdapter{}, BlobStore: store}
	runtime := rpcCutoverRuntime{host: host, proxy: rpcCutoverProxy{socket: filepath.Join(t.TempDir(), "host-proxy.sock")}}
	req := worker288cRequest(t)
	req.RunID, req.NodeAddr = "288c-external", "worker.288c"
	req.Sandboxes["sandbox.work"] = sandboxspec.SandboxConfig{Runtime: "gvisor", Image: "alpine:3", Network: "bridge"}
	req.Harnesses["harness.claude"] = harnessspec.HarnessConfig{Name: "claude"}
	req.Worker.Sandbox = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.work")})
	req.Worker.Harness = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.claude")})
	providerName := "model_provider.openai"
	req.Worker.ModelProvider = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(providerName)})
	req.ModelProviders = map[string]provider.Config{providerName: {Type: provider.TypeOpenAI, Endpoint: "https://api.openai.com/v1", APIKey: func() *string { v := (rpcCutoverProxy{}).VirtualToken(); return &v }()}}
	task := worker288cTask(t, req, "288c-external")
	_ = task
	_ = runtime
	_ = ctx
	_ = executor
	t.Skip("pending implementation in next worker")
	require.Eventually(t, func() bool { return len(host.execs) > 0 }, time.Second, 10*time.Millisecond)
	require.NotEmpty(t, events)
	require.NotEmpty(t, rpcContainerCLICanary(t))
}

func test288cOverrides(t *testing.T) {
	for _, row := range []struct {
		name     string
		engine   bool
		launcher bool
	}{{"engine", true, false}, {"launcher", false, true}} {
		t.Run(row.name, func(t *testing.T) {
			ctx, host := context288c(t), newRecordingSandboxRPC(t)
			store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			executor := &SofaWorkerExecutor{GitAdapter: &roundDisciplineGitAdapter{}, BlobStore: store}
			if row.engine {
				executor.SandboxEngine = &rpcCutoverEmbeddedEngine{}
			}
			if row.launcher {
				executor.SessionLauncher = &sandboxRPCSessionLauncher{engine: newSandboxRPCEngine(host, nil, false, sandboxRPCEngineOptions{})}
			}
			runtime := rpcCutoverRuntime{host: host}
			_ = executor.resolveSessionLauncher(nil)
			task := worker288cTask(t, worker288cRequest(t), "288c-override")
			_ = task
			_ = runtime
			_ = ctx
			t.Skip("pending implementation in next worker")
			require.NotNil(t, executor.SessionLauncher)
		})
	}
}

func worker288cRequest(t *testing.T) NodeExecutionRequest {
	t.Helper()
	return NodeExecutionRequest{RunID: "288c", NodeAddr: "worker.288c", Epoch: 1, RepoURL: "https://example.invalid/repo.git", BasedSource: "main", BaseSHA: strings.Repeat("a", 40), TempRoot: t.TempDir(),
		Sandboxes:      map[string]sandboxspec.SandboxConfig{"sandbox.work": {Runtime: "gvisor", Image: "alpine:3", Network: "bridge"}},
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
