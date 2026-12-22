package run

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/plan"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

type issue166NodeController struct {
	NodeController
	cards map[string][]DecisionCard
}

func (c *issue166NodeController) GetNodeState(_ context.Context, runID, canonicalNodeAddr string) (*GetNodeStateResp, error) {
	return &GetNodeStateResp{
		RunID:         runID,
		NodeAddr:      canonicalNodeAddr,
		DecisionCards: cloneDecisionCards(c.cards[canonicalNodeAddr]),
	}, nil
}

func issue166PendingCard(runID, nodeAddr, cardID string, kind DecisionCardKind, now time.Time) DecisionCard {
	return DecisionCard{
		CardID:    cardID,
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     1,
		Kind:      kind,
		Status:    DecisionStatusPending,
		Question:  "question for " + cardID,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func TestIssue166PauseResumeSucceededSupersedesGhostPendingDecision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	const runID = "run-issue166-pause-resume"
	const workerAddr = "worker.w1"

	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusWaitingHuman,
		Nodes: map[string]*nodeStateRecord{
			workerAddr: {
				Address:           workerAddr,
				CanonicalAddress:  workerAddr,
				Kind:              "worker",
				Status:            StatusWaitingHuman,
				TaskID:            "task-1",
				Generation:        1,
				ControlVersion:    1,
				CurrentEpoch:      1,
				PendingDecisionID: "card-old",
			},
		},
		TrapDecisions: []DecisionCard{
			issue166PendingCard(runID, workerAddr, "trap-old", DecisionKindTrapHuman, now),
		},
	})
	ctrl := &issue166NodeController{cards: map[string][]DecisionCard{
		workerAddr: {issue166PendingCard(runID, workerAddr, "card-old", DecisionKindRequestDecision, now)},
	}}
	a := newProbeRunActor(t, runID, sm, RunOptions{
		Clock:          func() time.Time { return now },
		NodeController: ctrl,
	})

	require.NoError(t, a.foldNibPauseOutcome(ctx, nibControlTarget{
		canon: workerAddr, taskID: "task-1", generation: 1, controlVersion: 2,
	}, model.TaskStatusPaused, false))

	cur, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StatusPaused, cur.Nodes[workerAddr].Status)
	assert.Empty(t, cur.Nodes[workerAddr].PendingDecisionID)
	require.Len(t, cur.TrapDecisions, 1)
	assert.Equal(t, DecisionStatusInvalidated, cur.TrapDecisions[0].Status)
	assert.Equal(t, decisionSupersededNodeLeftWaitingHuman, cur.TrapDecisions[0].InvalidatedReason)

	pausedPending, err := a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
	require.NoError(t, err)
	assert.Empty(t, pausedPending.Decisions, "paused node must not expose a PENDING card")

	a.mu.Lock()
	rec := cur.Nodes[workerAddr]
	resumeNodeRecordWithMode(&cur, workerAddr, rec, false)
	require.Equal(t, StatusPending, rec.Status)
	require.NoError(t, a.saveStateLocked(ctx, cur))
	a.mu.Unlock()

	a.updateNodeEpochFromRPC(ctx, workerAddr, 2, StatusSucceeded)

	final, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StatusSucceeded, final.Nodes[workerAddr].Status)
	assert.Empty(t, final.Nodes[workerAddr].PendingDecisionID)
	assert.Equal(t, DecisionStatusInvalidated, final.TrapDecisions[0].Status)

	pending, err := a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
	require.NoError(t, err)
	assert.Empty(t, pending.Decisions, "SUCCEEDED node must not report a ghost PENDING card")

	all, err := a.ListDecisions(ctx, &ListDecisionsReq{})
	require.NoError(t, err)
	require.Len(t, all.Decisions, 2)
	for _, card := range all.Decisions {
		assert.Equal(t, DecisionStatusInvalidated, card.Status, "stale card %s must be projected INVALIDATED", card.CardID)
		assert.Equal(t, decisionSupersededNodeLeftWaitingHuman, card.InvalidatedReason)
	}
}

