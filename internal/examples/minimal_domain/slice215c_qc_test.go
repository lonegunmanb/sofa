package minimaldomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	qcSHAa = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	qcSHAb = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func qcDiary() checkpoint.DiaryInput {
	return checkpoint.DiaryInput{Completed: []string{"done"}, NextSteps: []string{"next"}}
}

func qcActor() *nodeActor {
	return newLocalNodeActor(&miniDispatcher{}, &miniRunNotifier{}, "r", "worker.a", "qc-worker", "qc-app")
}

func TestSlice215cQCMatrixRerunAndRework(t *testing.T) {
	ctx := context.Background()
	t.Run("rerun/retry-and-clean-state", func(t *testing.T) {
		actor := qcActor()
		begin, err := actor.BeginCheckpoint(ctx, &run.BeginCheckpointReq{
			Epoch: 1, Branch: "sofa/ckpt/r/fixture/e1", InitialSHA: qcSHAa, Diary: qcDiary(),
		})
		if err != nil || begin.Seq != 1 || begin.ErrorCode != "" {
			t.Fatalf("begin checkpoint: %+v err=%v", begin, err)
		}
		if resp, _ := actor.AppendFinalSHA(ctx, &run.AppendFinalSHAReq{Epoch: 1, Seq: 1, FinalSHA: qcSHAa}); !resp.OK {
			t.Fatalf("append final sha failed: %+v", resp)
		}
		if resp, _ := actor.CompleteCheckpoint(ctx, &run.CompleteCheckpointReq{Epoch: 1, Seq: 1, FinalSHA: qcSHAa}); !resp.OK {
			t.Fatalf("complete checkpoint failed: %+v", resp)
		}
		if resp, _ := actor.SaveQCLedgerSnapshot(ctx, &run.SaveQCLedgerSnapshotReq{Epoch: 1, Snapshot: []byte(`{"issues":[]}`)}); !resp.OK {
			t.Fatalf("save qc ledger failed: %+v", resp)
		}
		if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
			ID: "old", Message: "old guidance", Target: "worker",
		}); err != nil {
			t.Fatalf("enqueue old guidance: %v", err)
		}
		raised, err := actor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{
			CardID: "old-card", TrapType: "human", Prompt: "Approve?",
			TrapOptions: []run.TrapOption{{ID: "yes", Label: "yes"}},
		})
		if err != nil || !raised.Accepted {
			t.Fatalf("raise card: %+v err=%v", raised, err)
		}
		old := actor.conversation[0].TimelineSeq

		for attempt := 0; attempt < 2; attempt++ {
			resp, err := actor.ResetForRerun(ctx, &run.ResetForRerunReq{
				RerunSequence: 17, ClearConversation: true, Reason: "fresh guidance", ClearInterjections: false,
			})
			if err != nil || resp.Epoch != 2 || resp.Status != run.StatusPending {
				t.Fatalf("reset attempt %d: %+v err=%v", attempt, resp, err)
			}
		}
		state, _ := actor.GetState(ctx, &run.GetNodeStateReq{})
		if len(state.Checkpoints) != 0 || len(state.PendingInterjections) != 0 || (state.Outcome != nil && len(state.Outcome.Artifacts) != 0) {
			t.Fatalf("reset did not clear checkpoint/queue: %+v", state)
		}
		if len(state.DecisionCards) != 1 || state.DecisionCards[0].Status != run.DecisionStatusInvalidated {
			t.Fatalf("reset did not invalidate card: %+v", state.DecisionCards)
		}
		fresh := 0
		var freshSeq uint64
		for _, entry := range state.Conversation {
			if entry.Text == "old guidance" && !entry.Archived {
				t.Fatalf("old guidance was not archived: %+v", entry)
			}
			if entry.Text == "fresh guidance" && !entry.Archived {
				fresh++
				freshSeq = entry.TimelineSeq
			}
		}
		if fresh != 1 || freshSeq <= old {
			t.Fatalf("fresh guidance count=%d seq=%d old=%d conversation=%+v", fresh, freshSeq, old, state.Conversation)
		}
		if state.PendingUnrepliedHumanCount != 1 {
			t.Fatalf("unreplied count = %d, want 1", state.PendingUnrepliedHumanCount)
		}
		if ledger, _ := actor.LoadQCLedgerSnapshot(ctx, &run.LoadQCLedgerSnapshotReq{}); len(ledger.Snapshot) != 0 {
			t.Fatalf("reset did not clear qc ledger: %s", ledger.Snapshot)
		}
	})

	t.Run("rework/advance-expected-epoch", func(t *testing.T) {
		actor := qcActor()
		resp, err := actor.AdvanceForRework(ctx, &run.AdvanceForReworkReq{ExpectedEpoch: 1})
		if err != nil || resp.Epoch != 1 {
			t.Fatalf("already-reached epoch advanced: %+v err=%v", resp, err)
		}
		resp, err = actor.AdvanceForRework(ctx, &run.AdvanceForReworkReq{ExpectedEpoch: 2})
		if err != nil || resp.Epoch != 2 || resp.Status != run.StatusPending {
			t.Fatalf("advance to epoch 2: %+v err=%v", resp, err)
		}
		resp, err = actor.AdvanceForRework(ctx, &run.AdvanceForReworkReq{ExpectedEpoch: 2})
		if err != nil || resp.Epoch != 2 {
			t.Fatalf("retry advanced epoch: %+v err=%v", resp, err)
		}
	})
}

