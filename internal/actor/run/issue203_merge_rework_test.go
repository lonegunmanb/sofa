package run_test

import (
	"fmt"
	"strings"
	"testing"

	mergedomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/require"
)

const (
	issue203Merge  = "merge.integrate"
	issue203Source = "worker.a"
	issue203Report = "Gatekeeper \"unit\" failed:\n- command: go test ./...\n- exit_code: 1 (expected 0, timed_out=false)\n- stderr:\nFAIL: TestIntegration"
)

func TestIssue203_DefaultMergeReworkBudget(t *testing.T) {
	t.Parallel()
	// Four sources distinguish a finite default of three from the old branch count.
	hcl := strings.Replace(mergeReworkStaticTripleHCL(""), "merge \"integrate\" {", `worker "d" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "D"
}

merge "integrate" {`, 1)
	h := startIssue203Merge(t, strings.Replace(hcl, "[worker.a, worker.b, worker.c]", "[worker.a, worker.b, worker.c, worker.d]", 1))
	for epoch := uint64(1); epoch <= 4; epoch++ {
		issue203Complete(t, h, issue203Source, shaW1)
		notice := issue203Notice(t, h, issue203Source, epoch, shaMerge, "rebase conflict")
		resp := issue203Deliver(t, h, notice)
		if epoch <= 3 {
			require.Equal(t, run.RunStatusRunning, resp.RunStatus)
			require.Equal(t, epoch+1, h.nodeCtrl.snapshot(h.runID, issue203Source).epoch)
			continue
		}
		require.Equal(t, run.RunStatusFailed, resp.RunStatus)
		issue203AssertFailed(t, h, 3, "max_reworks (3)")
		before := h.nodeCtrl.snapshot(h.runID, issue203Source)
		require.Equal(t, epoch, before.epoch)
		require.Len(t, before.advanceCalls, 3)
		issue203Deliver(t, h, notice)
		issue203AssertFailed(t, h, 3, "max_reworks (3)")
		require.Equal(t, before, h.nodeCtrl.snapshot(h.runID, issue203Source))
	}
}

func TestIssue203_RepeatedGateFailureCircuits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, candidateSHA, targetSHA, report string
		interveningConflict, circuit          bool
	}{
		{name: "identical", candidateSHA: shaW1, targetSHA: shaMerge, report: issue203Report, circuit: true},
		{name: "changed_candidate", candidateSHA: shaW2, targetSHA: shaMerge, report: issue203Report},
		{name: "changed_target", candidateSHA: shaW1, targetSHA: shaMerge2, report: issue203Report},
		{name: "changed_failure", candidateSHA: shaW1, targetSHA: shaMerge, report: issue203Report + " differently"},
		{name: "intervening_conflict", candidateSHA: shaW1, targetSHA: shaMerge, report: issue203Report, interveningConflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startIssue203Merge(t, mergeReworkStaticTripleHCL("  max_reworks = 8\n"))
			issue203Complete(t, h, issue203Source, shaW1)
			first := issue203Notice(t, h, issue203Source, 1, shaMerge, issue203Report)
			require.Equal(t, run.RunStatusRunning, issue203Deliver(t, h, first).RunStatus)
			require.True(t, issue203Deliver(t, h, first).IgnoredStale)

			epoch := uint64(2)
			if tc.interveningConflict {
				issue203Complete(t, h, issue203Source, shaW1)
				conflict := issue203Notice(t, h, issue203Source, epoch, shaMerge, "rebase conflict")
				require.Equal(t, run.RunStatusRunning, issue203Deliver(t, h, conflict).RunStatus)
				epoch++
			}
			issue203Complete(t, h, issue203Source, tc.candidateSHA)
			issue203Complete(t, h, "worker.b", shaW3)
			h.rebuildColdRunActor(t)
			next := issue203Notice(t, h, issue203Source, epoch, tc.targetSHA, tc.report)
			resp := issue203Deliver(t, h, next)
			if !tc.circuit {
				require.Equal(t, run.RunStatusRunning, resp.RunStatus)
				require.Equal(t, epoch+1, h.nodeCtrl.snapshot(h.runID, issue203Source).epoch)
				return
			}
			require.Equal(t, run.RunStatusFailed, resp.RunStatus)
			issue203AssertFailed(t, h, 1, "repeated identical merge gatekeeper failure")
			issue203Deliver(t, h, next)
			// A queued sibling may still report after the merge is terminal.
			issue203Deliver(t, h, issue203Notice(t, h, "worker.b", 1, shaMerge, issue203Report))
			issue203AssertFailed(t, h, 1, "repeated identical merge gatekeeper failure")
			for _, addr := range []string{issue203Source, "worker.b"} {
				require.Equal(t, run.StatusSucceeded, h.nodeCtrl.snapshot(h.runID, addr).status, addr)
			}
			require.Len(t, h.nodeCtrl.snapshot(h.runID, issue203Source).advanceCalls, 1)
			require.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.b").advanceCalls)
		})
	}
}

func startIssue203Merge(t *testing.T, hcl string) *runHarness {
	t.Helper()
	h := newRunHarness(t, "run-issue203")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": hcl})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	return h
}

func issue203Complete(t *testing.T, h *runHarness, addr, sha string) {
	t.Helper()
	h.completeNode(t, addr, git.WorkBranchName(h.runID, addr), sha, nil)
	h.pumpReconcile(t)
}

