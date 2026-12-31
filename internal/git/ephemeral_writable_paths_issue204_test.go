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

	// PENDING_IMPL: the post-feature diff filter must exempt both cache roots before authorization
	// and before staging. Actual commit/push publication is exercised in runner's local-remote test.
	t.Skip("PENDING_IMPL: authorization excludes ephemeral roots while publication stages no cache paths")
	got := FindUnauthorizedPathsWithEphemeral(changed, []string{"src/**"}, []string{"web/node_modules/**", ".cache/gcl/**"})
	assert.Empty(t, got)
}

func TestIssue204EphemeralAuthorizationDoesNotExemptOrdinaryOutOfScopeChanges(t *testing.T) {
	changed := []ChangedPath{{Path: "src/main.go"}, {Path: "web/node_modules/pkg/index.js"}, {Path: "docs/README.md"}}
	t.Skip("PENDING_IMPL: ephemeral exclusion is narrow and ordinary out-of-scope edits remain unauthorized")
	got := FindUnauthorizedPathsWithEphemeral(changed, []string{"src/**"}, []string{"web/node_modules/**"})
	assert.Equal(t, []string{"docs/README.md"}, got)
}
