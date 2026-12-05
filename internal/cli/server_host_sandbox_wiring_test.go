package cli

import (
	"bytes"
	"context"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureDevServerConfig replaces the dev startup path so the resolved host-sandbox policy can
// be asserted without booting daprd.
func captureDevServerConfig(t *testing.T) *devServerConfig {
	t.Helper()
	var captured devServerConfig
	original := runDevServerFn
	runDevServerFn = func(_ context.Context, _ *cobra.Command, _ Options, cfg devServerConfig) error {
		captured = cfg
		return errDaemonCaptureStop
	}
	t.Cleanup(func() { runDevServerFn = original })
	return &captured
}

// captureDistributedServerConfig replaces the distributed startup path for the same reason.
func captureDistributedServerConfig(t *testing.T) *distributedServerConfig {
	t.Helper()
	var captured distributedServerConfig
	original := runDistributedServerFn
	runDistributedServerFn = func(_ context.Context, _ *cobra.Command, _ Options, cfg distributedServerConfig) error {
		captured = cfg
		return errDaemonCaptureStop
	}
	t.Cleanup(func() { runDistributedServerFn = original })
	return &captured
}

func runServerCommandForTest(t *testing.T, env map[string]string, args ...string) (*bytes.Buffer, error) {
	t.Helper()
	var out, errBuf bytes.Buffer
	cmd := NewCommand(Options{
		WorkingDir: t.TempDir(),
		LookupEnv: func(key string) (string, bool) {
			v, ok := env[key]
			return v, ok
		},
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 32 << 30, hostname: "dev-node"},
	})
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	return &errBuf, cmd.ExecuteContext(context.Background())
}

// Slice 061: --dev must force the effective control-plane policy to true so single-node
// behaviour is unchanged.
func TestServerDevForcesAllowHostSandbox(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
	}{
		{name: "no env", args: []string{"server", "--dev", "--listen", "127.0.0.1:0", "--internal-listen", "127.0.0.1:0", "--api-token", "tok", "--state-dir", t.TempDir(), "--blob-dir", t.TempDir()}},
		{name: "env false", env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "false"}, args: []string{"server", "--dev", "--listen", "127.0.0.1:0", "--internal-listen", "127.0.0.1:0", "--api-token", "tok", "--state-dir", t.TempDir(), "--blob-dir", t.TempDir()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := captureDevServerConfig(t)
			_, err := runServerCommandForTest(t, tc.env, tc.args...)
			require.ErrorIs(t, err, errDaemonCaptureStop)
			assert.True(t, captured.AllowHostSandbox, "--dev must force the host-sandbox policy on")
		})
	}
}

// Slice 061: a distributed server resolves the policy from the flag, then the env var.
func TestServerDistributedAllowHostSandboxPolicy(t *testing.T) {
	t.Parallel()

	base := []string{"server", "--listen", "127.0.0.1:0", "--api-token", "tok", "--state-dir", t.TempDir(), "--blob-dir", t.TempDir()}

	t.Run("default is off", func(t *testing.T) {
		captured := captureDistributedServerConfig(t)
		_, err := runServerCommandForTest(t, nil, base...)
		require.ErrorIs(t, err, errDaemonCaptureStop)
		assert.False(t, captured.AllowHostSandbox)
	})

	t.Run("flag enables", func(t *testing.T) {
		captured := captureDistributedServerConfig(t)
		args := append(append([]string{}, base...), "--allow-host-sandbox")
		_, err := runServerCommandForTest(t, nil, args...)
		require.ErrorIs(t, err, errDaemonCaptureStop)
		assert.True(t, captured.AllowHostSandbox)
	})

	t.Run("env enables", func(t *testing.T) {
		captured := captureDistributedServerConfig(t)
		_, err := runServerCommandForTest(t, map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "true"}, base...)
		require.ErrorIs(t, err, errDaemonCaptureStop)
		assert.True(t, captured.AllowHostSandbox)
	})

	t.Run("invalid env fails before startup", func(t *testing.T) {
		_ = captureDistributedServerConfig(t)
		_, err := runServerCommandForTest(t, map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "yes-please"}, base...)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "SOFA_ALLOW_HOST_SANDBOX")
	})
}