func issue203Notice(t *testing.T, h *runHarness, addr string, epoch uint64, tip, report string) merge.MergeCandidateNotification {
	t.Helper()
	for _, req := range h.mergeCtrl.enqueuedSnapshots() {
		if req.SourceNodeAddr == addr && req.SourceEpoch == epoch {
			id := fmt.Sprintf("%s:%d", addr, epoch)
			state := mergedomain.State{History: []merge.CandidateTicket{{
				RequestID: id, RunID: h.runID, MergeNodeAddr: issue203Merge, MergeEpoch: req.MergeEpoch,
				SourceNodeAddr: addr, SourceEpoch: epoch, CandidateBranch: req.CandidateBranch,
				CandidateCommitSHA: req.CandidateCommitSHA, TargetBranch: git.WorkBranchName(h.runID, issue203Merge),
				LatestTargetSHA: tip, Status: merge.TicketStatusReworkRequired, ErrorMessage: report,
			}}}
			notice, ok := state.NoticeFor(id)
			require.True(t, ok)
			return notice.Notification("", 0)
		}
	}
	t.Fatalf("merge candidate was not enqueued for %s at epoch %d", addr, epoch)
	return merge.MergeCandidateNotification{}
}

func issue203Deliver(t *testing.T, h *runHarness, notice merge.MergeCandidateNotification) *run.OnMergeCandidateResultResp {
	t.Helper()
	resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &notice)
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)
	h.pumpReconcile(t)
	return resp
}

func issue203AssertFailed(t *testing.T, h *runHarness, count int, diagnostic string) {
	t.Helper()
	st := loadPersistedRunStateMap(t, h.runSM)
	require.Equal(t, string(run.RunStatusFailed), st["status"])
	rec := persistedNodeRecord(t, st, issue203Merge)
	require.Equal(t, string(run.StatusFailed), rec["status"])
	require.Contains(t, rec["error_message"], diagnostic)
	require.Equal(t, map[string]any{issue203Source: float64(count)}, rec["rework_counts"])
}

func TestIssue203_GateFailureCircuitsFromRecoveredTicket(t *testing.T) {
	t.Parallel()
	h := startIssue203Merge(t, mergeReworkStaticTripleHCL("  max_reworks = 8\n"))
	issue203Complete(t, h, issue203Source, shaW1)
	first := issue203Notice(t, h, issue203Source, 1, shaMerge, issue203Report)
	require.Equal(t, run.RunStatusRunning, issue203Deliver(t, h, first).RunStatus)

	// The enqueue response can recover a previously settled ticket before its outbox callback.
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.enqueueHook = func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool) {
		if req.SourceNodeAddr != issue203Source || req.SourceEpoch != 2 {
			return nil, nil, false
		}
		return &merge.EnqueueCandidateResp{Accepted: true, Deduplicated: true, Ticket: merge.CandidateTicket{
			RequestID: "worker.a:2", RunID: req.RunID, MergeNodeAddr: req.MergeNodeAddr, MergeEpoch: req.MergeEpoch,
			SourceNodeAddr: req.SourceNodeAddr, SourceEpoch: req.SourceEpoch, CandidateCommitSHA: req.CandidateCommitSHA,
			TargetBranch: first.Result.TargetBranch, LatestTargetSHA: shaMerge,
			Status: merge.TicketStatusReworkRequired, ErrorMessage: issue203Report,
		}}, nil, true
	}
	h.mergeCtrl.mu.Unlock()
	issue203Complete(t, h, issue203Source, shaW1)
	issue203AssertFailed(t, h, 1, "repeated identical merge gatekeeper failure")
	source := h.nodeCtrl.snapshot(h.runID, issue203Source)
	require.Equal(t, uint64(2), source.epoch)
	require.Equal(t, run.StatusSucceeded, source.status)
	require.Len(t, source.advanceCalls, 1)
}

func TestIssue203_LateEnqueueReplyDoesNotReplayGateFailure(t *testing.T) {
	t.Parallel()
	h := startIssue203Merge(t, mergeReworkStaticTripleHCL("  max_reworks = 1\n"))
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.enqueueHook = func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool) {
		if req.SourceNodeAddr != issue203Source || req.SourceEpoch != 1 {
			return nil, nil, false
		}
		ticket := merge.CandidateTicket{
			RequestID: "worker.a:1", RunID: req.RunID, MergeNodeAddr: req.MergeNodeAddr, MergeEpoch: req.MergeEpoch,
			SourceNodeAddr: req.SourceNodeAddr, SourceEpoch: req.SourceEpoch, CandidateCommitSHA: req.CandidateCommitSHA,
			TargetBranch: git.WorkBranchName(h.runID, issue203Merge), LatestTargetSHA: shaMerge,
			Status: merge.TicketStatusReworkRequired, ErrorMessage: issue203Report,
		}
		state := mergedomain.State{History: []merge.CandidateTicket{ticket}}
		notice, ok := state.NoticeFor(ticket.RequestID)
		require.True(t, ok)
		wire := notice.Notification("", 0)
		resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &wire)
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.Equal(t, uint64(2), h.nodeCtrl.snapshot(h.runID, issue203Source).epoch)
		return &merge.EnqueueCandidateResp{Accepted: true, Deduplicated: true, Ticket: ticket}, nil, true
	}
	h.mergeCtrl.mu.Unlock()
	issue203Complete(t, h, issue203Source, shaW1)
	st := loadPersistedRunStateMap(t, h.runSM)
	require.Equal(t, string(run.RunStatusRunning), st["status"])
	rec := persistedNodeRecord(t, st, issue203Merge)
	require.Equal(t, map[string]any{issue203Source: float64(1)}, rec["rework_counts"])
	require.Len(t, h.nodeCtrl.snapshot(h.runID, issue203Source).advanceCalls, 1)
}