func TestSlice215cQCMatrixCheckpointFencingAndBranches(t *testing.T) {
	ctx := context.Background()
	actor := qcActor()
	begin, err := actor.BeginCheckpoint(ctx, &run.BeginCheckpointReq{
		Epoch: 1, Branch: "sofa/ckpt/r/fixture/e1", InitialSHA: qcSHAa, Diary: qcDiary(),
	})
	if err != nil || begin.Seq != 1 || begin.ErrorCode != "" {
		t.Fatalf("begin checkpoint: %+v err=%v", begin, err)
	}
	if resp, _ := actor.AppendFinalSHA(ctx, &run.AppendFinalSHAReq{Epoch: 1, Seq: 1, FinalSHA: qcSHAa}); !resp.OK {
		t.Fatalf("append final sha failed: %+v", resp)
	}
	mismatch, _ := actor.CompleteCheckpoint(ctx, &run.CompleteCheckpointReq{Epoch: 1, Seq: 1, FinalSHA: qcSHAb})
	if mismatch.OK || mismatch.ErrorCode != "CONFLICT" {
		t.Fatalf("mismatched completion = %+v, want CONFLICT", mismatch)
	}
	state, _ := actor.GetState(ctx, &run.GetNodeStateReq{})
	if len(state.Checkpoints) != 1 || state.Checkpoints[0].Status != checkpoint.StatusPending || state.Checkpoints[0].FinalSHA != qcSHAa {
		t.Fatalf("mismatched completion mutated checkpoint: %+v", state.Checkpoints)
	}
	if resp, _ := actor.AdvanceForRework(ctx, &run.AdvanceForReworkReq{ExpectedEpoch: 2}); resp.Epoch != 2 {
		t.Fatalf("advance expected epoch 2 got %+v", resp)
	}
	if resp, _ := actor.AppendFinalSHA(ctx, &run.AppendFinalSHAReq{Epoch: 2, Seq: 1, FinalSHA: qcSHAb}); resp.OK || !resp.StaleEpoch {
		t.Fatalf("cross-epoch append = %+v, want stale", resp)
	}
	if resp, _ := actor.CompleteCheckpoint(ctx, &run.CompleteCheckpointReq{Epoch: 2, Seq: 1, FinalSHA: qcSHAb}); resp.OK || !resp.StaleEpoch {
		t.Fatalf("cross-epoch complete = %+v, want stale", resp)
	}
	state, _ = actor.GetState(ctx, &run.GetNodeStateReq{})
	if state.Checkpoints[0].Status != checkpoint.StatusPending || state.Checkpoints[0].FinalSHA != qcSHAa {
		t.Fatalf("cross-epoch write mutated checkpoint: %+v", state.Checkpoints)
	}

	fresh := qcActor()
	if resp, _ := fresh.RegisterWorkBranch(ctx, &run.RegisterWorkBranchReq{Epoch: 0, RepoURL: "repo", Branch: "sofa/work/r/a", BaseSHA: qcSHAa}); resp.OK {
		t.Fatalf("epoch-zero branch registration succeeded: %+v", resp)
	}
	if resp, _ := fresh.RegisterWorkBranch(ctx, &run.RegisterWorkBranchReq{Epoch: 1, RepoURL: "repo", Branch: "", BaseSHA: qcSHAa}); resp.OK || resp.ErrorCode != "INVALID_INPUT" {
		t.Fatalf("empty branch registration = %+v, want INVALID_INPUT", resp)
	}
	if resp, _ := fresh.RegisterWorkBranch(ctx, &run.RegisterWorkBranchReq{Epoch: 1, RepoURL: "repo", Branch: "sofa/work/r/a", BaseSHA: "short"}); resp.OK || resp.ErrorCode != "INVALID_BASE_SHA" {
		t.Fatalf("invalid sha registration = %+v, want INVALID_BASE_SHA", resp)
	}
	if resp, _ := fresh.RegisterWorkBranch(ctx, &run.RegisterWorkBranchReq{Epoch: 1, RepoURL: "repo", Branch: "sofa/work/r/a", BaseSHA: qcSHAa}); !resp.OK {
		t.Fatalf("valid work branch registration failed: %+v", resp)
	}
	if resp, _ := fresh.RegisterWorkBranch(ctx, &run.RegisterWorkBranchReq{Epoch: 1, RepoURL: "repo", Branch: "sofa/work/r/a", BaseSHA: qcSHAb}); resp.OK || resp.ErrorCode != "CONFLICT" {
		t.Fatalf("conflicting work branch registration = %+v, want CONFLICT", resp)
	}
	if resp, _ := fresh.RegisterCheckpointBranch(ctx, &run.RegisterCheckpointBranchReq{Epoch: 1, RepoURL: "repo", Branch: "sofa/ckpt/r/a", BaseSHA: qcSHAa}); !resp.OK {
		t.Fatalf("valid checkpoint branch registration failed: %+v", resp)
	}
	if len(fresh.workBranches) != 1 || len(fresh.checkpointBranches) != 1 {
		t.Fatalf("branches not recorded: work=%d ckpt=%d", len(fresh.workBranches), len(fresh.checkpointBranches))
	}

	begin, _ = fresh.BeginCheckpoint(ctx, &run.BeginCheckpointReq{
		Epoch: 1, Branch: "sofa/ckpt/r/fixture/e1", InitialSHA: qcSHAa, Diary: qcDiary(),
	})
	if resp, _ := fresh.CompleteCheckpoint(ctx, &run.CompleteCheckpointReq{Epoch: 1, Seq: begin.Seq, FinalSHA: qcSHAa}); !resp.OK {
		t.Fatalf("valid completion failed: %+v", resp)
	}
	if resp, _ := fresh.CompleteCheckpoint(ctx, &run.CompleteCheckpointReq{Epoch: 1, Seq: begin.Seq, FinalSHA: qcSHAa}); resp.OK || resp.ErrorCode != "CONFLICT" {
		t.Fatalf("duplicate completion = %+v, want CONFLICT", resp)
	}
}

