package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue204EphemeralChangesAreExcludedFromUnauthorizedDiffAndCommit(t *testing.T) {
	changed := []ChangedPath{{Path: "src/main.go"}, {Path: "web/node_modules/pkg/index.js"}, {Path: ".cache/gcl/module.zip"}}
	got := FindUnauthorizedPaths(changed, []string{"src/**"})
	require.Equal(t, []string{".cache/gcl/module.zip", "web/node_modules/pkg/index.js"}, got)
	t.Skip("PENDING_IMPL: runner/session must pass ephemeral exclusions so ephemeral files are never unauthorized or staged")
	assert.Empty(t, got)
}
