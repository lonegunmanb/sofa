package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var (
	relaunchPluginOnce sync.Once
	relaunchPluginDir  string
	relaunchPluginBin  string
	relaunchPluginErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if relaunchPluginDir != "" {
		_ = os.RemoveAll(relaunchPluginDir)
	}
	os.Exit(code)
}

func buildRelaunchLoopbackPlugin(t *testing.T) string {
	t.Helper()
	relaunchPluginOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sofa-loopback-relaunch-*")
		if err != nil {
			relaunchPluginErr = err
			return
		}
		relaunchPluginDir = dir
		binName := "sofa-harness-loopback-relaunch"
		if goruntime.GOOS == "windows" {
			binName += ".exe"
		}
		outPath := filepath.Join(dir, binName)
		cmd := exec.Command("go", "build", "-o", outPath, "./testdata/loopbackplugin")
		if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
			relaunchPluginErr = &relaunchBuildError{err: buildErr, out: string(out)}
			return
		}
		relaunchPluginBin = outPath
	})
	require.NoError(t, relaunchPluginErr)
	return relaunchPluginBin
}

type relaunchBuildError struct {
	err error
	out string
}

func (e *relaunchBuildError) Error() string {
	return "build loopback plugin: " + e.err.Error() + ": " + e.out
}

func TestGRPCClientOpenerEnsureAliveRelaunchesExitedPlugin_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	opener, err := NewLocalSubprocessOpener(pluginBin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	oldClient := opener.pluginClient
	require.NotNil(t, oldClient)

	oldClient.Kill()
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond, "killed plugin must report exited")

	require.NoError(t, opener.EnsureAlive(context.Background()))
	require.False(t, opener.Exited())
	require.NotSame(t, oldClient, opener.pluginClient)
	require.NotNil(t, opener.rpcClientV2)

	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	require.Equal(t, "loopback", caps.HarnessName)
}

func TestGRPCClientOpenerOpenRelaunchesDeadSocket_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	opener, err := NewLocalSubprocessOpener(pluginBin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	oldClient := opener.pluginClient
	require.NotNil(t, oldClient)
	oldClient.Kill()
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond)

	sess, err := opener.Open(context.Background(), SessionConfig{})
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotSame(t, oldClient, opener.pluginClient)
	require.NotEmpty(t, sess.ID())
	require.NoError(t, sess.Close(context.Background()))

	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	require.Equal(t, "loopback", caps.HarnessName)
}

func TestGRPCClientOpenerRelaunchAfterClose_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	opener, err := NewLocalSubprocessOpener(pluginBin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	require.NoError(t, opener.Close())
	require.NoError(t, opener.Relaunch(context.Background()))
	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	require.Equal(t, "loopback", caps.HarnessName)
}

func TestGRPCClientOpenerRelaunchPreservesHostEnvAndWorkDir_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	workDir := t.TempDir()
	baseEnv := append(os.Environ(), "SOFA_RELAUNCH_MARKER=keep")
	opener, err := NewHostSubprocessOpener(pluginBin, workDir, baseEnv, OpenerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	require.NoError(t, opener.Relaunch(context.Background()))

	cfg, err := opener.buildConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg.Cmd)
	require.Equal(t, workDir, cfg.Cmd.Dir)
	require.Contains(t, cfg.Cmd.Env, "SOFA_RELAUNCH_MARKER=keep")

	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	require.Equal(t, "loopback", caps.HarnessName)
}