func TestSlice215cQCMatrixBootstrapInterjections(t *testing.T) {
	ctx := context.Background()
	t.Run("bootstrap/zero-epoch-does-not-drain", func(t *testing.T) {
		actor := qcActor()
		if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
			ID: "keep", Message: "retain guidance", Target: "worker",
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		resp, err := actor.BootstrapSessionContext(ctx, &run.BootstrapSessionContextReq{Epoch: 0, Role: "worker"})
		if err != nil || !resp.StaleEpoch || len(resp.PendingInterjections) != 0 {
			t.Fatalf("epoch-0 bootstrap = %+v err=%v", resp, err)
		}
		state, _ := actor.GetState(ctx, &run.GetNodeStateReq{})
		if len(state.PendingInterjections) != 1 || state.PendingInterjections[0].ID != "keep" {
			t.Fatalf("epoch-0 bootstrap drained queue: %+v", state.PendingInterjections)
		}
		resp, err = actor.BootstrapSessionContext(ctx, &run.BootstrapSessionContextReq{Epoch: 1, Role: "worker"})
		if err != nil || len(resp.PendingInterjections) != 1 || resp.PendingInterjections[0].Message != "retain guidance" {
			t.Fatalf("epoch-1 bootstrap = %+v err=%v", resp, err)
		}
	})

	t.Run("bootstrap/role-and-provenance", func(t *testing.T) {
		actor := qcActor()
		source := session.CallerSource{Kind: session.CallerKindMCP, ClientName: "fixture-client"}
		for _, item := range []struct{ id, text, target string }{
			{"for-qc", "qc text", "qc"}, {"for-worker", "worker text", "worker"},
		} {
			if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
				ID: item.id, Message: item.text, Target: item.target, Source: source,
			}); err != nil {
				t.Fatalf("enqueue %s: %v", item.id, err)
			}
		}
		workerResp, err := actor.BootstrapSessionContext(ctx, &run.BootstrapSessionContextReq{Epoch: 1, Role: "worker"})
		if err != nil || workerResp.StaleEpoch || len(workerResp.PendingInterjections) != 1 {
			t.Fatalf("worker bootstrap = %+v err=%v", workerResp, err)
		}
		workerItem := workerResp.PendingInterjections[0]
		if workerItem.Message != "worker text" || workerItem.Source.Kind != session.CallerKindMCP ||
			workerItem.Source.ClientName != "fixture-client" {
			t.Fatalf("worker drained wrong item/provenance: %+v", workerItem)
		}
		if formatted := session.FormatInterjectionForLLM(workerItem); !strings.Contains(formatted, "fixture-client") {
			t.Fatalf("formatted guidance missing MCP fence: %q", formatted)
		}
		qcResp, err := actor.BootstrapSessionContext(ctx, &run.BootstrapSessionContextReq{Epoch: 1, Role: "qc"})
		if err != nil || qcResp.StaleEpoch || len(qcResp.PendingInterjections) != 1 {
			t.Fatalf("qc bootstrap = %+v err=%v", qcResp, err)
		}
		qcItem := qcResp.PendingInterjections[0]
		if qcItem.Message != "qc text" || qcItem.Source.Kind != session.CallerKindMCP {
			t.Fatalf("qc drained wrong item/provenance: %+v", qcItem)
		}
	})

	t.Run("bootstrap/both-roles-once", func(t *testing.T) {
		actor := qcActor()
		if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
			ID: "both", Message: "shared guidance", Target: "both",
		}); err != nil {
			t.Fatalf("enqueue both: %v", err)
		}
		want := []int{1, 0, 1, 0}
		roles := []string{"worker", "worker", "qc", "qc"}
		for i, role := range roles {
			resp, err := actor.BootstrapSessionContext(ctx, &run.BootstrapSessionContextReq{Epoch: 1, Role: role})
			if err != nil || resp.StaleEpoch {
				t.Fatalf("bootstrap %s #%d = %+v err=%v", role, i, resp, err)
			}
			if len(resp.PendingInterjections) != want[i] {
				t.Fatalf("drain #%d role=%s got %d want %d", i, role, len(resp.PendingInterjections), want[i])
			}
		}
	})
}