func TestIssue166GhostPendingOnRunningAndSucceededNodesPruned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 2, 1, 11, 0, 0, 0, time.UTC)

	for _, status := range []NodeStatus{StatusRunning, StatusSucceeded, StatusFailed} {
		status := status
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			runID := "run-issue166-ghost-" + string(status)
			const workerAddr = "worker.w1"
			sm := newProbeStateManager()
			sm.seed(t, runStateKey, persistedRunState{
				RunID:  runID,
				Status: RunStatusRunning,
				Nodes: map[string]*nodeStateRecord{
					workerAddr: {
						Address:          workerAddr,
						CanonicalAddress: workerAddr,
						Kind:             "worker",
						Status:           status,
						CurrentEpoch:     1,
					},
				},
				TrapDecisions: []DecisionCard{
					issue166PendingCard(runID, workerAddr, "trap-ghost", DecisionKindTrapHuman, now),
				},
			})
			ctrl := &issue166NodeController{cards: map[string][]DecisionCard{
				workerAddr: {issue166PendingCard(runID, workerAddr, "card-ghost", DecisionKindRequestDecision, now)},
			}}
			a := newProbeRunActor(t, runID, sm, RunOptions{
				Clock:          func() time.Time { return now },
				NodeController: ctrl,
			})

			pending, err := a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
			require.NoError(t, err)
			assert.Empty(t, pending.Decisions, "persisted ghost PENDING card on %s node must be pruned", status)

			all, err := a.ListDecisions(ctx, &ListDecisionsReq{})
			require.NoError(t, err)
			require.Len(t, all.Decisions, 2)
			for _, card := range all.Decisions {
				assert.Equal(t, DecisionStatusInvalidated, card.Status)
				assert.Equal(t, decisionSupersededNodeLeftWaitingHuman, card.InvalidatedReason)
			}
		})
	}
}

func TestIssue166LiveWaitingHumanWorkerAndTrapCardsPreserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	const runID = "run-issue166-live"
	const workerAddr = "worker.w1"

	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusWaitingHuman,
		Nodes: map[string]*nodeStateRecord{
			workerAddr: {
				Address:           workerAddr,
				CanonicalAddress:  workerAddr,
				Kind:              "worker",
				Status:            StatusWaitingHuman,
				CurrentEpoch:      1,
				PendingDecisionID: "card-live",
				AfterSteps: []AfterStepRecord{{
					Index:      0,
					Address:    "worker.w1.trap_human",
					Kind:       AfterKindTrap,
					TrapType:   "human",
					Status:     StatusWaitingHuman,
					TrapCardID: "trap-live",
				}},
			},
		},
		TrapDecisions: []DecisionCard{
			issue166PendingCard(runID, workerAddr, "trap-live", DecisionKindTrapHuman, now),
		},
	})
	ctrl := &issue166NodeController{cards: map[string][]DecisionCard{
		workerAddr: {
			issue166PendingCard(runID, workerAddr, "card-live", DecisionKindRequestDecision, now),
			issue166PendingCard(runID, workerAddr, "card-mismatch", DecisionKindRequestDecision, now),
		},
	}}
	a := newProbeRunActor(t, runID, sm, RunOptions{
		Clock:          func() time.Time { return now },
		NodeController: ctrl,
	})

	pending, err := a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
	require.NoError(t, err)
	ids := make([]string, 0, len(pending.Decisions))
	for _, card := range pending.Decisions {
		ids = append(ids, card.CardID)
	}
	assert.ElementsMatch(t, []string{"card-live", "trap-live"}, ids,
		"active WAITING_HUMAN worker and trap human cards must stay pending; mismatched card must not")

	all, err := a.ListDecisions(ctx, &ListDecisionsReq{})
	require.NoError(t, err)
	byID := make(map[string]DecisionCard, len(all.Decisions))
	for _, card := range all.Decisions {
		byID[card.CardID] = card
	}
	assert.Equal(t, DecisionStatusPending, byID["card-live"].Status)
	assert.Equal(t, DecisionStatusPending, byID["trap-live"].Status)
	assert.Equal(t, DecisionStatusInvalidated, byID["card-mismatch"].Status)
}

type issue166NibDecisionClient struct {
	decisions []nibclient.Decision
}

