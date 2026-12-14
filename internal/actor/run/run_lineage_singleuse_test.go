package run_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lineageWorkerPlan is the smallest plan that exercises a full StartRun (one static worker).
const lineageWorkerPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "hi"
}
`

func TestRunActor_StartRunLineagePersistedAndInherited(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-115b-lineage")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": lineageWorkerPlan,
	})

	createdBy := session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"}
	resp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:           h.runID,
		PlanBlobKey:     meta.Key,
		PlanSHA256:      meta.SHA256,
		CreatedBy:       createdBy,
		MCPLineageDepth: 1,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, session.CallerKindMCP, st.CreatedBy.Kind)
	assert.Equal(t, "cursor", st.CreatedBy.ClientName)
	assert.EqualValues(t, 1, st.MCPLineageDepth)

	summary, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, summary.Found)
	assert.Equal(t, session.CallerKindMCP, summary.Summary.CreatedBy.Kind)
	assert.Equal(t, "cursor", summary.Summary.CreatedBy.ClientName)
	assert.EqualValues(t, 1, summary.Summary.MCPLineageDepth)

	// A later status-only upsert (the normal reconcile path) must never erase the lineage: the
	// operator index is the only place slice 117 can count MCP-active runs from.
	_, err = h.opActor.UpsertRun(h.ctx, &run.UpsertRunReq{Summary: run.RunSummary{
		RunID:     h.runID,
		Namespace: run.DefaultNamespace,
		Status:    run.RunStatusRunning,
	}})
	require.NoError(t, err)
	inherited, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, inherited.Found)
	assert.Equal(t, session.CallerKindMCP, inherited.Summary.CreatedBy.Kind)
	assert.Equal(t, "cursor", inherited.Summary.CreatedBy.ClientName)
	assert.EqualValues(t, 1, inherited.Summary.MCPLineageDepth)
}

func TestRunActor_StartRunSingleUseRejectsReplay(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-115b-single-use")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": lineageWorkerPlan,
	})

	req := &run.StartRunReq{
		RunID:           h.runID,
		PlanBlobKey:     meta.Key,
		PlanSHA256:      meta.SHA256,
		CreatedBy:       session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
		MCPLineageDepth: 1,
		SingleUse:       true,
	}
	first, err := h.runClient.StartRun(h.ctx, req)
	require.NoError(t, err)
	require.True(t, first.Accepted, first.ErrorMessage)

	// The second redemption of the same ticket hits the same RunActor and is refused, which is the
	// only single-use authority in a multi-replica deployment.
	_, err = h.runClient.StartRun(h.ctx, req)
	require.ErrorIs(t, err, run.ErrRunConflict)

	// The regular POST /api/v1/runs path stays resumable: crash recovery must not turn into a 409.
	resumed, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	assert.True(t, resumed.Accepted, resumed.ErrorMessage)
}