func TestSlice215cQCMatrixDecisionValidation(t *testing.T) {
	ctx := context.Background()
	actor := qcActor()
	if _, err := actor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{CardID: "bad", TrapType: "human", Prompt: "  "}); !errors.Is(err, run.ErrInvalidInput) {
		t.Fatalf("blank prompt error = %v, want ErrInvalidInput", err)
	}
	if _, err := actor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{CardID: "bad", TrapType: "timer", Prompt: "Approve?"}); !errors.Is(err, run.ErrInvalidInput) {
		t.Fatalf("unsupported trap type error = %v, want ErrInvalidInput", err)
	}
	raised, err := actor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{
		CardID: "card-1", TrapType: "human", Prompt: "Approve release?",
		TrapOptions: []run.TrapOption{{ID: "approve", Label: "approve", RequireFeedback: true}, {ID: "reject", Label: "reject"}},
	})
	if err != nil || !raised.Accepted || raised.Status != run.StatusWaitingHuman {
		t.Fatalf("raise card = %+v err=%v, want WAITING_HUMAN", raised, err)
	}
	if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "just approve it", Target: "worker"}); !errors.Is(err, run.ErrInvalidDecision) {
		t.Fatalf("enqueue with pending trap error = %v, want ErrInvalidDecision", err)
	}
	if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "   ", Target: "worker"}); !errors.Is(err, run.ErrInvalidInput) {
		t.Fatalf("blank enqueue error = %v, want ErrInvalidInput", err)
	}
	if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "hello", Target: "unknown-scope"}); err == nil {
		t.Fatalf("unknown target enqueue succeeded")
	}
	if _, err := actor.SubmitDecision(ctx, &run.SubmitDecisionReq{CardID: "card-1", SelectedOption: "maybe"}); !errors.Is(err, run.ErrInvalidDecision) {
		t.Fatalf("invalid option error = %v, want ErrInvalidDecision", err)
	}
	if _, err := actor.SubmitDecision(ctx, &run.SubmitDecisionReq{CardID: "card-1", SelectedOption: "approve", AnswerText: ""}); !errors.Is(err, run.ErrInvalidInput) || !errors.Is(err, run.ErrInvalidDecision) {
		t.Fatalf("missing feedback error = %v, want ErrInvalidInput and ErrInvalidDecision", err)
	}
	state, _ := actor.GetState(ctx, &run.GetNodeStateReq{})
	if len(state.DecisionCards) != 1 || state.DecisionCards[0].Status != run.DecisionStatusPending || state.Status != run.StatusWaitingHuman {
		t.Fatalf("rejected submissions consumed card/state: cards=%+v status=%s", state.DecisionCards, state.Status)
	}
	answered, err := actor.SubmitDecision(ctx, &run.SubmitDecisionReq{CardID: "card-1", SelectedOption: "approve", AnswerText: "LGTM"})
	if err != nil || !answered.Accepted || answered.Card == nil || answered.Card.Status != run.DecisionStatusAnswered {
		t.Fatalf("valid submit = %+v err=%v", answered, err)
	}
	if _, err := actor.SubmitDecision(ctx, &run.SubmitDecisionReq{CardID: "card-1", SelectedOption: "approve", AnswerText: "LGTM"}); !errors.Is(err, run.ErrInvalidDecision) {
		t.Fatalf("duplicate submit error = %v, want ErrInvalidDecision", err)
	}

	terminal := qcActor()
	if resp, _ := terminal.ReportNodeOutcome(ctx, &runner.NodeOutcomeReport{
		RunID: "r", NodeAddr: "worker.a", Epoch: 1, Outcome: runner.NodeOutcome{Status: runner.StatusSucceeded},
	}); !resp.Accepted {
		t.Fatalf("valid outcome rejected: %+v", resp)
	}
	if _, err := terminal.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "late", Target: "worker"}); !errors.Is(err, run.ErrInvalidState) {
		t.Fatalf("post-success enqueue error = %v, want ErrInvalidState", err)
	}
	stale := qcActor()
	if resp, _ := stale.ReportNodeOutcome(ctx, &runner.NodeOutcomeReport{
		RunID: "r", NodeAddr: "worker.a", Epoch: 99, Outcome: runner.NodeOutcome{Status: runner.StatusSucceeded},
	}); resp.Accepted || !resp.StaleEpoch {
		t.Fatalf("stale outcome = %+v, want stale rejection", resp)
	}
}

