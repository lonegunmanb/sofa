package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDivergeReusedMergeUsesChildOwnedWorkBranch locks in the inherited-merge self-containment
// contract: a reused merge is anchored and registered under the child Run, so its seeded
// WorkBranch must also name the child-owned ref instead of the parent's ref.
func TestDivergeReusedMergeUsesChildOwnedWorkBranch(t *testing.T) {
	const src = `
source "project" {
  url = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "podman"
  image = "golang:1.25"
}
harness "copilot" {}
worker "one" {
  upstream = source.project
  model = "gpt-5"
  system_prompt = "one"
}
merge "sub" {
  upstream = source.project
  sandbox = sandbox.dev
  sources = [worker.one]
}
merge "top" {
  upstream = source.project
  sandbox = sandbox.dev
  sources = [merge.sub]
}
`
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()
	seedRun(t, store, backend, divergeSourceRunID, "default", buildTestSofaplanBytes(t, src), true)

	parentMergeRef := git.WorkBranchName(divergeSourceRunID, "merge.sub")
	parentWorkerRef := git.WorkBranchName(divergeSourceRunID, "worker.one")
	backend.runs[divergeSourceRunID].Nodes = []run.NodeRunSummary{
		{
			Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker",
			Status: run.StatusSucceeded, RepoURL: divergeRepoURL, CommitSHA: divergePlanSHA,
			WorkBranch: parentWorkerRef,
		},
		{
			Address: "merge.sub", CanonicalAddress: "merge.sub", Kind: "merge",
			Status: run.StatusSucceeded, RepoURL: divergeRepoURL, CommitSHA: divergeImplSHA,
			BaseSHA: divergePlanSHA, WorkBranch: parentMergeRef,
		},
		{
			Address: "merge.top", CanonicalAddress: "merge.top", Kind: "merge",
			Status: run.StatusFailed, RepoURL: divergeRepoURL, BaseSHA: divergePlanSHA,
			WorkBranch: git.WorkBranchName(divergeSourceRunID, "merge.top"),
		},
	}

	resp, body := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/merge.top/diverge", `{"base_mode":"base"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	require.Len(t, backend.startCalls, 1)
	child := backend.startCalls[0]
	childMergeRef := git.WorkBranchName(child.RunID, "merge.sub")
	childWorkerRef := git.WorkBranchName(child.RunID, "worker.one")
	require.NotEqual(t, parentMergeRef, childMergeRef)

	require.Contains(t, child.SeededNodes, "merge.sub")
	seededMerge := child.SeededNodes["merge.sub"]
	assert.Equal(t, childMergeRef, seededMerge.WorkBranch,
		"the inherited merge's downstream Git fetch must use the child-owned ref")
	assert.Equal(t, divergeImplSHA, seededMerge.CommitSHA)
	assert.Equal(t, "merge", seededMerge.Kind)
	require.NotNil(t, seededMerge.ReusedFrom)
	assert.Equal(t, divergeSourceRunID, seededMerge.ReusedFrom.SourceRunID)

	require.Contains(t, child.SeededNodes, "worker.one")
	assert.Equal(t, childWorkerRef, child.SeededNodes["worker.one"].WorkBranch,
		"every anchored reused node must project its child-owned work ref")

	assert.NotContains(t, child.SeededNodes, "merge.top", "the diverged target must re-execute")
	require.Contains(t, child.PinnedNodeBases, "merge.top")
	assert.Equal(t, divergePlanSHA, child.PinnedNodeBases["merge.top"].BaseSHA)

	calls := anchorer.snapshot()
	require.Len(t, calls, 1)
	require.Contains(t, calls[0].Specs, git.BranchAnchorSpec{CommitSHA: divergeImplSHA, TargetBranch: childMergeRef})
	assert.NotContains(t, calls[0].Specs, git.BranchAnchorSpec{CommitSHA: divergeImplSHA, TargetBranch: parentMergeRef})
	require.Contains(t, child.SeededLedgerEntries, git.BranchEntry{
		RepoURL: divergeRepoURL, Branch: childMergeRef, BaseSHA: divergeImplSHA,
		Kind: git.KindMergeBranch, OwnerNode: "merge.sub", Epoch: 1, Registered: true,
	})
	for _, entry := range child.SeededLedgerEntries {
		assert.NotEqual(t, parentMergeRef, entry.Branch, "child ledger must never adopt a parent-owned ref")
	}
}
