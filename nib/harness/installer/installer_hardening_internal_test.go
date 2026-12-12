package installer

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProbePluginEntrypointPropagatesChmodFailure proves that a non-Windows entrypoint which cannot be
// made 0755 is reported as an error instead of being silently accepted.
func TestProbePluginEntrypointPropagatesChmodFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	entry := filepath.Join(dir, "sofa-harness-copilot")
	require.NoError(t, os.WriteFile(entry, []byte("#!/bin/sh\nexit 0\n"), 0o644))

	wantErr := errors.New("read-only file system")
	hit, found, err := probePluginEntrypoint(dir, "sofa-harness-copilot", "linux", func(string, os.FileMode) error {
		return wantErr
	})
	require.Error(t, err, "a failed chmod must not yield a successful PreparedPlugin")
	assert.False(t, found)
	assert.Empty(t, hit)
	assert.ErrorIs(t, err, wantErr)
	assert.Contains(t, err.Error(), "0755")
	assert.Contains(t, err.Error(), strconv.Quote(entry))
}

// TestProbePluginEntrypointWindowsNeverChmods proves Windows candidates are accepted without any chmod call.
func TestProbePluginEntrypointWindowsNeverChmods(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	entry := filepath.Join(dir, "sofa-harness-copilot.exe")
	require.NoError(t, os.WriteFile(entry, []byte("MZ"), 0o644))

	hit, found, err := probePluginEntrypoint(dir, "sofa-harness-copilot", "windows", func(string, os.FileMode) error {
		return errors.New("chmod must not be called on windows")
	})
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, filepath.Clean(entry), hit)
}

func writeVerifiedCache(t *testing.T, dir, exeName, sha string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, verifiedMarkerFile), []byte(sha+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, exeName), []byte("#!/bin/sh\nexit 0\n"), 0o755))
}

// TestIsVerifiedCacheHitRejectsSymlinkedPathComponents proves a verified cache is only trusted when every
// component from the cache root through the entrypoint is a real directory/file, never a symlink.
func TestIsVerifiedCacheHitRejectsSymlinkedPathComponents(t *testing.T) {
	t.Parallel()

	const (
		exeName = "sofa-harness-copilot"
		sha     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	t.Run("real cache directory is trusted", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "cache")
		writeVerifiedCache(t, dir, exeName, sha)

		hit, ok := isVerifiedCacheHit(dir, exeName, "linux", sha)
		require.True(t, ok)
		assert.Equal(t, filepath.Join(dir, exeName), hit)
	})

	t.Run("symlinked cache directory is not trusted", func(t *testing.T) {
		t.Parallel()
		real := filepath.Join(t.TempDir(), "real")
		writeVerifiedCache(t, real, exeName, sha)
		link := filepath.Join(t.TempDir(), "linked-cache")
		require.NoError(t, os.Symlink(real, link))

		_, ok := isVerifiedCacheHit(link, exeName, "linux", sha)
		assert.False(t, ok, "a cache reached through a symlinked directory must not be trusted")
	})

	t.Run("symlinked ancestor below cache root is not trusted", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		real := filepath.Join(root, "real-platform")
		writeVerifiedCache(t, real, exeName, sha)
		link := filepath.Join(root, "linux_amd64")
		require.NoError(t, os.Symlink(real, link))

		_, ok := isVerifiedCacheHit(link, exeName, "linux", sha)
		assert.False(t, ok)
	})

	t.Run("symlinked entrypoint is not trusted", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "cache")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, verifiedMarkerFile), []byte(sha), 0o644))
		target := filepath.Join(t.TempDir(), exeName)
		require.NoError(t, os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, exeName)))

		_, ok := isVerifiedCacheHit(dir, exeName, "linux", sha)
		assert.False(t, ok)
	})

	t.Run("marker mismatch still wins", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "cache")
		writeVerifiedCache(t, dir, exeName, sha)

		_, ok := isVerifiedCacheHit(dir, exeName, "linux", "deadbeef")
		assert.False(t, ok)
	})
}
