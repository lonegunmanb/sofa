package run_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
)

type prefixSweepListCall struct {
	repoURL  string
	prefixes []string
}

type prefixSweepFakeGitAdapter struct {
	*batchDeleteFakeGitAdapter
	mu             sync.Mutex
	branchesByRepo map[string][]string
	listErr        error
	listCalls      []prefixSweepListCall
}

func (g *prefixSweepFakeGitAdapter) ListRemoteBranchesWithPrefix(
	_ context.Context, repoURL string, prefixes []string, _ git.AuthConfig,
) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listCalls = append(g.listCalls, prefixSweepListCall{
		repoURL:  repoURL,
		prefixes: slices.Clone(prefixes),
	})
	if g.listErr != nil {
		return nil, g.listErr
	}
	return slices.Clone(g.branchesByRepo[git.NormalizeRepoURL(repoURL)]), nil
}

func (g *prefixSweepFakeGitAdapter) calls() []prefixSweepListCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]prefixSweepListCall, 0, len(g.listCalls))
	for _, call := range g.listCalls {
		out = append(out, prefixSweepListCall{repoURL: call.repoURL, prefixes: slices.Clone(call.prefixes)})
	}
	return out
}

func (g *prefixSweepFakeGitAdapter) setListErr(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listErr = err
}

func deletedBranchNames(targets []git.BranchTarget) []string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.Branch)
	}
	return names
}

func TestRunActorDeleteRunSweepsUnregisteredCheckpointAndCandidateBranches(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const (
			runID  = "run-delete-prefix-sweep"
			repoA  = "https://github.com/example/sofa.git"
			repoB  = "https://github.com/example/other.git"
			baseBS = "main"
		)
		h := startSingleWorkerRun(t, runID)
		ledgerBranch := git.WorkBranchName(runID, "worker.build")
		registerDeleteTestBranch(t, h, "worker.build", repoB, ledgerBranch)

		ckptLeftover := "sofa/ckpt/" + runID + "/worker.build/g1-a1/e1"
		candidateLeftover := "sofa/candidate/" + runID + "/worker.build/g1-a1/e1"
		siblingRunBranch := "sofa/ckpt/" + runID + "0/worker.build/g1-a1/e1"
		unrelatedPrefixBranch := "sofa/work/" + runID + "/worker.build"

		adapter := &prefixSweepFakeGitAdapter{
			batchDeleteFakeGitAdapter: &batchDeleteFakeGitAdapter{fakeGitAdapter: h.gitAdapter, failCall: -1},
			branchesByRepo: map[string][]string{
				git.NormalizeRepoURL(repoA): {
					candidateLeftover,
					ckptLeftover,
					siblingRunBranch,
					unrelatedPrefixBranch,
					baseBS,
				},
			},
		}
		h.rebindGitAdapter(t, adapter)

		before, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		for _, entry := range before.Ledger.Entries {
			assert.NotEqual(t, ckptLeftover, entry.Branch, "fixture precondition: leftover checkpoint must not be in ledger")
			assert.NotEqual(t, candidateLeftover, entry.Branch, "fixture precondition: leftover candidate must not be in ledger")
		}

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.True(t, resp.Deleted, resp.ErrorMessage)

		deleted := deletedBranchNames(resp.DeletedBranches)
		assert.Contains(t, deleted, ckptLeftover)
		assert.Contains(t, deleted, candidateLeftover)
		assert.Contains(t, deleted, ledgerBranch)
		assert.NotContains(t, deleted, siblingRunBranch)
		assert.NotContains(t, deleted, unrelatedPrefixBranch)
		assert.NotContains(t, deleted, baseBS)

		foundSourceRepo := false
		for _, call := range adapter.calls() {
			if git.NormalizeRepoURL(call.repoURL) != git.NormalizeRepoURL(repoA) {
				continue
			}
			foundSourceRepo = true
			assert.ElementsMatch(t, []string{
				"sofa/ckpt/" + runID + "/",
				"sofa/candidate/" + runID + "/",
			}, call.prefixes)
		}
		assert.True(t, foundSourceRepo, "source-only repo from sourceAuthByRepo must be swept")

		foundSourceDelete := false
		for _, call := range adapter.batchCalls() {
			if git.NormalizeRepoURL(call.repoURL) != git.NormalizeRepoURL(repoA) {
				continue
			}
			foundSourceDelete = true
			assert.Contains(t, call.branches, ckptLeftover)
			assert.Contains(t, call.branches, candidateLeftover)
			assert.NotContains(t, call.branches, siblingRunBranch)
			assert.NotContains(t, call.branches, unrelatedPrefixBranch)
			assert.NotContains(t, call.branches, baseBS)
		}
		assert.True(t, foundSourceDelete)

		after, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		assert.Equal(t, run.RunStatusDeleted, after.Status)
	})
}

