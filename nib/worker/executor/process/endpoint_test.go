package process

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllocateEndpointUsesShortUDSPathAndRemovesSocketDir(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Setenv("TMPDIR", shortSocketTempDir(t)) //nolint:tmgocheck // POSIX short UDS endpoint test redirects os.TempDir via TMPDIR
	}
	allocated, err := allocateEndpoint(context.Background(), "")
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		assert.Equal(t, "tcp", allocated.network)
		assert.True(t, strings.HasPrefix(allocated.endpoint, "tcp://127.0.0.1:"))
		allocated.release()
		return
	}
	require.Equal(t, "unix", allocated.network)
	assert.True(t, filepath.IsAbs(allocated.address))
	assert.LessOrEqual(t, len(allocated.address), maxUnixSocketPath)
	dir := filepath.Dir(allocated.address)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	require.NoError(t, os.WriteFile(allocated.address, []byte("placeholder"), 0o600))
	allocated.release()
	_, err = os.Stat(allocated.address)
	assert.True(t, os.IsNotExist(err), "socket path must be removed")
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err), "host-created socket dir must be removed")
}

func TestAllocateEndpointFallsBackToLoopbackTCPForLongSocketDir(t *testing.T) {
	longDir := filepath.Join(t.TempDir(), strings.Repeat("long-segment-", 12))
	require.NoError(t, os.MkdirAll(longDir, 0o700))
	allocated, err := allocateEndpoint(context.Background(), longDir)
	require.NoError(t, err)
	defer allocated.release()
	assert.Equal(t, "tcp", allocated.network)
	assert.True(t, strings.HasPrefix(allocated.endpoint, "tcp://127.0.0.1:"))
}

func TestListenLocalFallsBackToLoopbackTCPForLongSocketDir(t *testing.T) {
	longDir := filepath.Join(t.TempDir(), strings.Repeat("long-segment-", 12))
	require.NoError(t, os.MkdirAll(longDir, 0o700))
	listener, err := listenLocal(context.Background(), longDir)
	require.NoError(t, err)
	defer listener.close()
	assert.Equal(t, "tcp", listener.network)
	assert.True(t, strings.HasPrefix(listener.endpoint, "tcp://127.0.0.1:"))
}

func TestRelativeSocketDirResolvesToAbsoluteEndpoints(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain sockets are not used on windows")
	}
	base := shortSocketTempDir(t)
	t.Chdir(base)

	allocated, err := allocateEndpoint(context.Background(), "plugin-sockets")
	require.NoError(t, err)
	allocated.release()
	require.Equal(t, "unix", allocated.network)
	assert.True(t, filepath.IsAbs(allocated.address), "plugin socket address must be absolute")
	assert.Equal(t, "unix://"+allocated.address, allocated.endpoint)
	assert.True(t, strings.HasPrefix(allocated.endpoint, "unix:///"))
	_, err = os.Stat(filepath.Join(base, "plugin-sockets"))
	require.NoError(t, err)

	listener, err := listenLocal(context.Background(), "runtime-sockets")
	require.NoError(t, err)
	listener.close()
	require.Equal(t, "unix", listener.network)
	assert.True(t, filepath.IsAbs(listener.address), "runtime socket address must be absolute")
	assert.Equal(t, "unix://"+listener.address, listener.endpoint)
	assert.True(t, strings.HasPrefix(listener.endpoint, "unix:///"))
	_, err = os.Stat(filepath.Join(base, "runtime-sockets"))
	require.NoError(t, err)
}

func TestListenLocalRuntimeEndpointSetsModeAndCleansUp(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Setenv("TMPDIR", shortSocketTempDir(t)) //nolint:tmgocheck // POSIX short UDS endpoint test redirects os.TempDir via TMPDIR
	}
	listener, err := listenLocal(context.Background(), "")
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		assert.Equal(t, "tcp", listener.network)
		listener.close()
		return
	}
	require.Equal(t, "unix", listener.network)
	info, err := os.Stat(listener.address)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	dir := filepath.Dir(listener.address)
	listener.close()
	_, err = os.Stat(listener.address)
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err))
}

func TestChildEnvUsesAllowlistAndForcesHostEndpoint(t *testing.T) {
	t.Setenv("SOFA_SECRET_TEST", "super-secret-raw")
	t.Setenv("PATH", "/usr/bin:/bin")
	env := childEnv(map[string]string{
		"NIB_EXECUTOR_ENDPOINT": "tcp://127.0.0.1:1",
		"NIB_HELPER_MODE":       "reverse",
		"BAD=KEY":               "ignored",
	}, "unix:///tmp/nib-executor.sock")
	joined := strings.Join(env, "\n")
	assert.Contains(t, joined, "NIB_EXECUTOR_ENDPOINT=unix:///tmp/nib-executor.sock")
	assert.Contains(t, joined, "NIB_HELPER_MODE=reverse")
	assert.Contains(t, joined, "PATH=/usr/bin:/bin")
	assert.NotContains(t, joined, "SOFA_SECRET_TEST")
	assert.NotContains(t, joined, "super-secret-raw")
	assert.NotContains(t, joined, "BAD=KEY")
}

func shortSocketTempDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "nib-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.LessOrEqual(t, len(dir)+48, maxUnixSocketPath, "temporary socket root %q is too long", dir)
	return dir
}
