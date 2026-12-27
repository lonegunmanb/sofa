package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nestingToggleRunner is a recorded CommandRunner whose failure injection can be flipped between
// assertions so cleanup retry behaviour is observable.
type nestingToggleRunner struct {
	mu       sync.Mutex
	recorded [][]string

	probeExit     int
	probeStderr   string
	probeDelay    time.Duration
	probeHonorCtx bool
	probeCalls    int

	failMainRm    bool
	failSidecarRm bool
	failVolumeRm  bool
}

func (r *nestingToggleRunner) Run(ctx context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
	r.mu.Lock()
	r.recorded = append(r.recorded, append([]string(nil), args...))
	failMain, failSidecar, failVolume := r.failMainRm, r.failSidecarRm, r.failVolumeRm
	probeExit, probeStderr, probeDelay := r.probeExit, r.probeStderr, r.probeDelay
	probeHonorCtx := r.probeHonorCtx
	if len(args) > 0 && args[0] == "exec" && args[len(args)-1] == "info" {
		r.probeCalls++
	}
	r.mu.Unlock()

	switch {
	case len(args) >= 2 && args[0] == "volume" && args[1] == "create":
		return "", "", 0, nil
	case len(args) >= 2 && args[0] == "volume" && args[1] == "rm":
		if failVolume {
			return "", "Error: volume is in use", 125, errors.New("exit status 125")
		}
		return "", "", 0, nil
	case len(args) > 0 && args[0] == "rm":
		name := args[len(args)-1]
		switch {
		case strings.HasPrefix(name, "sofa-sc-"):
			if failSidecar {
				return "", "Error: container is in use", 125, errors.New("exit status 125")
			}
		case failMain:
			return "", "Error: container is in use", 125, errors.New("exit status 125")
		}
		return "", "", 0, nil
	case len(args) > 0 && args[0] == "exec":
		if probeDelay > 0 {
			if probeHonorCtx {
				timer := time.NewTimer(probeDelay)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return "", "probe canceled", -1, ctx.Err()
				case <-timer.C:
				}
			} else {
				// Deliberately ignores ctx to model a command that outlives its deadline.
				time.Sleep(probeDelay)
			}
			return "ok", "", 0, nil
		}
		if probeExit != 0 {
			return "", probeStderr, probeExit, nil
		}
		return "ok", "", 0, nil
	default:
		return "", "", 0, nil
	}
}

func (r *nestingToggleRunner) setFailures(main, sidecar, volume bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failMainRm, r.failSidecarRm, r.failVolumeRm = main, sidecar, volume
}

func (r *nestingToggleRunner) calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.recorded)
}

func (r *nestingToggleRunner) callsSince(from int) [][]string {
	return r.calls()[from:]
}

// TestStartDetachedBoundsProbeByStartupDeadline guards QC-001: a wedged readiness command must not
// outlive startup_timeout, and the primary container must never start after the deadline.
func TestStartDetachedBoundsProbeByStartupDeadline(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.StartupTimeout = "300ms"
	layout := nestingLayout(cfg, ws, "sofa-qc-deadline")

	runner := &nestingToggleRunner{probeDelay: 5 * time.Second, probeHonorCtx: true}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	start := time.Now()
	_, err := engine.StartDetached(context.Background(), layout)
	elapsed := time.Since(start)

	require.Error(t, err, "a probe that never reports ready must fail the start")
	assert.Contains(t, err.Error(), "did not become ready")
	assert.Less(t, elapsed, 3*time.Second,
		"readiness probing must be bounded by startup_timeout instead of the wedged command")
	assert.False(t, slices.ContainsFunc(runner.calls(), func(args []string) bool {
		return len(args) > 0 && args[0] == "run" && slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--network=container:")
		})
	}), "the primary container must never start after the readiness deadline")
}

// TestStartDetachedRejectsLateProbeSuccess guards QC-001: a probe that reports ready only after
// startup_timeout elapsed must not be accepted.
func TestStartDetachedRejectsLateProbeSuccess(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.StartupTimeout = "150ms"
	layout := nestingLayout(cfg, ws, "sofa-qc-late")

	runner := &nestingToggleRunner{probeDelay: 400 * time.Millisecond}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	_, err := engine.StartDetached(context.Background(), layout)
	require.Error(t, err, "a success observed after the deadline must be rejected")
	assert.Contains(t, err.Error(), "did not become ready")
}

