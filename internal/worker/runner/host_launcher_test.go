package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/sandbox"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

type recordingLauncher struct {
	calls int
	phase string
	err   error
}

func (l *recordingLauncher) Launch(_ context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	l.calls++
	l.phase = req.Phase
	return nil, l.err
}

func TestDispatchSessionLauncherRoutesHostAndContainer(t *testing.T) {
	for _, runtime := range []string{"host"} {
		host := &recordingLauncher{}
		container := &recordingLauncher{}
		d := &DispatchSessionLauncher{Host: host, Container: container}
		_, err := d.Launch(context.Background(), SessionLaunchRequest{
			Phase:   "work",
			Sandbox: sandboxspec.SandboxConfig{Runtime: runtime},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, host.calls, "host runtime must reach the host launcher")
		assert.Equal(t, 0, container.calls, "host runtime must never reach the container launcher")
	}

	for _, runtime := range []string{"podman", "docker", "nerdctl", "katacontainer", "kirk", ""} {
		host := &recordingLauncher{}
		container := &recordingLauncher{}
		d := &DispatchSessionLauncher{Host: host, Container: container}
		_, err := d.Launch(context.Background(), SessionLaunchRequest{
			Phase:   "qc",
			Sandbox: sandboxspec.SandboxConfig{Runtime: runtime},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, container.calls, "runtime %q must reach the container launcher", runtime)
		assert.Equal(t, 0, host.calls, "runtime %q must never reach the host launcher", runtime)
	}
}

func TestDispatchSessionLauncherPropagatesLauncherError(t *testing.T) {
	sentinel := errors.New("boom")
	host := &recordingLauncher{err: sentinel}
	d := &DispatchSessionLauncher{Host: host, Container: &recordingLauncher{}}
	_, err := d.Launch(context.Background(), SessionLaunchRequest{
		Phase:   "work",
		Sandbox: sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime},
	})
	require.ErrorIs(t, err, sentinel)
}

func TestDispatchSessionLauncherRejectsUnsupportedRuntime(t *testing.T) {
	d := &DispatchSessionLauncher{Host: &recordingLauncher{}, Container: &recordingLauncher{}}
	_, err := d.Launch(context.Background(), SessionLaunchRequest{
		Phase:   "work",
		Sandbox: sandboxspec.SandboxConfig{Runtime: "wasm"},
	})
	require.Error(t, err)
	assert.Equal(t, `worker runner: cannot launch work session for unsupported sandbox runtime "wasm"`, err.Error())
}

func TestDispatchSessionLauncherMissingSubLauncher(t *testing.T) {
	d := &DispatchSessionLauncher{Host: nil, Container: &recordingLauncher{}}
	_, err := d.Launch(context.Background(), SessionLaunchRequest{
		Phase:   "work",
		Sandbox: sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime},
	})
	require.Error(t, err)
	assert.Equal(t, `worker runner: no session launcher configured for sandbox runtime "host"`, err.Error())

	d = &DispatchSessionLauncher{Host: &recordingLauncher{}, Container: nil}
	_, err = d.Launch(context.Background(), SessionLaunchRequest{
		Phase:   "qc",
		Sandbox: sandboxspec.SandboxConfig{Runtime: "podman"},
	})
	require.Error(t, err)
	assert.Equal(t, `worker runner: no session launcher configured for sandbox runtime "podman"`, err.Error())
}

func TestHostSessionLauncherValidatesHarnessOptionsBeforePluginLookup(t *testing.T) {
	launcher := &HostSessionLauncher{}
	handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
		Phase:       "work",
		Harness:     harnessspec.HarnessConfig{Name: "invalidoptions", Options: cty.StringVal("not-an-object")},
		MountLayout: sandboxruntime.SessionMountLayout{HostWorkspaceDir: t.TempDir()},
		ResolveOpts: harnessinstaller.ResolveOptions{PluginDir: t.TempDir()},
	})
	if handle != nil {
		t.Cleanup(func() { _ = handle.Close() })
	}
	assert.Nil(t, handle)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "harness options must be an object or map")
}