func TestRunActorDeleteRunPrefixSweepNeverDeletesProtectedOrPreservedBranches(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const (
			runID = "run-delete-prefix-protected"
			repo  = "https://github.com/example/sofa.git"
		)
		protectedBranch := "sofa/ckpt/" + runID + "/protected/g1-a1/e1"
		preservedBranch := "sofa/candidate/" + runID + "/preserved/g1-a1/e1"
		sweptBranch := "sofa/ckpt/" + runID + "/swept/g1-a1/e1"

		h := newRunHarness(t, runID)
		planHCL := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = %q
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}

preserve "keep" {
  url    = %q
  branch = %q
}
`, repo, protectedBranch, repo, preservedBranch)
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": planHCL,
		})
		_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		require.NoError(t, err)

		adapter := &prefixSweepFakeGitAdapter{
			batchDeleteFakeGitAdapter: &batchDeleteFakeGitAdapter{fakeGitAdapter: h.gitAdapter, failCall: -1},
			branchesByRepo: map[string][]string{
				git.NormalizeRepoURL(repo): {protectedBranch, preservedBranch, sweptBranch},
			},
		}
		h.rebindGitAdapter(t, adapter)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.True(t, resp.Deleted, resp.ErrorMessage)

		deleted := deletedBranchNames(resp.DeletedBranches)
		assert.Contains(t, deleted, sweptBranch)
		assert.NotContains(t, deleted, protectedBranch, "protected source branch must never be swept")
		assert.NotContains(t, deleted, preservedBranch, "preserved branch must never be swept")
		for _, call := range adapter.batchCalls() {
			assert.Contains(t, call.branches, sweptBranch)
			assert.NotContains(t, call.branches, protectedBranch)
			assert.NotContains(t, call.branches, preservedBranch)
		}
	})
}

func TestRunActorDeleteRunPrefixSweepFailureKeepsRunNotDeletedAndRetryable(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const (
			runID = "run-delete-prefix-fail"
			repo  = "https://github.com/example/sofa.git"
		)
		h := startSingleWorkerRun(t, runID)
		leftover := "sofa/ckpt/" + runID + "/worker.build/g1-a1/e1"
		adapter := &prefixSweepFakeGitAdapter{
			batchDeleteFakeGitAdapter: &batchDeleteFakeGitAdapter{fakeGitAdapter: h.gitAdapter, failCall: -1},
			branchesByRepo: map[string][]string{
				git.NormalizeRepoURL(repo): {leftover},
			},
			listErr: errors.New("simulated prefix listing failure"),
		}
		h.rebindGitAdapter(t, adapter)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		assert.False(t, resp.Deleted)
		assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)
		assert.Contains(t, resp.ErrorMessage, "list remote branches")
		assert.NotEqual(t, run.RunStatusDeleted, resp.Status)

		state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		assert.NotEqual(t, run.RunStatusDeleted, state.Status, "failed prefix sweep must never mark the run DELETED")
		assert.Empty(t, adapter.batchCalls(), "no branches may be deleted after the prefix sweep fails")

		adapter.setListErr(nil)
		retryResp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.True(t, retryResp.Deleted, retryResp.ErrorMessage)
		assert.Contains(t, deletedBranchNames(retryResp.DeletedBranches), leftover)
	})
}