func (c *issue166NibDecisionClient) CreateDecision(_ context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	d := nibclient.Decision{
		ID: req.ID, OwnerRef: req.OwnerRef, TaskID: req.TaskID, Status: "pending", Prompt: req.Prompt,
	}
	c.decisions = append(c.decisions, d)
	return &d, nil
}

func (c *issue166NibDecisionClient) ListDecisions(_ context.Context, _ ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{Decisions: c.decisions}, nil
}

// The nib Decision Center record is immutable, so an invalidated RunActor metadata card must not
// be resurrected to PENDING when ListDecisions projects the still-pending nib decision.
func TestIssue166InvalidatedNibTrapMetadataNotResurrectedByPendingNibDecision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 2, 1, 13, 0, 0, 0, time.UTC)
	const runID = "run-issue166-nib-meta"
	const workerAddr = "worker.w1"
	const cardID = "trap-human-nib-1"

	decisions := &issue166NibDecisionClient{}
	_, err := decisions.CreateDecision(ctx, nibclient.CreateDecisionRequest{
		ID:       cardID,
		OwnerRef: nibTrapDecisionOwner(runID, workerAddr, 0, 1),
		Prompt:   "approve release?",
	})
	require.NoError(t, err)

	metaCard := issue166PendingCard(runID, workerAddr, cardID, DecisionKindTrapHuman, now)
	metaCard.Status = DecisionStatusInvalidated
	metaCard.InvalidatedReason = decisionSupersededNodeLeftWaitingHuman

	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusWaitingHuman,
		Nodes: map[string]*nodeStateRecord{
			workerAddr: {
				Address:           workerAddr,
				CanonicalAddress:  workerAddr,
				Kind:              "worker",
				Status:            StatusWaitingHuman,
				CurrentEpoch:      1,
				PendingDecisionID: "other-card",
			},
		},
		NibTrapDecisions: []DecisionCard{metaCard},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{
		Clock:          func() time.Time { return now },
		DecisionClient: decisions,
	})

	pending, err := a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
	require.NoError(t, err)
	assert.Empty(t, pending.Decisions, "invalidated nib metadata must not project back to PENDING")

	all, err := a.ListDecisions(ctx, &ListDecisionsReq{})
	require.NoError(t, err)
	require.Len(t, all.Decisions, 1)
	assert.Equal(t, DecisionStatusInvalidated, all.Decisions[0].Status)
	assert.Equal(t, decisionSupersededNodeLeftWaitingHuman, all.Decisions[0].InvalidatedReason)
}

