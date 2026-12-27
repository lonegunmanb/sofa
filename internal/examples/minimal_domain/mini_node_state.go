package minimaldomain

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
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
	if req == nil {
		return invalidResp(n.currentEpoch, "request is required"), nil
	}
	if req.Epoch == 0 || req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	branch, baseSHA, code, message := validateMiniBranchInputs(req.RepoURL, req.Branch, req.BaseSHA)
	if code != "" {
		return fencedErrorResp(n.currentEpoch, code, message), nil
	}
	if n.checkpointBranches == nil {
		n.checkpointBranches = make(map[string]branchRegistration)
	}
	return n.registerBranchLocked(n.checkpointBranches, req.Epoch, req.RepoURL, branch, baseSHA), nil
}

func (n *nodeActor) RegisterWorkBranch(_ context.Context, req *run.RegisterWorkBranchReq) (*run.EpochFencedResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if req == nil {
		return invalidResp(n.currentEpoch, "request is required"), nil
	}
	if req.Epoch == 0 || req.Epoch != n.currentEpoch {
		return staleResp(n.currentEpoch), nil
	}
	branch, baseSHA, code, message := validateMiniBranchInputs(req.RepoURL, req.Branch, req.BaseSHA)
	if code != "" {
		return fencedErrorResp(n.currentEpoch, code, message), nil
	}
	if n.workBranches == nil {
		n.workBranches = make(map[string]branchRegistration)
	}
	return n.registerBranchLocked(n.workBranches, req.Epoch, req.RepoURL, branch, baseSHA), nil
}

func (n *nodeActor) registerBranchLocked(
	regs map[string]branchRegistration,
	epoch uint64,
	repoURL, branch, baseSHA string,
) *run.EpochFencedResp {
	key := strings.TrimSpace(repoURL) + "\x00" + branch
	if existing, ok := regs[key]; ok {
		if epoch < existing.Epoch {
			return staleResp(n.currentEpoch)
		}
		if epoch == existing.Epoch && existing.BaseSHA != baseSHA {
			return &run.EpochFencedResp{
				OK: false, CurrentEpoch: n.currentEpoch, ErrorCode: "CONFLICT",
				ErrorMessage: fmt.Sprintf("branch %q already registered at epoch %d with base %s", branch, existing.Epoch, existing.BaseSHA),
			}
		}
	}
	regs[key] = branchRegistration{Epoch: epoch, BaseSHA: baseSHA}
	return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}
}

func validateMiniBranchInputs(repoURL, rawBranch, rawSHA string) (branch, baseSHA, code, message string) {
	if strings.TrimSpace(repoURL) == "" {
		return "", "", "INVALID_INPUT", "repo_url is required"
	}
	branch, ok := normalizeMiniBranch(rawBranch)
	if !ok {
		return "", "", "INVALID_INPUT", fmt.Sprintf("branch %q is invalid", rawBranch)
	}
	baseSHA = strings.TrimSpace(rawSHA)
	if !validMiniSHA(baseSHA) {
		return "", "", "INVALID_BASE_SHA", fmt.Sprintf("base_sha %q must be 40 hexadecimal characters", rawSHA)
	}
	return branch, baseSHA, "", ""
}

func normalizeMiniBranch(raw string) (string, bool) {
	branch := strings.TrimSpace(raw)
	if branch == "" || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "//") ||
		strings.Contains(branch, "@{") || strings.ContainsAny(branch, " ~^:?*[\\") {
		return "", false
	}
	return branch, true
}

