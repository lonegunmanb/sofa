package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	for _, runtime := range []string{"podman", "docker", "nerdctl", "kirk", ""} {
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
			return append(sandboxruntime.SanitizeHostBaseEnv(os.Environ()), stderrHelperEnv+"=1")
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

// TestHostHarnessEnvPinsAllocatedDevices pins QC-009/QC-018 on the host launch path: the harness
// subprocess environment is the launcher's base environment with accelerator visibility replaced
// by the lease's assignment, so a host workload can never observe a GPU it was not granted.
func TestHostHarnessEnvPinsAllocatedDevices(t *testing.T) {
	t.Parallel()

	inherited := []string{
		"PATH=/usr/bin",
		"CUDA_VISIBLE_DEVICES=0,1,2,3",
		"NVIDIA_VISIBLE_DEVICES=all",
	}

	assigned, err := hostHarnessEnv(inherited, []string{"GPU-111"})
	require.NoError(t, err)
	assert.Equal(t, []string{"PATH=/usr/bin", "NVIDIA_VISIBLE_DEVICES=all", "CUDA_VISIBLE_DEVICES=GPU-111"}, assigned)

	cpuOnly, err := hostHarnessEnv(inherited, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=", "NVIDIA_VISIBLE_DEVICES=none"}, cpuOnly)

	_, err = hostHarnessEnv(inherited, []string{"GPU-111 --privileged"})
	require.Error(t, err, "a malformed grant must refuse the launch instead of degrading visibility")
}
