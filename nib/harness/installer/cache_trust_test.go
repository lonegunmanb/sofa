//go:build linux || android || darwin || freebsd || openbsd || netbsd || dragonfly

package installer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifiedPluginCacheRejectsUntrustedOwnershipOrWriteAccess(t *testing.T) {
	t.Parallel()

	const (
		exeName = "sofa-harness-copilot"
		sha     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	t.Run("group-writable cache directory is rejected", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "cache")
		writeVerifiedCache(t, dir, exeName, sha)
		require.NoError(t, os.Chmod(dir, 0o775))

		_, ok := isVerifiedCacheHit(dir, exeName, "linux", sha)
		assert.False(t, ok, "another group member could replace the marker or entrypoint")
	})

	t.Run("untrusted higher ancestor is rejected", func(t *testing.T) {
		t.Parallel()
		shared := filepath.Join(t.TempDir(), "shared")
		require.NoError(t, os.Mkdir(shared, 0o755))
		require.NoError(t, os.Chmod(shared, 0o777))
		dir := filepath.Join(shared, "private", "cache")
		writeVerifiedCache(t, dir, exeName, sha)

		_, ok := isVerifiedCacheHit(dir, exeName, "linux", sha)
		assert.False(t, ok, "a shared writable ancestor can replace the validated subtree")
	})

	t.Run("group-writable marker is rejected", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "cache")
		writeVerifiedCache(t, dir, exeName, sha)
		require.NoError(t, os.Chmod(filepath.Join(dir, verifiedMarkerFile), 0o664))

		_, ok := isVerifiedCacheHit(dir, exeName, "linux", sha)
		assert.False(t, ok)
	})

	t.Run("group-writable entrypoint is rejected", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "cache")
		writeVerifiedCache(t, dir, exeName, sha)
		require.NoError(t, os.Chmod(filepath.Join(dir, exeName), 0o775))

		_, ok := isVerifiedCacheHit(dir, exeName, "linux", sha)
		assert.False(t, ok)
	})
}