// TestRunGatekeeperIgnoresWorkImageStore guards QC-002: gatekeepers must never inherit the Work
// image store, even when the caller forwards one.
func TestRunGatekeeperIgnoresWorkImageStore(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	runner := &nestingToggleRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	failure, err := engine.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:              cfg,
		HostWorkspaceDir:     ws,
		HostOS:               "linux",
		NestingStorageVolume: "sofa-store-work",
	}, []workerspec.GatekeeperConfig{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "true"},
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.Nil(t, failure)

	var sidecarArgs []string
	for _, args := range runner.calls() {
		if len(args) > 0 && args[0] == "run" && slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--name") || a == "-d"
		}) && !slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--network=container:")
		}) {
			sidecarArgs = args
			break
		}
	}
	require.NotEmpty(t, sidecarArgs, "the gatekeeper must start a sidecar")

	for _, mount := range collectFlagValues(sidecarArgs, "-v") {
		assert.False(t, strings.Contains(mount, "sofa-store-work"),
			"a gatekeeper sidecar must never mount the Work image store: %q", mount)
	}
	assert.NotContains(t, sidecarArgs, "/var/lib/containers",
		"a gatekeeper sidecar must use a fresh anonymous image store")
}

// TestRemoveContainerRetainsOwnershipAcrossFailedCleanup guards QC-003: a partial cleanup failure
// must keep the sidecar/volume mapping so a later call can retry the orphaned resources.
func TestRemoveContainerRetainsOwnershipAcrossFailedCleanup(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, ws, "sofa-qc-retry")
	runner := &nestingToggleRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	name, err := engine.StartDetached(context.Background(), layout)
	require.NoError(t, err)

	runner.setFailures(false, true, true)
	err = engine.RemoveContainer(context.Background(), name)
	require.Error(t, err, "a failed cleanup must surface its error")
	assert.Contains(t, err.Error(), "sofa-sc-", "the failed sidecar removal must be reported")

	// Second attempt succeeds: ownership was retained, so the sidecar and volumes are retried.
	runner.setFailures(false, false, false)
	retryStart := len(runner.calls())
	require.NoError(t, engine.RemoveContainer(context.Background(), name))

	retried := runner.callsSince(retryStart)
	require.Len(t, retried, 3, "the retry must remove the main container, sidecar, and volumes: %v", retried)
	assert.Equal(t, name, retried[0][len(retried[0])-1], "main container first: %v", retried[0])
	assert.True(t, strings.HasPrefix(retried[1][len(retried[1])-1], "sofa-sc-"), "then the sidecar: %v", retried[1])
	assert.Equal(t, "volume", retried[2][0], "temporary volumes last: %v", retried[2])

	// Ownership is released only after every owned resource is confirmed removed.
	finalStart := len(runner.calls())
	require.NoError(t, engine.RemoveContainer(context.Background(), name))
	assert.Len(t, runner.callsSince(finalStart), 1, "a settled container must only be removed once more")
}

// TestStartDetachedRollbackReportsCleanupFailure guards QC-004: a failed start must not hide
// rollback failures, and the orphaned resources must remain retryable.
func TestStartDetachedRollbackReportsCleanupFailure(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.StartupTimeout = "200ms"
	layout := nestingLayout(cfg, ws, "sofa-qc-rollback")
	runner := &nestingToggleRunner{probeExit: 125, probeStderr: "engine socket absent"}
	runner.setFailures(true, true, true)
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	_, err := engine.StartDetached(context.Background(), layout)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not become ready", "the readiness failure must be reported")
	assert.Contains(t, err.Error(), "remove", "the rollback failure must be reported too")

	// The orphaned resources stay retryable through the public removal API.
	runner.setFailures(false, false, false)
	require.NoError(t, engine.RemoveContainer(context.Background(), layout.ContainerName))
}

