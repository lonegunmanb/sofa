package run

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/plan"
)

// These cases pin FR-16: a serialized_worker only becomes a merge source once it published a
// COMPLETE (work_branch, commit_sha) pair, and it always contributes exactly one candidate.
func TestCollectMergeCandidateSources_SerializedRequiresCompletePair(t *testing.T) {
	t.Parallel()
	root, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{
		{
			Address: "serialized_worker.impl",
			Kind:    "serialized_worker",
			Config:  cty.ObjectVal(map[string]cty.Value{"workers": cty.ListValEmpty(cty.String)}),
		},
		{
			Address:      "merge.integrate",
			Kind:         "merge",
			Config:       cty.ObjectVal(map[string]cty.Value{"sources_expr": cty.StringVal("serialized_worker.impl")}),
			Dependencies: []string{"serialized_worker.impl"},
		},
	}})
	require.NoError(t, err)
	var mergeNode plan.NodeSpec
	for _, n := range root.Nodes() {
		if n.Kind == "merge" {
			mergeNode = n
		}
	}
	require.Equal(t, "merge", mergeNode.Kind)

	buildState := func(branch, sha string) *persistedRunState {
		return &persistedRunState{
			RunID: "run-ser-merge-gate",
			Nodes: map[string]*nodeStateRecord{
				"serialized_worker.impl": {
					CanonicalAddress: "serialized_worker.impl",
					Kind:             "serialized_worker",
					Status:           node.StatusSucceeded,
					WorkBranch:       branch,
					CommitSHA:        sha,
				},
			},
		}
	}
	const branch = "sofa/work/example/serialized_worker_impl_slice-0"
	const sha = "shaSliceFinal"

	assert.Empty(t, collectMergeCandidateSources(buildState(branch, ""), root, "", mergeNode),
		"a SUCCEEDED coordinator without a commit must never be a merge source")
	assert.Empty(t, collectMergeCandidateSources(buildState("", sha), root, "", mergeNode),
		"a SUCCEEDED coordinator without a branch must never be a merge source")

	got := collectMergeCandidateSources(buildState(branch, sha), root, "", mergeNode)
	require.Len(t, got, 1, "a complete pair yields exactly one final candidate")
	assert.Equal(t, "serialized_worker.impl", got[0].canonAddr)
	assert.Equal(t, branch, got[0].workBranch)
}