func TestContainerSessionLauncherValidatesHarnessOptionsBeforePluginLookup(t *testing.T) {
	launcher := &ContainerSessionLauncher{}
	handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
		Phase:       "work",
		Harness:     harnessspec.HarnessConfig{Name: "invalidoptions", Options: cty.StringVal("not-an-object")},
		Platform:    harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		ResolveOpts: harnessinstaller.ResolveOptions{PluginDir: t.TempDir()},
	})
	if handle != nil {
		t.Cleanup(func() { _ = handle.Close() })
	}
	assert.Nil(t, handle)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "harness options must be an object or map")
}

func TestNormalizeHostArch(t *testing.T) {
	cases := map[string]string{
		"amd64":   "amd64",
		"arm64":   "arm64",
		"386":     "386",
		"arm":     "arm",
		"riscv64": "riscv64",
		"ppc64le": "amd64",
		"":        "amd64",
	}
	for in, want := range cases {
		assert.Equal(t, want, normalizeHostArch(in), "normalizeHostArch(%q)", in)
	}
}

func TestHostPlatformMatchesProcess(t *testing.T) {
	p, err := hostPlatform()
	require.NoError(t, err)
	assert.Equal(t, goruntime.GOOS, p.OS)
	assert.Equal(t, normalizeHostArch(goruntime.GOARCH), p.Arch)
	require.NoError(t, p.Validate())
}

const stderrHelperEnv = "SOFA_TEST_STDERR_HELPER"

// TestMain lets the test binary double as a harness plugin executable: when the helper env var is
// set the process writes a stderr marker and exits before the go-plugin handshake completes.
func TestMain(m *testing.M) {
	if os.Getenv(stderrHelperEnv) == "1" {
		fmt.Fprintln(os.Stderr, "plugin-stderr-marker")
		os.Exit(1)
	}
	// Tier-1 nodes run in container mode with dummy harness blocks that have no installed plugin
	// bundle, so the node container's harness directory preparation is stubbed to a temp dir.
	originalPrepare := prepareNodeHarnessDir
	harnessRoot, err := os.MkdirTemp("", "sofa-node-harness-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create node harness root:", err)
		os.Exit(1)
	}
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		dir := filepath.Join(harnessRoot, cfg.Name)
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return "", mkErr
		}
		return dir, nil
	}
	code := m.Run()
	prepareNodeHarnessDir = originalPrepare
	_ = os.RemoveAll(harnessRoot)
	os.Exit(code)
}

// syncBuffer is a mutex-protected buffer safe for go-plugin's stderr reader goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// copyTestExecutable copies the running test binary so it can be launched as a plugin process.
func copyTestExecutable(t *testing.T, dest string) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	raw, err := os.ReadFile(self)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dest, raw, 0o755))
	require.NoError(t, os.Chmod(dest, 0o755))
}

func TestHostSessionLauncherForwardsPluginStderrAndLogger(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "stderrhelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	stderrBuf := &syncBuffer{}
	logBuf := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Name: "plugin-log-test", Output: logBuf, Level: hclog.Trace})

	launcher := &HostSessionLauncher{
		BaseEnv: func() []string {
			return append(sandbox.SanitizeSofaHostBaseEnv(os.Environ()), stderrHelperEnv+"=1")
		},
		StartTimeout: 20 * time.Second,
	}
	handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
		Phase:        "work",
		Harness:      harnessspec.HarnessConfig{Name: harnessName},
		MountLayout:  sandboxruntime.SessionMountLayout{HostWorkspaceDir: t.TempDir()},
		ResolveOpts:  harnessinstaller.ResolveOptions{PluginDir: pluginDir},
		PluginLogger: logger,
		PluginStderr: stderrBuf,
	})
	if handle != nil {
		_ = handle.Close()
	}
	require.Error(t, err, "the helper exits before the handshake, so Launch must fail")
	assert.Contains(t, stderrBuf.String(), "plugin-stderr-marker",
		"plugin subprocess stderr must be forwarded to SessionLaunchRequest.PluginStderr")
	assert.NotEmpty(t, logBuf.String(),
		"SessionLaunchRequest.PluginLogger must receive go-plugin diagnostics")
}

