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
	clean, err := ResolveWritablePathCandidate(workspace, persistent, ephemeral, candidate)
	if err != nil {
		return err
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
	assert.Zero(t, sinkCalls)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	return body
}
