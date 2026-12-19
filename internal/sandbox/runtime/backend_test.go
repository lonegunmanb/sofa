package runtime_test

import (
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveContainerBackendMatrix(t *testing.T) {
	t.Parallel()

	t.Run("empty runtime defaults to podman semantics", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"", "   ", "podman", "PodMan"} {
			b, err := runtime.ResolveContainerBackend(raw, "")
			require.NoError(t, err, raw)
			assert.Equal(t, sandboxspec.PodmanRuntime, b.SandboxRuntime, raw)
			assert.Equal(t, "podman", b.CLIBin, raw)
			assert.Empty(t, b.OCIRuntime, raw)
			assert.True(t, b.SupportsRmTimeout, raw)
			assert.True(t, b.DisablePodmanHTTPProxy, raw)
			assert.False(t, b.IsolatedKernel, raw)
		}
	})

	t.Run("docker removes the podman-only flags", func(t *testing.T) {
		t.Parallel()
		b, err := runtime.ResolveContainerBackend(sandboxspec.DockerRuntime, "")
		require.NoError(t, err)
		assert.Equal(t, sandboxspec.DockerRuntime, b.SandboxRuntime)
		assert.Equal(t, "docker", b.CLIBin)
		assert.Empty(t, b.OCIRuntime)
		assert.False(t, b.SupportsRmTimeout, "docker rm rejects -t")
		assert.False(t, b.DisablePodmanHTTPProxy)
		assert.False(t, b.IsolatedKernel)
	})

	t.Run("nerdctl is a plain foreground runtime", func(t *testing.T) {
		t.Parallel()
		b, err := runtime.ResolveContainerBackend(sandboxspec.NerdctlRuntime, "")
		require.NoError(t, err)
		assert.Equal(t, sandboxspec.NerdctlRuntime, b.SandboxRuntime)
		assert.Equal(t, "nerdctl", b.CLIBin)
		assert.Empty(t, b.OCIRuntime)
		assert.False(t, b.SupportsRmTimeout)
		assert.False(t, b.DisablePodmanHTTPProxy)
		assert.False(t, b.IsolatedKernel)
	})

	t.Run("katacontainer rides nerdctl with the kata OCI runtime", func(t *testing.T) {
		t.Parallel()
		b, err := runtime.ResolveContainerBackend(sandboxspec.KataRuntime, "")
		require.NoError(t, err)
		assert.Equal(t, sandboxspec.KataRuntime, b.SandboxRuntime)
		assert.Equal(t, "nerdctl", b.CLIBin)
		assert.Equal(t, runtime.KataOCIRuntime, b.OCIRuntime)
		assert.Equal(t, "io.containerd.kata.v2", b.OCIRuntime)
		assert.False(t, b.SupportsRmTimeout)
		assert.False(t, b.SupportsRmTimeout)
		assert.False(t, b.DisablePodmanHTTPProxy)
		assert.True(t, b.IsolatedKernel)
	})

	t.Run("explicit runtime bin overrides only the CLI binary", func(t *testing.T) {
		t.Parallel()
		b, err := runtime.ResolveContainerBackend(sandboxspec.KataRuntime, "/custom/nerdctl")
		require.NoError(t, err)
		assert.Equal(t, "/custom/nerdctl", b.CLIBin)
		assert.Equal(t, runtime.KataOCIRuntime, b.OCIRuntime)
		assert.True(t, b.IsolatedKernel)

		kata, err := runtime.ResolveContainerBackend(" kataContainer ", "  ")
		require.NoError(t, err)
		assert.Equal(t, "nerdctl", kata.CLIBin, "a blank override must not clear the default CLI")
		assert.Equal(t, runtime.KataOCIRuntime, kata.OCIRuntime)
	})

	t.Run("unknown runtime is rejected", func(t *testing.T) {
		t.Parallel()
		_, err := runtime.ResolveContainerBackend("bogus", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unsupported container sandbox runtime "bogus"`)
	})
}

// TestResolveSandboxBackendKataDriver pins Issue #48: a katacontainer sandbox resolves its CLI from
// the optional driver attribute while keeping the identical Kata OCI runtime + isolated-kernel flags.
func TestResolveSandboxBackendKataDriver(t *testing.T) {
	t.Parallel()

	t.Run("omitted driver keeps the nerdctl default", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"", "nerdctl", "  NERDCTL ", "Nerdctl"} {
			b, err := runtime.ResolveSandboxBackend(sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Driver: raw}, "")
			require.NoError(t, err, raw)
			assert.Equal(t, "nerdctl", b.CLIBin, raw)
			assert.Equal(t, runtime.KataOCIRuntime, b.OCIRuntime, raw)
			assert.True(t, b.IsolatedKernel, raw)
			assert.False(t, b.SupportsRmTimeout, raw)
			assert.False(t, b.DisablePodmanHTTPProxy, raw)
		}
	})

	t.Run("docker driver switches only the CLI binary", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"docker", "  Docker ", "DOCKER"} {
			b, err := runtime.ResolveSandboxBackend(sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Driver: raw}, "")
			require.NoError(t, err, raw)
			assert.Equal(t, sandboxspec.KataRuntime, b.SandboxRuntime, raw)
			assert.Equal(t, "docker", b.CLIBin, raw)
			assert.Equal(t, "io.containerd.kata.v2", b.OCIRuntime, raw)
			assert.True(t, b.IsolatedKernel, raw)
			assert.False(t, b.SupportsRmTimeout, raw)
			assert.False(t, b.DisablePodmanHTTPProxy, raw)
		}
	})

	t.Run("an explicit runtime bin wins over the driver", func(t *testing.T) {
		t.Parallel()
		b, err := runtime.ResolveSandboxBackend(sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Driver: "docker"}, "/usr/local/bin/nerdctl")
		require.NoError(t, err)
		assert.Equal(t, "/usr/local/bin/nerdctl", b.CLIBin)
		assert.Equal(t, runtime.KataOCIRuntime, b.OCIRuntime)
		assert.True(t, b.IsolatedKernel)
	})

	t.Run("driver is ignored by non-kata runtimes", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			raw  string
			want string
		}{
			{"", "podman"},
			{"podman", "podman"},
			{"docker", "docker"},
			{"nerdctl", "nerdctl"},
			{" PodMan ", "podman"},
		}
		for _, tc := range cases {
			b, err := runtime.ResolveSandboxBackend(sandboxspec.SandboxConfig{Runtime: tc.raw, Driver: "docker"}, "")
			require.NoError(t, err, tc.raw)
			assert.Equal(t, tc.want, b.CLIBin, tc.raw)
			assert.Empty(t, b.OCIRuntime, tc.raw)
			assert.False(t, b.IsolatedKernel, tc.raw)
		}
	})

	t.Run("an unsupported driver is rejected", func(t *testing.T) {
		t.Parallel()
		_, err := runtime.ResolveSandboxBackend(sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Driver: "podman"}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "driver")
	})
}

func TestRequiresTCPPluginTransport(t *testing.T) {
	t.Parallel()

	cases := []struct {
		hostOS  string
		runtime string
		want    bool
	}{
		{"linux", "podman", false},
		{"linux", "", false},
		{"linux", "docker", false},
		{"linux", "nerdctl", false},
		{"linux", "katacontainer", true},
		{"linux", " KataContainer ", true},
		{"windows", "podman", true},
		{"darwin", "docker", true},
		{"darwin", "katacontainer", true},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, runtime.RequiresTCPPluginTransport(tc.hostOS, tc.runtime),
			"host=%q runtime=%q", tc.hostOS, tc.runtime)
	}
}

func TestNormalizePublishedLoopbackAddr(t *testing.T) {
	t.Parallel()

	t.Run("accepts every runtime port format", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			raw      string
			wantAddr string
			wantPort int
		}{
			{"127.0.0.1:49152\n", "127.0.0.1:49152", 49152},
			{"0.0.0.0:49153\n", "127.0.0.1:49153", 49153},
			{"[::]:49154\n", "127.0.0.1:49154", 49154},
			{"19500/tcp -> 0.0.0.0:55001\n", "127.0.0.1:55001", 55001},
			{"-> 127.0.0.1:55002\n", "127.0.0.1:55002", 55002},
			{"\n  127.0.0.1:49155  \n127.0.0.1:49156\n", "127.0.0.1:49155", 49155},
		}
		for _, tc := range cases {
			addr, port, err := runtime.NormalizePublishedLoopbackAddr(tc.raw)
			require.NoError(t, err, tc.raw)
			assert.Equal(t, tc.wantAddr, addr, tc.raw)
			assert.Equal(t, tc.wantPort, port, tc.raw)
		}
	})

	t.Run("rejects empty and malformed mappings", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"", " \n\t\n", "garbage", "127.0.0.1:", "127.0.0.1:not-a-port", "127.0.0.1:0", "127.0.0.1:70000"} {
			_, _, err := runtime.NormalizePublishedLoopbackAddr(raw)
			require.Error(t, err, raw)
		}
		_, _, err := runtime.NormalizePublishedLoopbackAddr("")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty port mapping")
	})
}
