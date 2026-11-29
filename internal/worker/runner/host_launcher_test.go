package runner

import (
	"context"
	"errors"
	goruntime "runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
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