func validMiniSHA(raw string) bool {
	if len(raw) != 40 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func staleResp(current uint64) *run.EpochFencedResp {
	return &run.EpochFencedResp{
		OK: false, StaleEpoch: true, CurrentEpoch: current,
		ErrorCode: "STALE_EPOCH", ErrorMessage: fmt.Sprintf("stale epoch, current %d", current),
	}
}

func invalidResp(current uint64, message string) *run.EpochFencedResp {
	return fencedErrorResp(current, "INVALID_INPUT", message)
}

func fencedErrorResp(current uint64, code, message string) *run.EpochFencedResp {
	return &run.EpochFencedResp{
		OK: false, CurrentEpoch: current, ErrorCode: code, ErrorMessage: message,
	}
}

func conflictResp(current uint64, message string) *run.EpochFencedResp {
	return fencedErrorResp(current, "CONFLICT", message)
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
	branch, ok := normalizeMiniBranch(req.Branch)
	if !ok {
		return &run.BeginCheckpointResp{
			CurrentEpoch: n.currentEpoch, ErrorCode: "INVALID_INPUT",
			ErrorMessage: fmt.Sprintf("branch %q is invalid", req.Branch),
		}, nil
	}
	initialSHA := strings.TrimSpace(req.InitialSHA)
	if !validMiniSHA(initialSHA) {
		return &run.BeginCheckpointResp{
			CurrentEpoch: n.currentEpoch, ErrorCode: "INVALID_BASE_SHA",
			ErrorMessage: fmt.Sprintf("initial_sha %q must be 40 hexadecimal characters", req.InitialSHA),
		}, nil
	}
	if err := req.Diary.Validate(); err != nil {
		return &run.BeginCheckpointResp{
			CurrentEpoch: n.currentEpoch, ErrorCode: "INVALID_INPUT", ErrorMessage: err.Error(),
		}, nil
	}
	n.nextCheckpointSeq++
	seq := n.nextCheckpointSeq
	timelineSeq := n.nextTimelineSeq
	n.nextTimelineSeq++
	n.checkpoints = append(n.checkpoints, checkpoint.CheckpointRecord{
		Seq: seq, TimelineSeq: timelineSeq, Epoch: req.Epoch, Branch: branch,
		InitialSHA: initialSHA, Diary: req.Diary, Status: checkpoint.StatusPending,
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
	finalSHA := strings.TrimSpace(req.FinalSHA)
	if !validMiniSHA(finalSHA) {
		return fencedErrorResp(n.currentEpoch, "INVALID_BASE_SHA",
			fmt.Sprintf("final_sha %q must be 40 hexadecimal characters", req.FinalSHA)), nil
	}
	for i := range n.checkpoints {
		if n.checkpoints[i].Seq != req.Seq {
			continue
		}
		if n.checkpoints[i].Epoch != req.Epoch {
			return staleResp(n.currentEpoch), nil
		}
		if n.checkpoints[i].Status != checkpoint.StatusPending {
			return conflictResp(n.currentEpoch, fmt.Sprintf("checkpoint %d is not pending", req.Seq)), nil
		}
		if n.checkpoints[i].FinalSHA != "" && n.checkpoints[i].FinalSHA != finalSHA {
			return conflictResp(n.currentEpoch, fmt.Sprintf("checkpoint %d already has final_sha %s", req.Seq, n.checkpoints[i].FinalSHA)), nil
		}
		n.checkpoints[i].FinalSHA = finalSHA
		return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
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
	finalSHA := strings.TrimSpace(req.FinalSHA)
	if !validMiniSHA(finalSHA) {
		return fencedErrorResp(n.currentEpoch, "INVALID_BASE_SHA",
			fmt.Sprintf("final_sha %q must be 40 hexadecimal characters", req.FinalSHA)), nil
	}
	for i := range n.checkpoints {
		if n.checkpoints[i].Seq != req.Seq {
			continue
		}
		if n.checkpoints[i].Epoch != req.Epoch {
			return staleResp(n.currentEpoch), nil
		}
		if n.checkpoints[i].Status != checkpoint.StatusPending {
			return conflictResp(n.currentEpoch, fmt.Sprintf("checkpoint %d is already %s", req.Seq, n.checkpoints[i].Status)), nil
		}
		if n.checkpoints[i].FinalSHA != "" && n.checkpoints[i].FinalSHA != finalSHA {
			return conflictResp(n.currentEpoch, fmt.Sprintf("checkpoint %d final_sha %s does not match %s",
				req.Seq, finalSHA, n.checkpoints[i].FinalSHA)), nil
		}
		n.checkpoints[i].FinalSHA = finalSHA
		n.checkpoints[i].ArtifactsSnapshot = req.ArtifactsSnapshot
		n.checkpoints[i].Status = checkpoint.StatusComplete
		return &run.EpochFencedResp{OK: true, CurrentEpoch: n.currentEpoch}, nil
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
	if req == nil || req.Epoch == 0 || req.Epoch != n.currentEpoch {
		return &run.BootstrapSessionContextResp{
			StaleEpoch: true, CurrentEpoch: n.currentEpoch,
		}, nil
	}
	role := normalizeMiniInterjectionRole(req.Role)
	pending := n.drainInterjectionsLocked(role)
	conversation := session.FilterConversationForRole(cloneConversations(n.conversation), role)
	records := checkpoint.CloneRecords(n.checkpoints)
	slices.SortFunc(records, func(a, b checkpoint.CheckpointRecord) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		default:
			return 0
		}
	})
	return &run.BootstrapSessionContextResp{
		OK: true, CurrentEpoch: n.currentEpoch,
		Checkpoints:  records,
		Conversation: conversation, UnrepliedHumanCount: n.pendingUnreplied,
		RestoredCheckpointSeq: latestCompleteCheckpointSeq(n.checkpoints),
		NextTimelineSeq:       n.nextTimelineSeq, PendingInterjections: pending,
	}, nil
}

func normalizeMiniInterjectionRole(role string) string {
	normalized, err := session.NormalizeInterjectionTarget(role)
	if err != nil || normalized == session.InterjectionTargetBoth {
		return session.InterjectionTargetWorker
	}
	return normalized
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
