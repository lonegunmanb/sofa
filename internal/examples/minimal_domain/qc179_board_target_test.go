package minimaldomain

import (
	"context"
	"errors"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
)

func TestQC179BoardTargetValidationWithoutPendingDecision(t *testing.T) {
	ctx := context.Background()
	actor := qcActor()

	resp, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
		ID: "typo-qcc", Target: "qcc", Message: "check the artifacts",
	})
	if !errors.Is(err, run.ErrInvalidInput) {
		t.Fatalf("qcc enqueue: response=%+v error=%v; want ErrInvalidInput", resp, err)
	}
	state, err := actor.GetState(ctx, &run.GetNodeStateReq{})
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if len(state.PendingInterjections) != 0 {
		t.Fatalf("pending interjections = %+v, want empty queue", state.PendingInterjections)
	}
	if len(state.Conversation) != 0 {
		t.Fatalf("conversation = %+v, want no conversation row", state.Conversation)
	}

	if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
		ID: "qc-only", Target: "qc", Message: "QC guidance",
	}); err != nil {
		t.Fatalf("qc enqueue: %v", err)
	}
	workerResp, err := actor.DrainInterjections(ctx, &run.DrainInterjectionsReq{Role: "worker"})
	if err != nil {
		t.Fatalf("drain worker for qc target: %v", err)
	}
	if len(workerResp.Items) != 0 {
		t.Fatalf("qc target delivered to worker: %+v", workerResp.Items)
	}
	qcResp, err := actor.DrainInterjections(ctx, &run.DrainInterjectionsReq{Role: "qc"})
	if err != nil {
		t.Fatalf("drain qc for qc target: %v", err)
	}
	if len(qcResp.Items) != 1 || qcResp.Items[0].ID != "qc-only" {
		t.Fatalf("qc target drain = %+v, want only qc-only", qcResp.Items)
	}

	if _, err := actor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{
		ID: "both-roles", Target: "both", Message: "shared guidance",
	}); err != nil {
		t.Fatalf("both enqueue: %v", err)
	}
	workerResp, err = actor.DrainInterjections(ctx, &run.DrainInterjectionsReq{Role: "worker"})
	if err != nil {
		t.Fatalf("drain worker for both target: %v", err)
	}
	if len(workerResp.Items) != 1 || workerResp.Items[0].ID != "both-roles" {
		t.Fatalf("both target worker drain = %+v, want both-roles", workerResp.Items)
	}
	qcResp, err = actor.DrainInterjections(ctx, &run.DrainInterjectionsReq{Role: "qc"})
	if err != nil {
		t.Fatalf("drain qc for both target: %v", err)
	}
	if len(qcResp.Items) != 1 || qcResp.Items[0].ID != "both-roles" {
		t.Fatalf("both target qc drain = %+v, want both-roles", qcResp.Items)
	}
	state, err = actor.GetState(ctx, &run.GetNodeStateReq{})
	if err != nil {
		t.Fatalf("get final state: %v", err)
	}
	if len(state.PendingInterjections) != 0 {
		t.Fatalf("pending interjections after both-role delivery = %+v, want empty", state.PendingInterjections)
	}
}