func TestContainerSessionLauncherForwardsPluginStderrAndLogger(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "containerhelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	stderrBuf := &syncBuffer{}
	logBuf := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Name: "container-plugin-log-test", Output: logBuf, Level: hclog.Trace})

	// Narrow opener seam: it observes the exact OpenerOptions the launcher hands to the runtime
	// boundary, then aborts before any container runtime is touched.
	var observed harnessruntime.OpenerOptions
	calls := 0
	prev := newContainerOpener
	newContainerOpener = func(_ sandboxruntime.SessionMountLayout, opts harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
		calls++
		observed = opts
		return nil, errors.New("opener seam: stop before starting the container")
	}
	t.Cleanup(func() { newContainerOpener = prev })

	launcher := &ContainerSessionLauncher{
		Installer:    harnessinstaller.NewInstaller(),
		StartTimeout: 5 * time.Second,
	}
	handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
		Phase:   "work",
		Harness: harnessspec.HarnessConfig{Name: harnessName},
		Platform: harnessinstaller.Platform{
			OS:   goruntime.GOOS,
			Arch: normalizeHostArch(goruntime.GOARCH),
		},
		ResolveOpts: harnessinstaller.ResolveOptions{
			PluginDir:   pluginDir,
			UserHomeDir: t.TempDir(),
			WorkingDir:  t.TempDir(),
		},
		PluginLogger: logger,
		PluginStderr: stderrBuf,
	})
	if handle != nil {
		t.Cleanup(func() { _ = handle.Close() })
	}
	assert.Nil(t, handle)
	require.Error(t, err, "the seam aborts the launch")
	require.Equal(t, 1, calls, "the launcher must reach the runtime opener exactly once")

	require.NotNil(t, observed.SyncStderr,
		"ContainerSessionLauncher must forward SessionLaunchRequest.PluginStderr to OpenerOptions.SyncStderr")
	assert.Same(t, stderrBuf, observed.SyncStderr,
		"the launcher must forward the caller's writer unchanged, not a discard sink")
	require.NotNil(t, observed.Logger,
		"ContainerSessionLauncher must forward SessionLaunchRequest.PluginLogger to OpenerOptions.Logger")
	assert.Same(t, logger, observed.Logger)
}

