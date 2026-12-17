package domain

import (
	"testing"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestTaskBackedLifecycleIsDeterministicAndPure(t *testing.T) {
	state := NewState()
	candidate := mergetypes.CandidateTicket{
		RequestID:     "t1",
		RunID:         "r1",
		MergeNodeAddr: "merge.int",
		MergeEpoch:    2,
		TargetBranch:  "sofa/work/r1/merge.int",
	}
	state, admitted := state.Admit("t1", "r1", "task-1", 7, candidate, false, 100)
	if !admitted {
		t.Fatal("ticket was not admitted")
	}
	state, ok := state.BeginSubmit("t1", 110)
	if !ok || state.InFlight != "t1" {
		t.Fatalf("BeginSubmit failed: ok=%v in_flight=%q", ok, state.InFlight)
	}
	state, _ = state.BeginSubmit("t1", 999)
	if state.InFlight == "" {
		t.Fatal("ticket lost its in-flight slot")
	}
	ticket, _ := state.Ticket("t1")
	if ticket.TaskID != "task-1" || ticket.TaskGeneration != 7 || ticket.TaskIssuedAt != 110 {
		t.Fatalf("ticket identity drifted: %+v", ticket)
	}
	state, _ = state.SubmitAccepted("t1", model.TaskStatusQueued, 120)
	state, _ = state.TaskPending("t1", model.TaskStatusRunning, 130)
	state, _ = state.TaskTerminal("t1", model.TaskStatusSucceeded, "ckpt/key", 140)
	adoption := Adoption{
		TaskID:            "task-1",
		Generation:        7,
		CheckpointBlobKey: "ckpt/key",
		Terminal: &TerminalResult{
			TaskID:          "task-1",
			Generation:      7,
			Status:          model.TaskStatusSucceeded,
			MergeStatus:     "succeeded",
			TargetBranch:    candidate.TargetBranch,
			LatestTargetSHA: "sha-merged",
			MergedCommitSHA: "sha-merged",
		},
		ArtifactPin: &ArtifactPin{Holder: "merge.terminal:t1", TaskID: "task-1", Generation: 7},
	}
	state, ok = state.AdoptCompleted("t1", adoption, 150)
	if !ok {
		t.Fatal("AdoptCompleted failed")
	}
	if _, exists := state.Ticket("t1"); exists {
		t.Fatal("adopted ticket must leave the active map")
	}
	if len(state.AckObligations) != 1 || state.AckObligations["t1"].TaskID != "task-1" {
		t.Fatalf("ack obligation missing: %+v", state.AckObligations)
	}
	if state.ArtifactPins["t1"].Holder != "merge.terminal:t1" {
		t.Fatalf("artifact pin missing: %+v", state.ArtifactPins)
	}
	if state.LatestTargetSHA != "sha-merged" {
		t.Fatalf("latest target not advanced: %q", state.LatestTargetSHA)
	}
	state, ok = state.AckAccepted("t1", 160)
	if !ok || len(state.AckObligations) != 0 {
		t.Fatalf("AckAccepted failed: ok=%v obligations=%d", ok, len(state.AckObligations))
	}
}

func admittedState(t *testing.T) (State, mergetypes.CandidateTicket) {
	t.Helper()
	candidate := mergetypes.CandidateTicket{
		RequestID:     "t1",
		RunID:         "r1",
		MergeNodeAddr: "merge.int",
		MergeEpoch:    2,
		TargetBranch:  "sofa/work/r1/merge.int",
	}
	state, admitted := NewState().Admit("t1", "r1", "task-1", 7, candidate, false, 100)
	if !admitted {
		t.Fatal("ticket was not admitted")
	}
	state, _ = state.BeginSubmit("t1", 110)
	return state, candidate
}

func TestAdoptReworkAdvancesTargetTipAndNotice(t *testing.T) {
	state, _ := admittedState(t)
	state, ok := state.AdoptCompleted("t1", Adoption{
		TaskID:     "task-1",
		Generation: 7,
		Terminal: &TerminalResult{
			TaskID:          "task-1",
			Generation:      7,
			Status:          model.TaskStatusFailed,
			MergeStatus:     string(runner.MergeStatusReworkSource),
			LatestTargetSHA: "sha-rework",
			FailureReport:   "conflict",
		},
	}, 150)
	if !ok {
		t.Fatal("AdoptCompleted failed")
	}
	if state.LatestTargetSHA != "sha-rework" {
		t.Fatalf("latest target tip = %q, want sha-rework", state.LatestTargetSHA)
	}
	if len(state.History) != 1 || state.History[0].LatestTargetSHA != "sha-rework" {
		t.Fatalf("history target tip = %+v", state.History)
	}
	notice, ok := state.Notice("t1")
	if !ok || notice.Result.LatestTargetSHA != "sha-rework" {
		t.Fatalf("notice target tip = %+v (ok=%v)", notice, ok)
	}
}

func TestAdoptSuccessFallsBackToMergedCommitSHA(t *testing.T) {
	state, _ := admittedState(t)
	state, ok := state.AdoptCompleted("t1", Adoption{
		TaskID:     "task-1",
		Generation: 7,
		Terminal: &TerminalResult{
			TaskID:          "task-1",
			Generation:      7,
			Status:          model.TaskStatusSucceeded,
			MergeStatus:     "succeeded",
			MergedCommitSHA: "sha-merged-only",
		},
	}, 150)
	if !ok {
		t.Fatal("AdoptCompleted failed")
	}
	if state.LatestTargetSHA != "sha-merged-only" {
		t.Fatalf("latest target tip = %q, want sha-merged-only", state.LatestTargetSHA)
	}
	if len(state.History) != 1 || state.History[0].LatestTargetSHA != "sha-merged-only" {
		t.Fatalf("history target tip = %+v", state.History)
	}
}

func TestEnsureNoticeReconstructsEvictedNotice(t *testing.T) {
	state, _ := admittedState(t)
	state, ok := state.AdoptCompleted("t1", Adoption{
		TaskID:     "task-1",
		Generation: 7,
		Terminal: &TerminalResult{
			TaskID:          "task-1",
			Generation:      7,
			Status:          model.TaskStatusSucceeded,
			MergeStatus:     "succeeded",
			LatestTargetSHA: "sha-target",
		},
	}, 150)
	if !ok {
		t.Fatal("AdoptCompleted failed")
	}
	state.Notices = nil
	state, changed := state.EnsureNotice("t1")
	if !changed {
		t.Fatal("EnsureNotice did not record reconstructed notice")
	}
	notice, ok := state.Notice("t1")
	if !ok || notice.Result.LatestTargetSHA != "sha-target" {
		t.Fatalf("reconstructed notice = %+v (ok=%v)", notice, ok)
	}
	state, changed = state.EnsureNotice("t1")
	if changed {
		t.Fatal("EnsureNotice must be idempotent")
	}
	state.Notices = nil
	notice, ok = state.NoticeFor("t1")
	if !ok || notice.Result.LatestTargetSHA != "sha-target" {
		t.Fatalf("history reconstruction = %+v (ok=%v)", notice, ok)
	}
}