// TestRunGatekeepersReportsCleanupFailure guards QC-004: a successful gatekeeper whose container,
// sidecar, and volumes cannot be destroyed must not be reported as an unqualified success.
func TestRunGatekeepersReportsCleanupFailure(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	runner := &nestingToggleRunner{}
	runner.setFailures(true, true, true)
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	_, err := engine.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:          cfg,
		HostWorkspaceDir: ws,
		HostOS:           "linux",
	}, []workerspec.GatekeeperConfig{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "true"},
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.Error(t, err, "leaked gatekeeper resources must be reported as an error")
	assert.Contains(t, err.Error(), "clean up")
}

// TestDockerSidecarNeverInterpretsMirror guards QC-005: shell metacharacters in the mirror URL must
// never reach the sidecar script body.
func TestDockerSidecarNeverInterpretsMirror(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)

	t.Run("metacharacter mirror is rejected", func(t *testing.T) {
		t.Parallel()
		cfg := nestingSandboxConfig("docker", "docker")
		cfg.ContainerNesting.RegistryMirror = "https://mirror.example.com/ns;$(id)`whoami`"
		layout := nestingLayout(cfg, ws, "sofa-qc-docker-mirror")

		_, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
		require.Error(t, err, "a mirror that would need shell quoting must be rejected")
	})

	t.Run("valid mirror is passed as a quoted positional argument", func(t *testing.T) {
		t.Parallel()
		const mirror = "https://mirror-1.example.com:8443/ns"
		cfg := nestingSandboxConfig("docker", "docker")
		cfg.ContainerNesting.RegistryMirror = mirror
		layout := nestingLayout(cfg, ws, "sofa-qc-docker-mirror-ok")

		args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
		require.NoError(t, err)

		script := args[len(args)-3]
		assert.NotContains(t, script, "mirror-1.example.com",
			"the mirror URL must never be interpolated into script source")
		assert.Contains(t, script, `--registry-mirror="$1"`)
		assert.Equal(t, mirror, args[len(args)-1])
	})
}

// TestRemoveContainerDestroysAnonymousVolumes guards QC-008: container removal must destroy
// sidecar-owned anonymous volumes instead of leaving disposable image stores behind.
func TestRemoveContainerDestroysAnonymousVolumes(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, ws, "sofa-qc-anon")
	runner := &nestingToggleRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	name, err := engine.StartDetached(context.Background(), layout)
	require.NoError(t, err)
	start := len(runner.calls())
	require.NoError(t, engine.RemoveContainer(context.Background(), name))

	removals := runner.callsSince(start)
	require.Len(t, removals, 3)
	for _, args := range removals[:2] {
		assert.Contains(t, args, "-v", "container removal must also remove anonymous volumes: %v", args)
		assert.Equal(t, "rm", args[0])
	}
	assert.Equal(t, []string{"volume", "rm", "-f"}, removals[2][:3])
}

// TestStartDetachedIgnoresAbsentResources guards QC-003: re-running teardown against resources that
// are already gone must stay idempotent.
func TestStartDetachedIgnoresAbsentResources(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, ws, "sofa-qc-absent")
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		RuntimeBin: "podman",
		Runner: &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if len(args) > 0 && (args[0] == "rm" || (len(args) > 1 && args[1] == "rm")) {
				return "", "Error: no such container: tofu", 125, fmt.Errorf("exit status 125")
			}
			return "ok", "", 0, nil
		}},
	})

	name, err := engine.StartDetached(context.Background(), layout)
	require.NoError(t, err)
	assert.NoError(t, engine.RemoveContainer(context.Background(), name),
		"already-absent resources must not fail teardown")
}

// TestBuildSidecarRunArgsPodmanMirrorIsRegistryLocation guards QC-006: the nested engine rejects
// URI schemes in registry mirror locations.
func TestBuildSidecarRunArgsPodmanMirrorIsRegistryLocation(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.RegistryMirror = "https://mirror.example.com:8443/ns"
	layout := nestingLayout(cfg, ws, "sofa-qc-mirror")

	args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)

	payload := args[len(args)-1]
	assert.Contains(t, payload, `location = "mirror.example.com:8443/ns"`,
		"the mirror must be rendered as host[:port][/namespace]")
	assert.NotContains(t, payload, "https://", "registry locations must not carry URI schemes")

	script := args[len(args)-3]
	assert.NotContains(t, script, "mirror.example.com")
	assert.Contains(t, script, `"$1"`)
}

