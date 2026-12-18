package runner

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttemptScopePreservesSoBaseAnchorRefs(t *testing.T) {
	scope := newAttemptScope(2, 1)

	baseAnchor := "sofa/base/run-1/merge.m1"
	assert.Equal(t, baseAnchor, scope.scopeBranch(baseAnchor),
		"the durable sofa/base anchor must never gain an attempt suffix on fetch")
	scopedWrite, err := scope.scopeBranchWrite(baseAnchor)
	require.NoError(t, err)
	assert.Equal(t, baseAnchor, scopedWrite,
		"the durable sofa/base anchor is an immutable publication target")

	candidate := "sofa/candidate/run-1/worker.w1/e2"
	assert.Equal(t, "sofa/candidate/run-1/worker.w1/g2-a1/e2", scope.scopeBranch(candidate),
		"worker candidates remain attempt-scoped")
	work := "sofa/work/run-1/merge.m1"
	assert.Equal(t, "sofa/work/run-1/merge.m1/g2-a1", scope.scopeBranch(work),
		"managed work refs remain attempt-scoped")
}
