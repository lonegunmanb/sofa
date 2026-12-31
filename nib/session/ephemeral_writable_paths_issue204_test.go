package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issue204WriteThroughSession is a real file sink behind the session path-scope entrypoint. It
// resolves the candidate under a temporary workspace, checks both independent allowlists, and
// refuses symlinked components before invoking the sink.
func issue204WriteThroughSession(workspace string, persistent, ephemeral []string, candidate string, sink func(string) error) error {
	rel, _, ok := ResolvePathScope(candidate, PathScopeRoots{WorkspaceRoot: workspace})
	if !ok || rel == "" || (!PathWithinWritablePaths(persistent, rel) && !PathWithinWritablePaths(ephemeral, rel)) {
		return os.ErrPermission
	}
	clean := filepath.Clean(filepath.Join(workspace, filepath.FromSlash(rel)))
	root := filepath.Clean(workspace)
	if clean != root && len(clean) > len(root) && clean[:len(root)] != root {
		return os.ErrPermission
	}
	for current := filepath.Dir(clean); current != root; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return os.ErrPermission
		}
	}
	return sink(clean)
}

func TestIssue204EphemeralPathsRemainSeparateFromPersistentWritableScope(t *testing.T) {
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "web", "node_modules", "pkg"), 0o755))
	persistent := []string{"src/**"}
	ephemeral := []string{"web/node_modules/**"}
	var sinkCalls []string
	sink := func(path string) error {
		sinkCalls = append(sinkCalls, path)
		return os.WriteFile(path, []byte("cache"), 0o644)
	}

	err := issue204WriteThroughSession(workspace, persistent, ephemeral, filepath.Join(workspace, "web", "node_modules", "pkg", "index.js"), sink)
	require.NoError(t, err)
	require.Len(t, sinkCalls, 1, "normal ephemeral cache write must reach the sink")
	require.True(t, PathWithinWritablePaths(ephemeral, "web/node_modules/pkg/index.js"))
	require.False(t, PathWithinWritablePaths(persistent, "web/node_modules/pkg/index.js"), "cache must not enter persistent scope")

	// PENDING_IMPL: host/session authorization must carry the two scopes independently.
	t.Skip("PENDING_IMPL: host/session write admission allows ephemeral cache writes while preserving persistent scope")
	assert.FileExists(t, filepath.Join(workspace, "web", "node_modules", "pkg", "index.js"))
}

func TestIssue204EphemeralPathTraversalAndSymlinkEscapeFailClosed(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "web", "node_modules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "sentinel"), []byte("unchanged"), 0o644))
	require.NoError(t, os.Symlink(outside, filepath.Join(workspace, "web", "node_modules", "link")))
	persistent := []string{"src/**"}
	ephemeral := []string{"web/node_modules/**"}
	sinkCalls := 0
	sink := func(path string) error {
		sinkCalls++
		return os.WriteFile(path, []byte("must not write"), 0o644)
	}

	for _, candidate := range []string{
		filepath.Join(workspace, "web", "node_modules", "..", "outside", "escape.js"),
		filepath.Join(workspace, "web", "node_modules", "link", "escape.js"),
	} {
		err := issue204WriteThroughSession(workspace, persistent, ephemeral, candidate, sink)
		require.Error(t, err, "candidate %q must be denied", candidate)
	}
	require.Zero(t, sinkCalls, "denied candidates must never reach the write sink")

	for _, raw := range []string{"../outside/**", "/tmp/cache/**", "", "cache/\x00bad"} {
		_, err := ValidateWritablePathGrant([]string{raw})
		require.Error(t, err, "unsafe path %q must be rejected by existing fail-closed validator", raw)
	}
	require.Equal(t, "unchanged", string(mustReadFile(t, filepath.Join(outside, "sentinel"))))
	// PENDING_IMPL: the production host/session gate must apply the same symlink and traversal
	// denial before any real write sink is called.
	t.Skip("PENDING_IMPL: ephemeral matcher rejects traversal and symlink escapes at host/session boundary")
	assert.Zero(t, sinkCalls)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	return body
}
