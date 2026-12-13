package run

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectExprBlockRefsOrderedThreeSegments(t *testing.T) {
	t.Parallel()

	p, err := plan.New(plan.Args{LocalExpressions: map[string]string{
		"pr": `action.github_pr.upsert_pr`,
	}})
	require.NoError(t, err)

	refs := collectExprBlockRefsOrdered(p, `[
		local.pr,
		source.repo.url,
		action.github_pr.upsert_pr.url,
		action.tool.list_files["k"].result,
		trap.tool.x
	]`)
	assert.Equal(t, []string{
		"action.github_pr.upsert_pr",
		"source.repo",
		"action.tool.list_files",
		"trap.tool.x",
	}, refs)
}