// TestParseRegistryMirror covers the URL-to-registry-location translation required by the nested
// engine (QC-006) including the insecure-HTTP option and rejection of unsupported components.
func TestParseRegistryMirror(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		mirror     string
		location   string
		insecure   bool
		expectsErr bool
	}{
		{name: "empty", mirror: "  ", location: ""},
		{name: "https host", mirror: "https://mirror.example.com", location: "mirror.example.com"},
		{name: "https port and namespace", mirror: "https://mirror.example.com:8443/ns/sub", location: "mirror.example.com:8443/ns/sub"},
		{name: "trailing slash is trimmed", mirror: "https://mirror.example.com/ns/", location: "mirror.example.com/ns"},
		{name: "http is insecure", mirror: "http://mirror.example.com:5000", location: "mirror.example.com:5000", insecure: true},
		{name: "credentials rejected", mirror: "https://user:secret@mirror.example.com", expectsErr: true},
		{name: "query rejected", mirror: "https://mirror.example.com?ns=x", expectsErr: true},
		{name: "fragment rejected", mirror: "https://mirror.example.com#frag", expectsErr: true},
		{name: "metacharacters rejected", mirror: "https://mirror.example.com/a;b", expectsErr: true},
		{name: "dollar rejected", mirror: "https://mirror.example.com/$(id)", expectsErr: true},
		{name: "whitespace rejected", mirror: "https://mirror.example.com/a b", expectsErr: true},
		{name: "unsupported scheme rejected", mirror: "ftp://mirror.example.com", expectsErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			location, insecure, err := runtime.ParseRegistryMirror(tc.mirror)
			if tc.expectsErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.location, location)
			assert.Equal(t, tc.insecure, insecure)
		})
	}
}

// TestDockerSidecarScriptInitializesRootlessEnvironment guards QC-007: overriding the image
// entrypoint must not skip HOME/rootless-runtime initialization, must stay Unix-socket only, and
// must fail with an actionable message when the image provides no daemon launcher.
func TestDockerSidecarScriptInitializesRootlessEnvironment(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("docker", "docker")
	layout := nestingLayout(cfg, ws, "sofa-qc-docker-rootless")

	args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)

	script := args[len(args)-3]
	assert.Contains(t, script, `export HOME="${NIB_SIDECAR_HOME:?}"`)
	assert.Contains(t, script, `export XDG_RUNTIME_DIR="${NIB_SIDECAR_XDG_RUNTIME_DIR:?}"`)
	assert.Contains(t, script, `mkdir -p "$HOME" "$XDG_RUNTIME_DIR"`)
	assert.Contains(t, script, `chmod 0700 "$XDG_RUNTIME_DIR"`)
	assert.Contains(t, script, "chmod 0777 /.sofa/engine /tmp")
	assert.Contains(t, collectFlagValues(args, "-e"), "NIB_SIDECAR_HOME=/tmp/nib-home")
	assert.Contains(t, collectFlagValues(args, "-e"), "NIB_SIDECAR_XDG_RUNTIME_DIR=/tmp/nib-xdg")

	assert.Contains(t, script, "command -v dockerd-rootless.sh",
		"the image-provided launcher must be probed before use")
	assert.Contains(t, script, "exec dockerd-rootless.sh --host="+runtime.ContainerNestingSocketURI)
	assert.Contains(t, script, "command -v dockerd",
		"a privileged dind image without the rootless launcher must still be launchable")
	assert.Contains(t, script, "exec dockerd --host="+runtime.ContainerNestingSocketURI)
	assert.Contains(t, script, "exit 127", "an image with no daemon must fail with a clear error")

	assert.NotContains(t, script, "tcp://", "the sidecar must only ever expose a Unix socket")
	assert.NotContains(t, script, "--pid=host")
	assert.NotContains(t, args, "--pid=host")
}
