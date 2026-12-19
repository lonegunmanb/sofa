package minimaldomain

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/session"
)

func (n *nodeActor) GetState(_ context.Context, _ *run.GetNodeStateReq) (*run.GetNodeStateResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	resp := &run.GetNodeStateResp{
		RunID: n.runID, NodeAddr: n.nodeAddr, CurrentEpoch: n.currentEpoch,
		Status: n.status, ManualPaused: n.manualPaused, LeaseID: n.leaseID, LeaseKey: n.leaseKey,
		WorkerProcessID: n.processID, WorkerAppID: n.appID, LastError: n.lastError,
		Checkpoints:                checkpoint.CloneRecords(n.checkpoints),
		PendingInterjections:       slices.Clone(n.pendingInterjections),
		InterjectionLog:            clones(n.interjectionLog),
		DecisionCards:              cloneCards(n.decisionCards),
		Outcome:                    cloneNodeOutcome(n.outcome),
		AfterSteps:                 clones(n.afterSteps),
		Conversation:               cloneConversations(n.conversation),
		PendingUnrepliedHumanCount: n.pendingUnreplied,
	}
	return resp, nil
}

func clones[T any](in []T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	copy(out, in)
	return out
}

func cloneCards(in []run.DecisionCard) []run.DecisionCard {
	if in == nil {
		return nil
	}
	out := make([]run.DecisionCard, len(in))
	for i, card := range in {
		out[i] = cloneDecisionCard(card)
	}
	return out
}

func cloneConversations(in []session.ConversationEntry) []session.ConversationEntry {
	if in == nil {
		return nil
	}
	out := make([]session.ConversationEntry, len(in))
	for i, entry := range in {
		out[i] = cloneConversationEntry(entry)
	}
	return out
}

func (n *nodeActor) RegisterCheckpointBranch(_ context.Context, req *run.RegisterCheckpointBranchReq) (*run.EpochFencedResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if req != nil && req.Epoch != 0 && req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
}

func (n *nodeActor) RegisterWorkBranch(_ context.Context, req *run.RegisterWorkBranchReq) (*run.EpochFencedResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if req != nil && req.Epoch != 0 && req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
}

func staleResp(current uint64) *run.EpochFencedResp {
	return &run.EpochFencedResp{
		OK: false, StaleEpoch: true, CurrentEpoch: current,
		ErrorCode: "STALE_EPOCH", ErrorMessage: fmt.Sprintf("stale epoch, current %d", current),
	}
}

func (n *nodeActor) BeginCheckpoint(_ context.Context, req *run.BeginCheckpointReq) (*run.BeginCheckpointResp, error) {
	if req == nil {
		return &run.BeginCheckpointResp{ErrorCode: "INVALID_REQUEST", ErrorMessage: "request is required"}, nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if req.Epoch != n.currentEpoch {
		return &run.BeginCheckpointResp{
			StaleEpoch: true, CurrentEpoch: n.currentEpoch, ErrorCode: "STALE_EPOCH",
		}, nil
	}
	n.nextCheckpointSeq++
	seq := n.nextCheckpointSeq
	timelineSeq := n.nextTimelineSeq
	n.nextTimelineSeq++
	n.checkpoints = append(n.checkpoints, checkpoint.CheckpointRecord{
		Seq: seq, TimelineSeq: timelineSeq, Epoch: req.Epoch, Branch: req.Branch,
		InitialSHA: req.InitialSHA, Diary: req.Diary, Status: checkpoint.StatusPending,
	})
	return &run.BeginCheckpointResp{Seq: seq, CurrentEpoch: n.currentEpoch}, nil
}

func (n *nodeActor) AppendFinalSHA(_ context.Context, req *run.AppendFinalSHAReq) (*run.EpochFencedResp, error) {
	if req == nil {
		return &run.EpochFencedResp{OK: false, ErrorCode: "INVALID_REQUEST"}, nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	for i := range n.checkpoints {
		if n.checkpoints[i].Seq == req.Seq {
			n.checkpoints[i].FinalSHA = req.FinalSHA
			return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
		}
	}
	return &run.EpochFencedResp{OK: false, CurrentEpoch: n.currentEpoch, ErrorCode: "NOT_FOUND"}, nil
}

func (n *nodeActor) CompleteCheckpoint(_ context.Context, req *run.CompleteCheckpointReq) (*run.EpochFencedResp, error) {
	if req == nil {
		return &run.EpochFencedResp{OK: false, ErrorCode: "INVALID_REQUEST"}, nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	for i := range n.checkpoints {
		if n.checkpoints[i].Seq == req.Seq {
			n.checkpoints[i].FinalSHA = req.FinalSHA
			n.checkpoints[i].ArtifactsSnapshot = req.ArtifactsSnapshot
			n.checkpoints[i].Status = checkpoint.StatusComplete
			return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
		}
	}
	return &run.EpochFencedResp{OK: false, CurrentEpoch: n.currentEpoch, ErrorCode: "NOT_FOUND"}, nil
}

func (n *nodeActor) ListCheckpoints(_ context.Context, _ *run.ListCheckpointsReq) (*run.ListCheckpointsResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	records := checkpoint.CloneRecords(n.checkpoints)
	slices.Reverse(records)
	return &run.ListCheckpointsResp{Records: records}, nil
}

func (n *nodeActor) SaveQCLedgerSnapshot(_ context.Context, req *run.SaveQCLedgerSnapshotReq) (*run.EpochFencedResp, error) {
	if req == nil {
		return &run.EpochFencedResp{OK: false, ErrorCode: "INVALID_REQUEST"}, nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	n.qcLedger = slices.Clone(req.Snapshot)
	return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
}

func (n *nodeActor) LoadQCLedgerSnapshot(_ context.Context, _ *run.LoadQCLedgerSnapshotReq) (*run.LoadQCLedgerSnapshotResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return &run.LoadQCLedgerSnapshotResp{Snapshot: slices.Clone(n.qcLedger)}, nil
}

func (n *nodeActor) BootstrapSessionContext(_ context.Context, req *run.BootstrapSessionContextReq) (*run.BootstrapSessionContextResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if req != nil && req.Epoch != 0 && req.Epoch != n.currentEpoch {
		return &run.BootstrapSessionContextResp{
			StaleEpoch: true, CurrentEpoch: n.currentEpoch,
		}, nil
	}
	role := session.InterjectionTargetWorker
	if req != nil && strings.TrimSpace(req.Role) != "" {
		role = req.Role
	}
	pending := n.drainInterjectionsLocked(role)
	conversation := cloneConversations(n.conversation)
	if req != nil && req.Role == "qc" {
		conversation = nil
	}
	return &run.BootstrapSessionContextResp{
		OK: true, CurrentEpoch: n.currentEpoch,
		Checkpoints:  checkpoint.CloneRecords(n.checkpoints),
		Conversation: conversation, UnrepliedHumanCount: n.pendingUnreplied,
		RestoredCheckpointSeq: latestCompleteCheckpointSeq(n.checkpoints),
		NextTimelineSeq:       n.nextTimelineSeq, PendingInterjections: pending,
	}, nil
}

func latestCompleteCheckpointSeq(records []checkpoint.CheckpointRecord) uint64 {
	var latest uint64
	for _, rec := range records {
		if rec.Status == checkpoint.StatusComplete && rec.Seq > latest {
			latest = rec.Seq
		}
	}
	return latest
}

var _ runner.NodeResultReporter = (*miniNodeReporter)(nil)
