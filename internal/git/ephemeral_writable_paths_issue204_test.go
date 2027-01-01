package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue204EphemeralChangesAreExcludedFromUnauthorizedDiffAndCommit(t *testing.T) {
	changed := []ChangedPath{{Path: "src/main.go"}, {Path: "web/node_modules/pkg/index.js"}, {Path: ".cache/gcl/module.zip"}}

	// Baseline: persistent writable_paths alone correctly rejects both cache locations.
	baseline := FindUnauthorizedPaths(changed, []string{"src/**"})
	require.Equal(t, []string{".cache/gcl/module.zip", "web/node_modules/pkg/index.js"}, baseline)

	got := FindUnauthorizedPathsWithEphemeral(changed, []string{"src/**"}, []string{"web/node_modules/**", ".cache/gcl/**"})
	assert.Empty(t, got)
}

func TestIssue204EphemeralAuthorizationDoesNotExemptOrdinaryOutOfScopeChanges(t *testing.T) {
	changed := []ChangedPath{{Path: "src/main.go"}, {Path: "web/node_modules/pkg/index.js"}, {Path: "docs/README.md"}}
	got := FindUnauthorizedPathsWithEphemeral(changed, []string{"src/**"}, []string{"web/node_modules/**"})
	assert.Equal(t, []string{"docs/README.md"}, got)
}
