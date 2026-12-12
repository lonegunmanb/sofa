//go:build unix

package sysinfo

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEnsureNVIDIACDISkipsNamedPipe covers the special-file case a plain "is it a directory?"
// check misses: opening a FIFO read-only blocks until a writer appears, so the scan must
// reject non-regular entries by mode instead of by needle. The test proves the check is
// mode-based by finishing well inside a deadline that a blocking os.ReadFile would blow.
func TestEnsureNVIDIACDISkipsNamedPipe(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fifo := filepath.Join(dir, "nvidia.yaml")
	require.NoError(t, syscall.Mkfifo(fifo, 0o644))

	done := make(chan error, 1)
	go func() {
		done <- EnsureNVIDIACDI(CDIOptions{SearchDirs: []string{dir}, Devices: cdiTestNVIDIADevices()})
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Equal(t, cdiMissingSpecMessage, err.Error())
	case <-time.After(3 * time.Second):
		t.Fatal("CDI scan blocked on a named pipe; startup must never wait on a non-regular spec entry")
	}
}
