package domain

import (
	"strings"
	"testing"
	"time"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestResultUnknownAtUsesRetentionAndSkewCutoff(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	cutoff := int64(tasktypes.UnackedTerminalRetention - 2*tasktypes.MaxClockSkew)
	if ResultUnknownAt(0, issuedAt+cutoff) {
		t.Fatal("zero issuance time must not surface RESULT_UNKNOWN")
	}
	if ResultUnknownAt(issuedAt, issuedAt) {
		t.Fatal("same instant must not surface RESULT_UNKNOWN")
	}
	if ResultUnknownAt(issuedAt, issuedAt+cutoff-1) {
		t.Fatal("missing task before the retention cutoff must remain an ordinary failure")
	}
	if !ResultUnknownAt(issuedAt, issuedAt+cutoff) {
		t.Fatal("missing task at the retention cutoff must surface RESULT_UNKNOWN")
	}
	message := ResultUnknownMessage("")
	if !strings.Contains(message, "RESULT_UNKNOWN") {
		t.Fatalf("default RESULT_UNKNOWN message = %q", message)
	}
}

func admittedAt(nanos int64) State {
	candidate := mergetypes.CandidateTicket{
		RequestID:     "t1",
		RunID:         "r1",
		MergeNodeAddr: "merge.int",
		MergeEpoch:    2,
		TargetBranch:  "sofa/work/r1/merge.int",
	}
	state, _ := NewState().Admit("t1", "r1", "task-1", 7, candidate, false, nanos)
	state, _ = state.BeginSubmit("t1", nanos)
	return state
}

func TestTaskMissingHonorsSevenDayCutoff(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	cutoff := int64(tasktypes.UnackedTerminalRetention - 2*tasktypes.MaxClockSkew)

	early, _ := admittedAt(issuedAt).TaskMissing("t1", issuedAt+cutoff-1)
	if len(early.History) != 1 || early.History[0].Status != mergetypes.TicketStatusFailed {
		t.Fatalf("early missing history = %+v", early.History)
	}
	if strings.Contains(early.History[0].ErrorMessage, "RESULT_UNKNOWN") {
		t.Fatalf("early missing error unexpectedly marked RESULT_UNKNOWN: %q", early.History[0].ErrorMessage)
	}

	late, _ := admittedAt(issuedAt).TaskMissing("t1", issuedAt+cutoff)
	if len(late.History) != 1 || !strings.Contains(late.History[0].ErrorMessage, "RESULT_UNKNOWN") {
		t.Fatalf("late missing history must surface RESULT_UNKNOWN: %+v", late.History)
	}
}

func TestCancelMissingHonorsSevenDayCutoff(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	cutoff := int64(tasktypes.UnackedTerminalRetention - 2*tasktypes.MaxClockSkew)

	early, ok := admittedAt(issuedAt).TaskCancelMissing("t1", issuedAt+cutoff-1)
	if !ok {
		t.Fatal("TaskCancelMissing failed before cutoff")
	}
	if len(early.History) != 1 || early.History[0].Status != mergetypes.TicketStatusCancelled {
		t.Fatalf("early cancel-missing history = %+v", early.History)
	}
	if _, hasNotice := early.Notice("t1"); hasNotice {
		t.Fatal("fresh cancel-missing must not emit a terminal notice")
	}

	late, ok := admittedAt(issuedAt).TaskCancelMissing("t1", issuedAt+cutoff)
	if !ok {
		t.Fatal("TaskCancelMissing failed at cutoff")
	}
	if len(late.History) != 1 || late.History[0].Status != mergetypes.TicketStatusFailed ||
		!strings.Contains(late.History[0].ErrorMessage, "RESULT_UNKNOWN") {
		t.Fatalf("late cancel-missing history must surface RESULT_UNKNOWN: %+v", late.History)
	}
	if _, hasNotice := late.Notice("t1"); !hasNotice {
		t.Fatal("late cancel-missing must emit a durable terminal notice")
	}
}

func TestCancelTaskMissingHonorsSevenDayCutoff(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	cutoff := int64(tasktypes.UnackedTerminalRetention - 2*tasktypes.MaxClockSkew)

	early, ok := admittedAt(issuedAt).CancelMissing("t1", "cancelled by run", issuedAt+cutoff-1)
	if !ok {
		t.Fatal("CancelMissing failed before cutoff")
	}
	if len(early.History) != 1 || early.History[0].Status != mergetypes.TicketStatusCancelled {
		t.Fatalf("early cancel-missing history = %+v", early.History)
	}
	if _, hasNotice := early.Notice("t1"); hasNotice {
		t.Fatal("fresh cancel-missing must not emit a terminal notice")
	}

	late, ok := admittedAt(issuedAt).CancelMissing("t1", "cancelled by run", issuedAt+cutoff)
	if !ok {
		t.Fatal("CancelMissing failed at cutoff")
	}
	if len(late.History) != 1 || late.History[0].Status != mergetypes.TicketStatusFailed ||
		!strings.Contains(late.History[0].ErrorMessage, "RESULT_UNKNOWN") {
		t.Fatalf("late cancel-missing history must surface RESULT_UNKNOWN: %+v", late.History)
	}
	if _, hasNotice := late.Notice("t1"); !hasNotice {
		t.Fatal("late cancel-missing must emit a durable terminal notice")
	}
}

func TestBeginSubmitUsesLatestCompletedSameEpochIntegrationBase(t *testing.T) {
	t.Parallel()
	state := NewState()
	first := mergetypes.CandidateTicket{
		RequestID:     "t1",
		RunID:         "r1",
		MergeNodeAddr: "merge.int",
		MergeEpoch:    2,
		TargetBranch:  "sofa/work/r1/merge.int",
	}
	state, _ = state.Admit("t1", "r1", "task-1", 7, first, false, 100)
	state, _ = state.BeginSubmit("t1", 110)
	state, _ = state.AdoptCompleted("t1", Adoption{
		TaskID:     "task-1",
		Generation: 7,
		Terminal: &TerminalResult{
			TaskID:          "task-1",
			Generation:      7,
			Status:          model.TaskStatusSucceeded,
			MergeStatus:     "succeeded",
			TargetBranch:    first.TargetBranch,
			LatestTargetSHA: "2222222222222222222222222222222222222222",
		},
	}, 120)

	second := mergetypes.CandidateTicket{
		RequestID:     "t2",
		RunID:         "r1",
		MergeNodeAddr: "merge.int",
		MergeEpoch:    2,
		BasedSource:   "main",
		BaseSHA:       "1111111111111111111111111111111111111111",
		TargetBranch:  "sofa/work/r1/merge.int",
	}
	state, _ = state.Admit("t2", "r1", "task-2", 8, second, false, 130)
	state, ok := state.BeginSubmit("t2", 140)
	if !ok {
		t.Fatal("BeginSubmit failed")
	}
	ticket, _ := state.Ticket("t2")
	if ticket.Candidate.BasedSource != first.TargetBranch {
		t.Fatalf("BasedSource = %q, want %q", ticket.Candidate.BasedSource, first.TargetBranch)
	}
	if ticket.Candidate.BaseSHA != "2222222222222222222222222222222222222222" {
		t.Fatalf("BaseSHA = %q, want previous integrated tip", ticket.Candidate.BaseSHA)
	}
}

func TestAdoptReworkFallsBackToMergedCommitSHAForTargetTip(t *testing.T) {
	t.Parallel()
	state, _ := admittedState(t)
	state, ok := state.AdoptCompleted("t1", Adoption{
		TaskID:     "task-1",
		Generation: 7,
		Terminal: &TerminalResult{
			TaskID:          "task-1",
			Generation:      7,
			Status:          model.TaskStatusFailed,
			MergeStatus:     string(runner.MergeStatusReworkSource),
			MergedCommitSHA: "3333333333333333333333333333333333333333",
			FailureReport:   "merge conflict",
		},
	}, 150)
	if !ok {
		t.Fatal("AdoptCompleted failed")
	}
	if state.LatestTargetSHA != "3333333333333333333333333333333333333333" {
		t.Fatalf("latest target tip = %q, want merged commit fallback", state.LatestTargetSHA)
	}
	if len(state.History) != 1 || state.History[0].LatestTargetSHA != state.LatestTargetSHA {
		t.Fatalf("history target tip = %+v", state.History)
	}
	notice, ok := state.Notice("t1")
	if !ok || notice.Result.LatestTargetSHA != state.LatestTargetSHA {
		t.Fatalf("notice target tip = %+v (ok=%v)", notice, ok)
	}
}