func TestSlice215cForcePauseFencesLateOutcome(t *testing.T) {
	ctx := context.Background()
	svc := newMiniDaprService()
	var captured runner.AbortNodeRequest
	if err := svc.AddServiceInvocationHandler("abort_node", func(_ context.Context, inv *common.InvocationEvent) (*common.Content, error) {
		if err := json.Unmarshal(inv.Data, &captured); err != nil {
			return nil, err
		}
		return &common.Content{Data: []byte(`{"aborted":true}`), ContentType: "application/json"}, nil
	}); err != nil {
		t.Fatalf("register abort handler: %v", err)
	}
	dispatcher := &miniDispatcher{service: svc}
	actor := newLocalNodeActor(dispatcher, &miniRunNotifier{}, "r", "worker.a", "qc-worker", "qc-app")
	actor.mu.Lock()
	actor.status = run.StatusRunning
	actor.leaseID = "lease-1"
	actor.leaseKey = "key-1"
	actor.mu.Unlock()

	paused, err := actor.PauseNode(ctx, &run.PauseNodeReq{Force: true, Reason: "operator force pause"})
	if err != nil || !paused.Paused || paused.Epoch != 2 || paused.Status != run.StatusPaused {
		t.Fatalf("force pause = %+v err=%v, want paused epoch 2", paused, err)
	}
	if captured.RunID != "r" || captured.NodeAddr != "worker.a" || captured.Epoch != 1 {
		t.Fatalf("abort request = %+v, want old epoch 1 identity", captured)
	}
	late, err := actor.ReportNodeOutcome(ctx, &runner.NodeOutcomeReport{
		RunID: "r", NodeAddr: "worker.a", Epoch: 1, LeaseID: "lease-1",
		Outcome: runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	if err != nil || late.Accepted || !late.StaleEpoch {
		t.Fatalf("late outcome = %+v err=%v, want stale rejection", late, err)
	}
	state, _ := actor.GetState(ctx, &run.GetNodeStateReq{})
	if state.Status != run.StatusPaused || state.CurrentEpoch != 2 {
		t.Fatalf("late outcome reopened paused node: %+v", state)
	}

	if err := svc.AddServiceInvocationHandler("start_node", func(_ context.Context, _ *common.InvocationEvent) (*common.Content, error) {
		return &common.Content{Data: []byte(`{"accepted":true}`), ContentType: "application/json"}, nil
	}); err != nil {
		t.Fatalf("register start handler: %v", err)
	}
	live := newLocalNodeActor(dispatcher, &miniRunNotifier{}, "r", "worker.a", "qc-worker", "qc-app")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = live.StartOrResume(ctx, &run.StartOrResumeReq{RunID: "r", NodeAddr: "worker.a"})
		}()
		go func() {
			defer wg.Done()
			_, _ = live.GetState(ctx, &run.GetNodeStateReq{})
		}()
	}
	wg.Wait()
	state, _ = live.GetState(ctx, &run.GetNodeStateReq{})
	if state.CurrentEpoch == 0 || state.RunID != "r" || state.NodeAddr != "worker.a" {
		t.Fatalf("concurrent start/get corrupted identity: %+v", state)
	}
	_ = fmt.Sprintf("%v", state)
}