// QC-002: rerunning a merge host must durably supersede its pending closed-PR trap card inside
// the locked cascade transaction, so the old card cannot reappear or answer a later epoch's
// step at the same configured address. Both sync and async RerunNode share this transaction.
func TestIssue166RerunInvalidatesPendingTrapCardDurably(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 2, 1, 14, 0, 0, 0, time.UTC)
	const runID = "run-issue166-rerun-trap"
	const mergeAddr = "merge.m1"
	const trapAddr = "merge.m1.trap_pr"
	const oldCardID = "trap-pr-old"
	const newCardID = "trap-pr-new"

	oldCard := DecisionCard{
		CardID: oldCardID, RunID: runID, NodeAddr: mergeAddr, Epoch: 1,
		Kind: DecisionKindTrapPRClosed, Status: DecisionStatusPending,
		TrapType: TrapTypeGitHubPR, TrapName: trapAddr,
		CreatedAt: now, UpdatedAt: now,
	}
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusWaitingHuman,
		Nodes: map[string]*nodeStateRecord{
			mergeAddr: {
				Address: mergeAddr, CanonicalAddress: mergeAddr, Kind: "merge",
				Status: StatusWaitingHuman, MergeEpoch: 1, PendingDecisionID: oldCardID,
				AfterSteps: []AfterStepRecord{{
					Index: 0, Address: trapAddr, Kind: AfterKindTrap,
					TrapType: TrapTypeGitHubPR, Status: StatusWaitingHuman, TrapCardID: oldCardID,
				}},
			},
		},
		TrapDecisions: []DecisionCard{oldCard},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: func() time.Time { return now }})

	a.mu.Lock()
	st, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	_, _, _, badResp := a.planRerunCascadeLocked(&st, &plan.LoadedArchive{}, mergeAddr)
	require.Nil(t, badResp)
	require.NoError(t, a.saveStateLocked(ctx, st))
	a.mu.Unlock()

	after, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, after.TrapDecisions, 1)
	assert.Equal(t, DecisionStatusInvalidated, after.TrapDecisions[0].Status,
		"rerun must durably invalidate the old closed-PR trap card")
	assert.Equal(t, decisionSupersededNodeLeftWaitingHuman, after.TrapDecisions[0].InvalidatedReason)
	assert.Equal(t, now, after.TrapDecisions[0].UpdatedAt)
	assert.Equal(t, uint64(2), after.Nodes[mergeAddr].MergeEpoch)
	assert.Empty(t, after.Nodes[mergeAddr].AfterSteps)

	pending, err := a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
	require.NoError(t, err)
	assert.Empty(t, pending.Decisions, "superseded closed-PR card must not be listed PENDING")

	all, err := a.ListDecisions(ctx, &ListDecisionsReq{})
	require.NoError(t, err)
	require.Len(t, all.Decisions, 1)
	assert.Equal(t, DecisionStatusInvalidated, all.Decisions[0].Status)

	oldResp, err := a.SubmitTrapDecision(ctx, &SubmitTrapDecisionReq{
		CardID: oldCardID, SelectedOption: "continue_rework",
	})
	require.NoError(t, err)
	assert.False(t, oldResp.Accepted)
	assert.Equal(t, ErrCodeNotFound, oldResp.ErrorCode, "superseded card must not be answerable")

	// Simulate the next merge epoch parking a fresh closed-PR trap at the same configured address.
	a.mu.Lock()
	next, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	rec := next.Nodes[mergeAddr]
	rec.Status = StatusWaitingHuman
	rec.PendingDecisionID = newCardID
	rec.AfterSteps = []AfterStepRecord{{
		Index: 0, Address: trapAddr, Kind: AfterKindTrap,
		TrapType: TrapTypeGitHubPR, Status: StatusWaitingHuman, TrapCardID: newCardID,
	}}
	next.TrapDecisions = append(next.TrapDecisions, DecisionCard{
		CardID: newCardID, RunID: runID, NodeAddr: mergeAddr, Epoch: rec.MergeEpoch,
		Kind: DecisionKindTrapPRClosed, Status: DecisionStatusPending,
		TrapType: TrapTypeGitHubPR, TrapName: trapAddr,
		CreatedAt: now, UpdatedAt: now,
	})
	require.NoError(t, a.saveStateLocked(ctx, next))
	a.mu.Unlock()

	next, ok, err = a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	rec = next.Nodes[mergeAddr]
	oldPtr := &next.TrapDecisions[0]
	newPtr := &next.TrapDecisions[1]
	assert.False(t, pendingTrapCardAnswerable(rec, oldPtr),
		"old epoch card must stay unanswerable after the next epoch parks the same trap")
	assert.True(t, pendingTrapCardAnswerable(rec, newPtr),
		"current epoch card must be answerable")
	_, oldErr := findPRClosedTrapStep(rec, oldPtr)
	assert.Error(t, oldErr, "old epoch card must not bind to the current parked step")
	step, newErr := findPRClosedTrapStep(rec, newPtr)
	require.NoError(t, newErr)
	assert.Equal(t, trapAddr, step.Address)

	pending, err = a.ListDecisions(ctx, &ListDecisionsReq{Status: DecisionStatusPending})
	require.NoError(t, err)
	require.Len(t, pending.Decisions, 1)
	assert.Equal(t, newCardID, pending.Decisions[0].CardID)

	oldResp, err = a.SubmitTrapDecision(ctx, &SubmitTrapDecisionReq{
		CardID: oldCardID, SelectedOption: "continue_rework",
	})
	require.NoError(t, err)
	assert.False(t, oldResp.Accepted)
	assert.Equal(t, ErrCodeNotFound, oldResp.ErrorCode)
}
