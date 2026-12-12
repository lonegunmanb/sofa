//go:build !windows

package runtime

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resultChannelWith(t *testing.T) *perCallResultChannel {
	t.Helper()
	channel, err := openPerCallResultChannel(t.TempDir(), "", false, DefaultMaxToolResultBytes)
	require.NoError(t, err)
	t.Cleanup(func() { _ = channel.Close() })
	return channel
}

func TestReadResultRejectsSymlinkedPayload(t *testing.T) {
	t.Parallel()

	channel := resultChannelWith(t)
	target := filepath.Join(t.TempDir(), "outside.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"secret":1}`), 0o644))
	require.NoError(t, os.Symlink(target, filepath.Join(channel.HostDir(), resultFileName)))

	_, used, err := channel.ReadResult()
	assert.True(t, used)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "open out-of-band tool result failed")
	assert.NotContains(t, err.Error(), target)
}

func TestReadResultRejectsFIFOPayload(t *testing.T) {
	t.Parallel()

	channel := resultChannelWith(t)
	require.NoError(t, syscall.Mkfifo(filepath.Join(channel.HostDir(), resultFileName), 0o644))

	done := make(chan error, 1)
	go func() {
		_, _, err := channel.ReadResult()
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be a regular file")
	case <-timeoutAfter():
		t.Fatal("reading a FIFO payload blocked instead of failing closed")
	}
}

func TestReadResultRejectsHardLinkedPayload(t *testing.T) {
	t.Parallel()

	channel := resultChannelWith(t)
	payload := filepath.Join(channel.HostDir(), resultFileName)
	require.NoError(t, os.WriteFile(payload, []byte(`{}`), 0o644))
	require.NoError(t, os.Link(payload, filepath.Join(channel.HostDir(), "second-link")))

	_, used, err := channel.ReadResult()
	assert.True(t, used)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be hard linked")
}