// TestContainerSessionLauncherExecsIntoSharedNodeContainer pins the slice-057 launcher contract: a
// session that carries a node container target execs the role-scoped entrypoint into the already
// running container and never starts a per-session container of its own.
func TestContainerSessionLauncherExecsIntoSharedNodeContainer(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "containerhelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	stderrBuf := &syncBuffer{}
	logBuf := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Name: "exec-launch-test", Output: logBuf, Level: hclog.Trace})

	var observed harnessruntime.ExecRunnerSpec
	var observedOpts harnessruntime.OpenerOptions
	execCalls, containerCalls := 0, 0
	prevExec := newExecContainerOpener
	newExecContainerOpener = func(spec harnessruntime.ExecRunnerSpec, opts harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
		execCalls++
		observed, observedOpts = spec, opts
		return nil, errors.New("exec opener seam: stop before touching the node container")
	}
	t.Cleanup(func() { newExecContainerOpener = prevExec })
	prevOpener := newContainerOpener
	newContainerOpener = func(sandboxruntime.SessionMountLayout, harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
		containerCalls++
		return nil, errors.New("a node container session must never start a per-session container")
	}
	t.Cleanup(func() { newContainerOpener = prevOpener })

	launcher := &ContainerSessionLauncher{
		Installer:    harnessinstaller.NewInstaller(),
		StartTimeout: 5 * time.Second,
	}
	handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
		Phase:   "qc-rework",
		Harness: harnessspec.HarnessConfig{Name: harnessName},
		Platform: harnessinstaller.Platform{
			OS:   goruntime.GOOS,
			Arch: normalizeHostArch(goruntime.GOARCH),
		},
		ResolveOpts: harnessinstaller.ResolveOptions{
			PluginDir:   pluginDir,
			UserHomeDir: t.TempDir(),
			WorkingDir:  t.TempDir(),
		},
		PluginLogger: logger,
		PluginStderr: stderrBuf,
		NodeContainer: &NodeContainerTarget{
			ContainerName:   "sofa-node-0123456789ab",
			HostOS:          "linux",
			RuntimeBin:      "podman",
			PluginSocketDir: "/tmp/sofa-exec-root/plugin-sock",
			HostPluginPort:  0,
		},
	})
	if handle != nil {
		t.Cleanup(func() { _ = handle.Close() })
	}
	assert.Nil(t, handle)
	require.Error(t, err, "the exec seam aborts the launch")
	require.Equal(t, 1, execCalls, "the launcher must reach the exec opener exactly once")
	assert.Zero(t, containerCalls, "a node container session must not start a per-session container")

	assert.Equal(t, "podman", observed.RuntimeBin)
	assert.Equal(t, "sofa-node-0123456789ab", observed.ContainerName)
	assert.Equal(t, "linux", observed.HostOS)
	assert.Equal(t, "/tmp/sofa-exec-root/plugin-sock", observed.PluginSocketDir)
	assert.Empty(t, observed.WorkingDir, "the shared container already runs in the workspace root")
	assert.Contains(t, observed.Entrypoint, "/.sofa/harness/qc/",
		"a qc phase must exec the qc role entrypoint so the read-only role tree is used")
	assert.Same(t, stderrBuf, observedOpts.SyncStderr)
	assert.Same(t, logger, observedOpts.Logger)
	assert.Equal(t, 5*time.Second, observedOpts.StartTimeout)
}

// TestHostSessionLauncherIsolatesCUDADevices pins slice 065's host-runtime GPU isolation: the
// plugin subprocess env handed to the host opener carries exactly one CUDA_VISIBLE_DEVICES entry
// derived from the lease, and an empty value when the lease has no NVIDIA GPU.
func TestHostSessionLauncherIsolatesCUDADevices(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "gpuhelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	tests := []struct {
		name        string
		devices     []sandboxspec.AllocatedDevice
		wantVisible string
	}{
		{
			name:        "allocated gpu",
			devices:     []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "2"}},
			wantVisible: "2",
		},
		{
			name:        "two allocated gpus",
			devices:     []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0"}, {Vendor: "nvidia", Type: "gpu", ID: "1"}},
			wantVisible: "0,1",
		},
		{
			name:        "no allocation",
			devices:     nil,
			wantVisible: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var observedEnv []string
			calls := 0
			prev := newHostSubprocessOpener
			newHostSubprocessOpener = func(_ string, _ string, baseEnv []string, _ harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
				calls++
				observedEnv = baseEnv
				return nil, errors.New("host opener seam: stop before starting the plugin")
			}
			t.Cleanup(func() { newHostSubprocessOpener = prev })

			inherited := []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=0,1,2,3", "HOME=/root"}
			launcher := &HostSessionLauncher{
				BaseEnv:      func() []string { return slices.Clone(inherited) },
				StartTimeout: 5 * time.Second,
			}
			handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
				Phase:   "work",
				Harness: harnessspec.HarnessConfig{Name: harnessName},
				MountLayout: sandboxruntime.SessionMountLayout{
					HostWorkspaceDir: t.TempDir(),
					AllocatedDevices: tc.devices,
				},
				ResolveOpts: harnessinstaller.ResolveOptions{
					PluginDir:   pluginDir,
					UserHomeDir: t.TempDir(),
					WorkingDir:  t.TempDir(),
				},
			})
			if handle != nil {
				t.Cleanup(func() { _ = handle.Close() })
			}
			assert.Nil(t, handle)
			require.Error(t, err, "the seam aborts the launch")
			require.Equal(t, 1, calls, "the launcher must reach the host opener exactly once")

			if goruntime.GOOS != "linux" {
				assert.Equal(t, inherited, observedEnv, "non-Linux hosts keep their environment untouched")
				return
			}
			assert.Equal(t, 1, countHostEnvKey(observedEnv, "CUDA_VISIBLE_DEVICES"),
				"the inherited value must be replaced, never duplicated")
			assert.Equal(t, tc.wantVisible, hostEnvValue(observedEnv, "CUDA_VISIBLE_DEVICES"))
			assert.Equal(t, "/usr/bin", hostEnvValue(observedEnv, "PATH"), "unrelated env entries must survive")
			assert.Equal(t, "/root", hostEnvValue(observedEnv, "HOME"))
		})
	}
}

