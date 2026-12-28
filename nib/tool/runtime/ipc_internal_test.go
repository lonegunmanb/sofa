package runtime

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsReservedToolEnvKey(t *testing.T) {
	t.Parallel()

	assert.True(t, IsReservedToolEnvKey("SOFA_TOOL_RESULT_PATH"))
	assert.True(t, IsReservedToolEnvKey("sofa_tool_anything"))
	assert.False(t, IsReservedToolEnvKey("SOFA_RESULT_PATH"))
	assert.False(t, IsReservedToolEnvKey("HOME"))
}

func TestScrubToolIPCDirRemovesEveryLeftover(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	inner := filepath.Join(root, "call-deadbeef", "nested")
	require.NoError(t, os.MkdirAll(inner, 0o755))
	require.NoError(t, os.Chmod(inner, 0o500)) //nolint:tmgocheck // POSIX test asserts 0o500 call-dir removal and restores permissions during cleanup
	require.NoError(t, os.WriteFile(filepath.Join(inner, "left.json"), []byte("{}"), 0o644))

	require.NoError(t, ScrubToolIPCDir(root, false))

	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	assert.Empty(t, entries)

	info, err := os.Stat(root)
	require.NoError(t, err)
	if goruntime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o711), info.Mode().Perm())
	}

	require.NoError(t, ScrubToolIPCDir(filepath.Join(root, "missing"), true))
	info, err = os.Stat(filepath.Join(root, "missing"))
	require.NoError(t, err)
	if goruntime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	}
}

func TestPerCallResultChannelRoundTrip(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/.nib/tool-ipc", ContainerToolIPCDir)
	root := t.TempDir()
	channel, err := openPerCallResultChannel(root, ContainerToolIPCDir, false, DefaultMaxToolResultBytes)
	require.NoError(t, err)
	t.Cleanup(func() { _ = channel.Close() })

	assert.True(t, filepath.IsAbs(channel.TargetPath()))
	assert.Contains(t, channel.TargetPath(), "/.nib/tool-ipc/call-")
	assert.Len(t, filepath.Base(filepath.Dir(channel.TargetPath())), len("call-")+32)

	payload, used, err := channel.ReadResult()
	require.NoError(t, err)
	assert.False(t, used)
	assert.Nil(t, payload)

	hostFile := filepath.Join(channel.HostDir(), resultFileName)
	require.NoError(t, os.WriteFile(hostFile, []byte(`{"ok":true}`), 0o644))
	payload, used, err = channel.ReadResult()
	require.NoError(t, err)
	assert.True(t, used)
	assert.JSONEq(t, `{"ok":true}`, string(payload))

	require.NoError(t, channel.Close())
	_, statErr := os.Stat(channel.HostDir())
	assert.True(t, os.IsNotExist(statErr))
}

func TestPerCallResultChannelHostModeWithoutRootIsPrivate(t *testing.T) {
	t.Parallel()

	channel, err := openPerCallResultChannel("", "", true, DefaultMaxToolResultBytes)
	require.NoError(t, err)
	require.NotNil(t, channel)
	_, statErr := os.Stat(channel.HostDir())
	require.NoError(t, statErr)
	assert.True(t, filepath.IsAbs(channel.TargetPath()))
	require.NoError(t, channel.Close())
	_, statErr = os.Stat(channel.HostDir())
	assert.True(t, os.IsNotExist(statErr))
}

func TestPerCallResultChannelIsAbsentWithoutHostRootOrHostMode(t *testing.T) {
	t.Parallel()

	channel, err := openPerCallResultChannel("", ContainerToolIPCDir, false, DefaultMaxToolResultBytes)
	require.NoError(t, err)
	assert.Nil(t, channel)
}

func TestPerCallResultChannelRejectsOversizeAndInvalidPayloads(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	channel, err := openPerCallResultChannel(root, "", false, 8)
	require.NoError(t, err)
	t.Cleanup(func() { _ = channel.Close() })

	hostFile := filepath.Join(channel.HostDir(), resultFileName)
	require.NoError(t, os.WriteFile(hostFile, []byte(`{"too":"long payload"}`), 0o644))
	_, used, err := channel.ReadResult()
	assert.True(t, used)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "maximum size")

	require.NoError(t, os.WriteFile(hostFile, []byte(`not json`), 0o644))
	_, used, err = channel.ReadResult()
	assert.True(t, used)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid out-of-band result: ")

	require.NoError(t, os.WriteFile(hostFile, []byte("   \n "), 0o644))
	payload, used, err := channel.ReadResult()
	require.NoError(t, err)
	assert.True(t, used)
	assert.Nil(t, payload)
}

func TestPerCallResultChannelRejectsUnexpectedEntries(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	channel, err := openPerCallResultChannel(root, "", false, DefaultMaxToolResultBytes)
	require.NoError(t, err)
	t.Cleanup(func() { _ = channel.Close() })

	require.NoError(t, os.WriteFile(filepath.Join(channel.HostDir(), resultFileName), []byte(`{}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(channel.HostDir(), "smuggled.json"), []byte(`{}`), 0o644))
	_, _, err = channel.ReadResult()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected entries")
}

func TestPerCallResultChannelDoesNotLeakHostPathInErrors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	channel, err := openPerCallResultChannel(root, "", false, DefaultMaxToolResultBytes)
	require.NoError(t, err)
	t.Cleanup(func() { _ = channel.Close() })

	require.NoError(t, os.WriteFile(filepath.Join(channel.HostDir(), resultFileName), []byte(`nope`), 0o644))
	_, _, err = channel.ReadResult()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), root)
}
