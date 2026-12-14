package blob

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommitStagedPairRetriesTransientRename(t *testing.T) {
	root := t.TempDir()
	payload := writeStagedTestFile(t, root, "payload.tmp", "payload")
	metadata := writeStagedTestFile(t, root, "metadata.tmp", "metadata")
	objPath := filepath.Join(root, "objects", "run", "artifact.zip")
	metaPath := filepath.Join(root, "meta", "run", "artifact.zip.json")

	attempts := map[string]int{}
	var slept []time.Duration
	restoreRenameHooks(t, func(oldpath, newpath string) error {
		attempts[newpath]++
		if attempts[newpath] <= 2 {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
		}
		return os.Rename(oldpath, newpath)
	}, func(d time.Duration) {
		slept = append(slept, d)
	})

	err := commitStagedPair(payload, metadata, objPath, metaPath, "run/artifact.zip")
	require.NoError(t, err)
	assert.Equal(t, 3, attempts[objPath], "object rename should retry twice before succeeding")
	assert.Equal(t, 3, attempts[metaPath], "metadata rename should retry twice before succeeding")
	assert.Equal(t, []time.Duration{
		renameInitialBackoff,
		2 * renameInitialBackoff,
		renameInitialBackoff,
		2 * renameInitialBackoff,
	}, slept, "each rename should use the bounded exponential backoff")
	assert.FileExists(t, objPath)
	assert.FileExists(t, metaPath)
}

func TestCommitStagedPairReturnsPermanentRenameFailure(t *testing.T) {
	root := t.TempDir()
	payload := writeStagedTestFile(t, root, "payload.tmp", "payload")
	metadata := writeStagedTestFile(t, root, "metadata.tmp", "metadata")
	objPath := filepath.Join(root, "objects", "permanent.zip")
	metaPath := filepath.Join(root, "meta", "permanent.zip.json")

	attempts := 0
	restoreRenameHooks(t, func(oldpath, newpath string) error {
		attempts++
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
	}, func(time.Duration) {})

	err := commitStagedPair(payload, metadata, objPath, metaPath, "permanent.zip")
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.Equal(t, renameMaxAttempts, attempts, "permanent permission failures must stop at the bounded budget")
	assert.NoFileExists(t, objPath)
	assert.NoFileExists(t, metaPath)
}

func writeStagedTestFile(t *testing.T, dir, name, contents string) *stagedBlobFile {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return &stagedBlobFile{path: path}
}

func restoreRenameHooks(t *testing.T, rename func(string, string) error, sleep func(time.Duration)) {
	t.Helper()
	previousRename := renameFileHook
	previousSleep := renameSleepHook
	renameFileHook = rename
	renameSleepHook = sleep
	t.Cleanup(func() {
		renameFileHook = previousRename
		renameSleepHook = previousSleep
	})
}