func countHostEnvKey(env []string, key string) int {
	count := 0
	for _, entry := range env {
		if name, _, _ := strings.Cut(entry, "="); strings.EqualFold(name, key) {
			count++
		}
	}
	return count
}

func hostEnvValue(env []string, key string) string {
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

// TestContainerSessionLauncherRoutesExpertRolePorts pins slice 155's end-to-end role routing: an
// expert phase must exec the expert entrypoint with the expert container listener port and the host
// port published for it, so expert1/expert2 never reuse the work/qc port 19500.
func TestContainerSessionLauncherRoutesExpertRolePorts(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "expertrolehelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	target := &NodeContainerTarget{
		ContainerName:        "sofa-node-0123456789ab",
		HostOS:               "darwin",
		RuntimeBin:           "podman",
		HostPluginPort:       49152,
		ExtraHostPluginPorts: map[int]int{19501: 49161, 19502: 49162},
	}
	for _, tc := range []struct {
		phase         string
		wantEntry     string
		wantContainer int
		wantHost      int
	}{
		{phase: "expert1", wantEntry: "/.sofa/harness/expert1/", wantContainer: 19501, wantHost: 49161},
		{phase: "expert2", wantEntry: "/.sofa/harness/expert2/", wantContainer: 19502, wantHost: 49162},
		{phase: "qc-rework", wantEntry: "/.sofa/harness/qc/", wantContainer: sandboxruntime.ContainerPluginPort, wantHost: 49152},
	} {
		tc := tc
		t.Run(tc.phase, func(t *testing.T) {
			var observed harnessruntime.ExecRunnerSpec
			execCalls := 0
			prevExec := newExecContainerOpener
			newExecContainerOpener = func(spec harnessruntime.ExecRunnerSpec, _ harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
				execCalls++
				observed = spec
				return nil, errors.New("exec opener seam: stop before touching the node container")
			}
			t.Cleanup(func() { newExecContainerOpener = prevExec })

			prevOpener := newContainerOpener
			newContainerOpener = func(sandboxruntime.SessionMountLayout, harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
				return nil, errors.New("a node container session must never start a per-session container")
			}
			t.Cleanup(func() { newContainerOpener = prevOpener })

			launcher := &ContainerSessionLauncher{Installer: harnessinstaller.NewInstaller(), StartTimeout: 5 * time.Second}
			handle, err := launcher.Launch(context.Background(), SessionLaunchRequest{
				Phase:   tc.phase,
				Harness: harnessspec.HarnessConfig{Name: harnessName},
				Platform: harnessinstaller.Platform{
					OS:   goruntime.GOOS,
					Arch: normalizeHostArch(goruntime.GOARCH),
				},
				ResolveOpts: harnessinstaller.ResolveOptions{
					PluginDir:   pluginDir,
					UserHomeDir: t.TempDir(),
					WorkingDir:  t.TempDir(),
				},
				NodeContainer: target,
			})
			if handle != nil {
				t.Cleanup(func() { _ = handle.Close() })
			}
			assert.Nil(t, handle)
			require.Error(t, err)
			require.Equal(t, 1, execCalls)
			assert.Contains(t, observed.Entrypoint, tc.wantEntry)
			assert.Equal(t, tc.wantContainer, observed.ContainerPluginPort)
			assert.Equal(t, tc.wantHost, observed.HostPluginPort)
		})
	}
}
