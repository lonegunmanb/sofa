package harness

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadLockFileRejectsOutOfRootSymlinkAndNonRegularEntries(t *testing.T) {
	t.Parallel()

	validLock := []byte(`{"format_version":1,"plugins":[]}`)

	t.Run("missing lockfile preserves not-exist error", func(t *testing.T) {
		t.Parallel()
		_, err := ReadLockFile(t.TempDir())
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("symlink to file outside state root is rejected", func(t *testing.T) {
		t.Parallel()
		outside := filepath.Join(t.TempDir(), "outside.json")
		require.NoError(t, os.WriteFile(outside, validLock, 0o600))
		stateDir := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(stateDir, LockFileName)))

		_, err := ReadLockFile(stateDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
	})

	t.Run("symlink to in-root file is still rejected", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		target := filepath.Join(stateDir, "other.json")
		require.NoError(t, os.WriteFile(target, validLock, 0o600))
		require.NoError(t, os.Symlink("other.json", filepath.Join(stateDir, LockFileName)))

		_, err := ReadLockFile(stateDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
	})

	t.Run("directory at lockfile path is rejected", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(stateDir, LockFileName), 0o700))

		_, err := ReadLockFile(stateDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})

	t.Run("valid regular lockfile still reads", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(stateDir, LockFileName), validLock, 0o600))

		lockFile, err := ReadLockFile(stateDir)
		require.NoError(t, err)
		assert.Equal(t, LockFormatVersion, lockFile.FormatVersion)
		assert.Empty(t, lockFile.Plugins)
	})
}
