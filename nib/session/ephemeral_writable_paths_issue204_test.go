package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue204EphemeralPathsRemainSeparateFromPersistentWritableScope(t *testing.T) {
	// Existing path-scope entrypoint provides an independent oracle for the persistent allowlist.
	persistent := []string{"src/**"}
	require.True(t, PathWithinWritablePaths(persistent, "src/main.go"))
	require.False(t, PathWithinWritablePaths(persistent, "web/node_modules/pkg/index.js"))

	t.Skip("PENDING_IMPL: ephemeral paths must be allowed for tool writes but excluded from persistent writable scope")
	assert.True(t, PathWithinWritablePaths([]string{"web/node_modules/**"}, "web/node_modules/pkg/index.js"))
}

func TestIssue204EphemeralPathTraversalAndSymlinkEscapeFailClosed(t *testing.T) {
	for _, raw := range []string{"../outside/**", "/tmp/cache/**", "", "cache/\x00bad"} {
		_, err := ValidateWritablePathGrant([]string{raw})
		require.Error(t, err, "unsafe path %q must be rejected by existing fail-closed validator", raw)
	}
	t.Skip("PENDING_IMPL: ephemeral matcher must reject traversal after normalization and symlink escapes")
}
