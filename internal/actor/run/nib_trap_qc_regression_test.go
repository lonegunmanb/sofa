package run_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	dapr "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nibOnlyTaskClient is a task submission double used by nib-only RunActor fixtures. It records
// every submitted generation without touching a legacy NodeController or scheduler slot.
type nibOnlyTaskClient struct {
	mu        sync.Mutex
	submitted []model.TaskSpec
}

func (c *nibOnlyTaskClient) SubmitTask(
	_ context.Context,
	spec model.TaskSpec,
	_ nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	c.submitted = append(c.submitted, spec)
	c.mu.Unlock()
	return &task.SubmitTaskResp{
		Accepted:   true,
		TaskID:     spec.TaskID,
		Generation: spec.Generation,
		Status:     model.TaskStatusRunning,
	}, nil
}

func (c *nibOnlyTaskClient) GetTask(
	_ context.Context,
	_ string,
	generation uint64,
) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Generation: generation, Status: model.TaskStatusRunning}, nil
}

func (c *nibOnlyTaskClient) PauseTask(_ context.Context, _ task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (c *nibOnlyTaskClient) ResumeTask(_ context.Context, _ task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (c *nibOnlyTaskClient) CancelTask(_ context.Context, _ task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *nibOnlyTaskClient) submitCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.submitted)
}

func (c *nibOnlyTaskClient) snapshot() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.submitted...)
}

func startNibOnlyAfterChainRun(
	t *testing.T,
	runID string,
	decisions *fakeNibDecisionClient,
	slots *recordingSlotManager,
	body string,
) (*runHarness, *nibOnlyTaskClient) {
	t.Helper()
	nibTasks := &nibOnlyTaskClient{}
	h := startAfterChainRunWithNodeControllerTuned(
		t,
		runID,
		body,
		func(*fakeNodeController) run.NodeController { return nil },
		func(opts *run.RunOptions) {
			opts.DecisionClient = decisions
			opts.NibClient = nibTasks
			if slots != nil {
				opts.SlotManager = slots
			}
		},
	)
	return h, nibTasks
}

func awaitNibWaitingCard(
	t *testing.T,
	h *runHarness,
	decisions *fakeNibDecisionClient,
	wantDecisions int,
) string {
	t.Helper()
	return awaitNibWaitingCardForHost(t, h, decisions, "worker.w1", wantDecisions)
}

func awaitNibWaitingCardForHost(
	t *testing.T,
	h *runHarness,
	decisions *fakeNibDecisionClient,
	hostCanon string,
	wantDecisions int,
) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var cardID string
	for time.Now().Before(deadline) {
		nodeState := afterChainNode(t, h, hostCanon)
		if len(nodeState.AfterSteps) > 0 && nodeState.AfterSteps[0].Status == run.StatusWaitingHuman {
			cardID = strings.TrimSpace(nodeState.AfterSteps[0].TrapCardID)
			if cardID != "" && decisions.decisionCount() >= wantDecisions {
				return cardID
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%s did not park on a fresh human trap card (last card %q, decisions %d)",
		hostCanon, cardID, decisions.decisionCount())
	return ""
}

func awaitMergeEnqueueForEpoch(
	t *testing.T,
	h *runHarness,
	mergeAddr string,
	epoch uint64,
) merge.EnqueueCandidateReq {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, req := range h.mergeCtrl.enqueuedSnapshots() {
			if req.MergeNodeAddr == mergeAddr && req.MergeEpoch == epoch {
				return req
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("merge %s did not enqueue an epoch-%d candidate", mergeAddr, epoch)
	return merge.EnqueueCandidateReq{}
}

func completeSuccessfulMergeCandidate(
	t *testing.T,
	h *runHarness,
	enq merge.EnqueueCandidateReq,
	mergedSHA string,
) {
	t.Helper()
	targetBranch := git.WorkBranchName(h.runID, enq.MergeNodeAddr)
	_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:           h.runID,
		MergeNodeAddr:   enq.MergeNodeAddr,
		MergeEpoch:      enq.MergeEpoch,
		SourceNodeAddr:  enq.SourceNodeAddr,
		SourceEpoch:     enq.SourceEpoch,
		CandidateBranch: enq.CandidateBranch,
		TargetBranch:    targetBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    targetBranch,
			LatestTargetSHA: mergedSHA,
			MergedCommitSHA: mergedSHA,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpReconcile(t)
}

const mergeHumanTrapRoots = `
trap "human" "review" {
  prompt  = "Ship this merge?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.w1]
  after    = [trap.human.review]
}
`

const mergeProbeTrapRoots = probeTrapRoots + `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.w1]
  after    = [trap.probe.gate]
}
`

func findListedDecision(t *testing.T, resp *run.ListDecisionsResp, cardID string) run.DecisionCard {
	t.Helper()
	require.NotNil(t, resp)
	for _, card := range resp.Decisions {
		if card.CardID == cardID {
			return card
		}
	}
	t.Fatalf("decision card %q not found in %+v", cardID, resp.Decisions)
	return run.DecisionCard{}
}

func recordNodeSuccessAtEpoch(
	t *testing.T,
	h *runHarness,
	canon, workBranch, commitSHA string,
	epoch uint64,
) {
	t.Helper()
	_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: canon,
		Epoch:    epoch,
		Status:   run.StatusSucceeded,
		Outcome: &runner.NodeOutcome{
			Status:     runner.StatusSucceeded,
			WorkBranch: workBranch,
			CommitSHA:  commitSHA,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
}

// TestRunActor_NibOnlyListDecisionsWithoutLegacyController covers QC-001: a nib-only RunActor
// must list scoped and unscoped taskless human trap cards without calling a nil NodeController.
func TestRunActor_NibOnlyListDecisionsWithoutLegacyController(t *testing.T) {
	t.Parallel()
	decisions := newFakeNibDecisionClient()
	h, _ := startNibOnlyAfterChainRun(t, "run-qc001-nib-list", decisions, nil, nibHumanTrapRoots)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	cardID := awaitNibWaitingCard(t, h, decisions, 1)

	scoped, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	assert.Equal(t, cardID, findListedDecision(t, scoped, cardID).CardID)

	unscoped, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	assert.Equal(t, cardID, findListedDecision(t, unscoped, cardID).CardID)
}

// TestRunActor_NibOnlyHumanTrapCardPreservesMetadata covers QC-003: the list projection must
// retain declared options, labels, required-feedback flags and review context.
func TestRunActor_NibOnlyHumanTrapCardPreservesMetadata(t *testing.T) {
	t.Parallel()
	decisions := newFakeNibDecisionClient()
	h, _ := startNibOnlyAfterChainRun(t, "run-qc003-nib-metadata", decisions, nil, nibHumanTrapRoots)
	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	cardID := awaitNibWaitingCard(t, h, decisions, 1)

	resp, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	card := findListedDecision(t, resp, cardID)
	assert.Equal(t, run.DecisionStatusPending, card.Status)
	assert.Equal(t, "human", card.TrapType)
	assert.Equal(t, "review", card.TrapName)
	assert.Equal(t, shaW1, card.CommitSHA)
	assert.ElementsMatch(t, []string{"approve", "reject"}, card.Options)
	require.Len(t, card.TrapOptions, 2)
	options := make(map[string]run.TrapOption, len(card.TrapOptions))
	for _, option := range card.TrapOptions {
		options[option.ID] = option
	}
	assert.Equal(t, "Approve", options["approve"].Label)
	assert.False(t, options["approve"].RequireFeedback)
	assert.Equal(t, "Reject", options["reject"].Label)
	assert.True(t, options["reject"].RequireFeedback)
	require.NotNil(t, card.Snapshot)
	assert.Equal(t, workBranch, card.Snapshot.WorkBranch)
	assert.Equal(t, shaW1, card.Snapshot.CommitSHA)
}

// TestRunActor_NibOnlyHumanTrapConflictingOutcomeRoutesBySelection covers QC-004: an
// independently supplied outcome must never reverse the selected human choice.
func TestRunActor_NibOnlyHumanTrapConflictingOutcomeRoutesBySelection(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h, nibTasks := startNibOnlyAfterChainRun(t, "run-qc004-conflict", decisions, slots, nibHumanTrapRoots)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	cardID := awaitNibWaitingCard(t, h, decisions, 1)

	decisions.answer(cardID, `{"selected_option":"reject","answer_text":"please revise","outcome":"approve"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return nibTasks.submitCount() >= 2 },
		5*time.Second, 2*time.Millisecond, "reject must rework and re-dispatch the caller")
	assert.NotEqual(t, run.RunStatusSucceeded, afterChainState(t, h).Status)
	assert.Zero(t, h.actionDisp.dispatchCount(), "conflicting approve outcome must not run the pass-on chain")
	slots.assertZero(t)
}

// TestRunActor_NibOnlyHumanTrapOutcomeOnlyStillRequiresFeedback covers QC-004: an outcome-only
// payload must be validated against the declared option's required feedback before routing.
func TestRunActor_NibOnlyHumanTrapOutcomeOnlyStillRequiresFeedback(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h, _ := startNibOnlyAfterChainRun(t, "run-qc004-outcome-only", decisions, slots, nibHumanTrapRoots)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	cardID := awaitNibWaitingCard(t, h, decisions, 1)

	decisions.answer(cardID, `{"outcome":"reject"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)

	freshCardID := awaitNibWaitingCard(t, h, decisions, 2)
	assert.NotEqual(t, cardID, freshCardID, "missing required feedback must issue a fresh answerable card")
	assert.Zero(t, h.actionDisp.dispatchCount())
	slots.assertZero(t)
}

// TestRunActor_NibOnlyInvalidAnswerRotatesCardForCorrection covers QC-005: an invalid answer must
// leave a fresh answerable taskless card and must not replay the rejected answer on correction.
func TestRunActor_NibOnlyInvalidAnswerRotatesCardForCorrection(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h, nibTasks := startNibOnlyAfterChainRun(t, "run-qc005-rotate", decisions, slots, nibHumanTrapRoots)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	firstCardID := awaitNibWaitingCard(t, h, decisions, 1)

	decisions.answer(firstCardID, `{"selected_option":"reject"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	secondCardID := awaitNibWaitingCard(t, h, decisions, 2)
	require.NotEqual(t, firstCardID, secondCardID)

	resp, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	assert.Equal(t, run.DecisionStatusAnswered, findListedDecision(t, resp, firstCardID).Status)
	second := findListedDecision(t, resp, secondCardID)
	assert.Equal(t, run.DecisionStatusPending, second.Status)
	assert.ElementsMatch(t, []string{"approve", "reject"}, second.Options)

	decisions.answer(secondCardID, `{"selected_option":"approve"}`)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	assert.Equal(t, 1, h.actionDisp.dispatchCount())
	submits := nibTasks.submitCount()

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	assert.Equal(t, submits, nibTasks.submitCount(), "replay must not re-submit corrected work")
	assert.Equal(t, 1, h.actionDisp.dispatchCount(), "replay must not re-run the passed chain")
	assert.Equal(t, 2, decisions.decisionCount(), "the rejected answer must not be replayed as a new card")
	slots.assertZero(t)
}

// TestRunActor_NibOnlyHumanTrapRejectionReworksAndRegates covers QC-002: a valid rejection in
// nib-only mode completes rework without a legacy NodeController, parks at a fresh gate, and
// finishes idempotently after approval.
func TestRunActor_NibOnlyHumanTrapRejectionReworksAndRegates(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h, nibTasks := startNibOnlyAfterChainRun(t, "run-qc002-rework", decisions, slots, nibHumanTrapRoots)
	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	firstCardID := awaitNibWaitingCard(t, h, decisions, 1)

	decisions.answer(firstCardID, `{"selected_option":"reject","answer_text":"please revise"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return nibTasks.submitCount() >= 2 },
		5*time.Second, 2*time.Millisecond, "rework must dispatch a fresh worker generation through nib")

	rewound := afterChainNode(t, h, "worker.w1")
	require.Equal(t, uint64(2), rewound.CurrentEpoch, "rework must advance the caller epoch")
	recordNodeSuccessAtEpoch(t, h, "worker.w1", workBranch, shaW1, rewound.CurrentEpoch)
	secondCardID := awaitNibWaitingCard(t, h, decisions, 2)
	require.NotEqual(t, firstCardID, secondCardID, "the fresh gate must issue a new taskless card")
	assert.Zero(t, h.actionDisp.dispatchCount())

	decisions.answer(secondCardID, `{"selected_option":"approve"}`)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	assert.Equal(t, 1, h.actionDisp.dispatchCount())
	submits := nibTasks.submitCount()

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	assert.Equal(t, submits, nibTasks.submitCount(), "replay must not duplicate reworked tasks")
	assert.Equal(t, 1, h.actionDisp.dispatchCount())
	slots.assertZero(t)
}

// TestRunActor_ZeroSlotActionSelectsTolerationEligibleWorker covers QC-006: zero-slot worker
// selection still enforces worker taints against the step tolerations.
func TestRunActor_ZeroSlotActionSelectsTolerationEligibleWorker(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc006-eligible", afterSlotRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	h.procLister.mu.Lock()
	h.procLister.processes = []registry.ProcessRecord{
		{ProcessID: "proc-a", AppID: "worker-a", Status: registry.StatusHealthy, Taints: []string{"other-zone"}},
		{ProcessID: "proc-b", AppID: "worker-b", Status: registry.StatusHealthy, Taints: []string{"canary-zone"}},
	}
	h.procLister.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	require.Eventually(t, func() bool { return h.actionDisp.dispatchCount() == 1 },
		5*time.Second, 2*time.Millisecond, "eligible worker must receive the after action")
	calls := h.actionDisp.callsSnapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "worker-b", calls[0].AppID, "tainted ineligible worker must never be selected")
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	slots.assertZero(t)
}

// TestRunActor_ZeroSlotActionFailsWithNoEligibleWorker covers QC-006: when every healthy worker
// is tainted beyond the step tolerations, the action must not run on any of them.
func TestRunActor_ZeroSlotActionFailsWithNoEligibleWorker(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc006-ineligible", afterSlotRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	h.procLister.mu.Lock()
	h.procLister.processes = []registry.ProcessRecord{
		{ProcessID: "proc-a", AppID: "worker-a", Status: registry.StatusHealthy, Taints: []string{"other-zone"}},
	}
	h.procLister.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterNode(t, h, "worker.w1", run.StatusFailed)
	assert.Zero(t, h.actionDisp.dispatchCount(), "no tainted ineligible worker may run the action")
	slots.assertZero(t)
}

// TestRunActor_WebhookTrapObservationAdvancesWithoutWorkerPoll covers QC-007: the RunActor-side
// control-plane observation advances a parked webhook trap without a worker poll or slot lease.
func TestRunActor_WebhookTrapObservationAdvancesWithoutWorkerPoll(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc007-webhook", zeroSlotProbeRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	h.procLister.mu.Lock()
	h.procLister.processes = nil
	h.procLister.mu.Unlock()
	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, run.StatusArmed)
	startCallsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	assert.Zero(t, h.actionDisp.pollCount(), "arming must not require a worker poll to park the gate")

	rec := afterChainNode(t, h, "worker.w1")
	waitingResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, &run.WebhookTrapObservationReq{
		HostNodeAddr: "worker.w1",
		StepIndex:    0,
		Epoch:        rec.CurrentEpoch,
		State:        "WAITING",
		Summary:      "still pending",
	})
	require.NoError(t, err)
	require.NotNil(t, waitingResp)
	assert.True(t, waitingResp.Accepted)
	assert.Equal(t, run.StatusArmed, afterChainNode(t, h, "worker.w1").AfterSteps[0].Status)
	assert.Zero(t, h.actionDisp.pollCount(), "control-plane observation must not poll a worker")
	slots.assertZero(t)

	passResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, &run.WebhookTrapObservationReq{
		HostNodeAddr: "worker.w1",
		StepIndex:    0,
		Epoch:        rec.CurrentEpoch,
		State:        "PASS",
		Summary:      "ready",
	})
	require.NoError(t, err)
	require.NotNil(t, passResp)
	assert.True(t, passResp.Accepted)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	assert.Zero(t, h.actionDisp.pollCount(), "the gate must advance without a worker poll")
	assert.Equal(t, startCallsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"the webhook transition must not create a placeholder worker task")
	slots.assertZero(t)
}

// TestRunActor_NibOnlyPRClosedContinueReworkDispatchesFreshGeneration covers QC-009: a nib-only
// RunActor must continue rework after PR_CLOSED without a legacy NodeController, dispatching
// exactly one fresh nib generation and staying idempotent on replay.
func TestRunActor_NibOnlyPRClosedContinueReworkDispatchesFreshGeneration(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	body := prClosedTrapRoots + strings.ReplaceAll(probeTrapWorkerTail, "%AFTER%", "[trap.github_pr.ship]")
	h, nibTasks := startNibOnlyAfterChainRun(t, "run-qc009-nib-pr-closed", decisions, slots, body)
	h.procLister.mu.Lock()
	h.procLister.processes = nil
	h.procLister.mu.Unlock()
	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	armed := awaitAfterStepStatus(t, h, "worker.w1", 0, run.StatusArmed)
	startCallsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls

	observation, err := h.runActor.OnWebhookTrapObservation(h.ctx, &run.WebhookTrapObservationReq{
		HostNodeAddr: "worker.w1",
		StepIndex:    0,
		Epoch:        armed.CurrentEpoch,
		State:        "PR_CLOSED",
		Summary:      "PR #42 was closed without being merged",
		Details: map[string]string{
			"pr_number": "42",
			"url":       "https://github.com/example/sofa/pull/42",
			"reason":    "closed",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, observation)
	assert.True(t, observation.Accepted)
	awaitRunStatus(t, h, run.RunStatusWaitingHuman)
	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)
	require.Equal(t, 1, nibTasks.submitCount(), "initial dispatch must submit one worker generation")

	answer, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "continue_rework",
	})
	require.NoError(t, err)
	require.NotNil(t, answer)
	assert.True(t, answer.Accepted)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return nibTasks.submitCount() >= 2 },
		5*time.Second, 2*time.Millisecond, "continue_rework must dispatch a fresh nib generation")

	rewound := afterChainNode(t, h, "worker.w1")
	assert.Equal(t, uint64(2), rewound.CurrentEpoch, "continue_rework must advance the caller epoch locally")
	submissions := nibTasks.snapshot()
	require.Len(t, submissions, 2, "continue_rework must dispatch exactly one fresh generation")
	assert.Equal(t, uint64(1), submissions[0].Generation)
	assert.Equal(t, uint64(2), submissions[1].Generation)
	assert.Equal(t, startCallsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"nib-only continuation must not create a legacy placeholder task")

	_, err = h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "continue_rework",
	})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	assert.Equal(t, 2, nibTasks.submitCount(), "replaying the answered card must not duplicate dispatch")
	slots.assertZero(t)
}

const nibMergeReworkRoots = `
worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Implement"
}

worker "other" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Unrelated"
}

merge "integrate" {
  upstream    = source.project
  sources     = [worker.impl]
  max_reworks = 2
}
`

// TestRunActor_NibOnlyMergeReworkDispatchesFreshGeneration covers QC-004: a real Merge
// MergeStatusReworkSource notice must pass through the public RunActor path with no legacy
// NodeController, reset only the source worker to Generation 3 with the rework base pair, and
// dispatch exactly one fresh Nib TaskSpec. Replaying the same notice must be fenced without
// creating Generation 4 or touching an unrelated worker.
func TestRunActor_NibOnlyMergeReworkDispatchesFreshGeneration(t *testing.T) {
	t.Parallel()
	const runID = "run-qc004-nib-merge-rework"
	const reworkBranch = "refs/heads/rework-result"
	const newTargetSHA = shaMerge2

	nibTasks := &nibOnlyTaskClient{}
	h := startAfterChainRunWithNodeControllerTuned(
		t,
		runID,
		nibMergeReworkRoots,
		func(*fakeNodeController) run.NodeController { return nil },
		func(opts *run.RunOptions) {
			opts.NibBridge = run.NewNibTaskBridge(nibTasks, nil)
		},
	)

	initialSubmissions := nibTasks.snapshot()
	var implOwner model.OwnerRef
	for _, spec := range initialSubmissions {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr == "worker.impl" {
			implOwner = spec.Owner
			break
		}
	}
	require.NotEmpty(t, implOwner.ID, "initial Nib dispatch must include worker.impl")
	implGeneration2TaskID := model.TaskID(implOwner, 2)

	initialState := loadPersistedRunStateMap(t, h.runSM)
	otherBefore := persistedNodeRecord(t, initialState, "worker.other")
	otherFields := []string{"task_id", "generation", "current_epoch", "status", "based_source", "base_sha"}
	otherBeforeValues := make([]any, len(otherFields))
	for i, field := range otherFields {
		otherBeforeValues[i] = otherBefore[field]
	}

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		implRec := persistedNodeRecord(t, state, "worker.impl")
		implRec["task_id"] = implGeneration2TaskID
		implRec["generation"] = float64(2)
		implRec["current_epoch"] = float64(1)
		implRec["status"] = string(run.StatusRunning)

		mergeRec := persistedNodeRecord(t, state, "merge.integrate")
		mergeRec["merge_epoch"] = float64(1)
		mergeRec["current_epoch"] = float64(1)
		mergeRec["status"] = string(run.StatusRunning)
		mergeRec["merge_candidates"] = map[string]any{
			"worker.impl": map[string]any{
				"source_epoch": float64(1),
				"state":        string(protocol.MergeTrackEnqueued),
			},
		}
	})

	notice := &merge.MergeCandidateNotification{
		RunID:          runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.impl",
		SourceEpoch:    1,
		TargetBranch:   reworkBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    reworkBranch,
			LatestTargetSHA: newTargetSHA,
			FailureReport:   "rebase conflict",
		},
		OccurredAt: time.Now().UTC(),
	}
	resp, err := h.runActor.OnMergeCandidateResult(h.ctx, notice)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Accepted)
	assert.False(t, resp.Duplicate)
	assert.False(t, resp.IgnoredStale)

	afterNotice := loadPersistedRunStateMap(t, h.runSM)
	implAfterNotice := persistedNodeRecord(t, afterNotice, "worker.impl")
	assert.Equal(t, float64(3), implAfterNotice["generation"],
		"merge rework must advance the source generation exactly once")
	assert.Equal(t, reworkBranch, implAfterNotice["based_source"])
	assert.Equal(t, newTargetSHA, implAfterNotice["base_sha"])
	assert.Equal(t, string(run.StatusPending), implAfterNotice["status"])

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "merge_rework"})
	require.NoError(t, err)

	afterReconcile := nibTasks.snapshot()
	require.Len(t, afterReconcile, len(initialSubmissions)+1,
		"rework reconcile must dispatch exactly one replacement worker task")
	var freshImplSpec model.TaskSpec
	for _, spec := range afterReconcile[len(initialSubmissions):] {
		payload, decodeErr := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, decodeErr)
		if payload.NodeAddr == "worker.impl" {
			freshImplSpec = spec
			break
		}
	}
	require.NotEmpty(t, freshImplSpec.TaskID, "worker.impl must receive a fresh TaskSpec")
	assert.Equal(t, uint64(3), freshImplSpec.Generation)
	assert.Equal(t, implOwner, freshImplSpec.Owner)
	assert.NotEqual(t, implGeneration2TaskID, freshImplSpec.TaskID)
	assert.Equal(t, model.TaskID(implOwner, 3), freshImplSpec.TaskID)
	freshPayload, err := runner.DecodeSofaWorkerTaskPayload(freshImplSpec.Payload)
	require.NoError(t, err)
	assert.Equal(t, reworkBranch, freshPayload.BasedSource,
		"fresh worker payload must carry the rework target branch")
	assert.Equal(t, newTargetSHA, freshPayload.BaseSHA,
		"fresh worker payload must carry the rework target SHA")
	assert.Equal(t, uint64(2), freshPayload.Epoch)

	replayResp, err := h.runActor.OnMergeCandidateResult(h.ctx, notice)
	require.NoError(t, err)
	require.NotNil(t, replayResp)
	assert.True(t, replayResp.Accepted)
	assert.True(t, replayResp.IgnoredStale, "redelivered source-epoch notice must be fenced")
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "merge_rework_replay"})
	require.NoError(t, err)

	assert.Equal(t, len(initialSubmissions)+1, nibTasks.submitCount(),
		"notice replay must not submit another worker task")
	finalState := loadPersistedRunStateMap(t, h.runSM)
	finalImpl := persistedNodeRecord(t, finalState, "worker.impl")
	assert.Equal(t, float64(3), finalImpl["generation"], "notice replay must not create Generation 4")
	assert.Equal(t, freshImplSpec.TaskID, finalImpl["task_id"])
	otherAfter := persistedNodeRecord(t, finalState, "worker.other")
	for i, field := range otherFields {
		assert.Equal(t, otherBeforeValues[i], otherAfter[field],
			"unrelated worker field %s must remain unchanged", field)
	}
}

// TestRunActor_WebhookProbeRejectsPRClosedPreservingArmedGate covers QC-010: a PR_CLOSED
// observation aimed at a probe must be rejected before mutating the armed gate or creating a card.
func TestRunActor_WebhookProbeRejectsPRClosedPreservingArmedGate(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc010-probe-pr-closed", zeroSlotProbeRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	h.procLister.mu.Lock()
	h.procLister.processes = nil
	h.procLister.mu.Unlock()
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, run.StatusArmed)
	awaitAfterStepSettled(t, h, "worker.w1", 0)
	armed := afterChainNode(t, h, "worker.w1")
	reminderName := run.TrapPollReminderName("worker.w1", 0, armed.CurrentEpoch)
	require.True(t, h.remSched.isRegistered(reminderName), "armed probe must register its poll reminder")
	pollInFlightBefore := armed.AfterSteps[0].PollInFlight
	pollsBefore := h.actionDisp.pollCount()

	resp, err := h.runActor.OnWebhookTrapObservation(h.ctx, &run.WebhookTrapObservationReq{
		HostNodeAddr: "worker.w1",
		StepIndex:    0,
		Epoch:        armed.CurrentEpoch,
		State:        "PR_CLOSED",
		Details:      map[string]string{"pr_number": "42"},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.Accepted, "PR_CLOSED must be rejected for a probe trap")
	assert.Equal(t, run.ErrCodeInvalidInput, resp.ErrorCode)

	afterReject := afterChainNode(t, h, "worker.w1")
	require.Len(t, afterReject.AfterSteps, 1)
	assert.Equal(t, run.StatusArmed, afterReject.AfterSteps[0].Status,
		"rejected PR_CLOSED must keep the probe armed")
	assert.Equal(t, pollInFlightBefore, afterReject.AfterSteps[0].PollInFlight,
		"rejected PR_CLOSED must preserve poll-in-flight state")
	assert.True(t, h.remSched.isRegistered(reminderName),
		"rejected PR_CLOSED must keep the poll reminder registered")
	assert.Equal(t, pollsBefore, h.actionDisp.pollCount(),
		"rejected PR_CLOSED must not dispatch or mutate a worker poll")
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status,
		"rejected PR_CLOSED must not park the run waiting for a human")
	listed, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	assert.Empty(t, listed.Decisions, "a probe must never receive a PR-closed card")

	passResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, &run.WebhookTrapObservationReq{
		HostNodeAddr: "worker.w1",
		StepIndex:    0,
		Epoch:        armed.CurrentEpoch,
		State:        "PASS",
		Summary:      "ready",
	})
	require.NoError(t, err)
	require.NotNil(t, passResp)
	assert.True(t, passResp.Accepted, "the armed probe must still accept PASS")
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	slots.assertZero(t)
}

// TestRunActor_MergeHumanTrapRerunRequiresFreshEpochApproval covers QC-011: a rerun of a merge
// whose after chain contains a human trap must not consume the prior epoch's approval. The new
// epoch must create and wait on its own taskless card.
func TestRunActor_MergeHumanTrapRerunRequiresFreshEpochApproval(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h, _ := startNibOnlyAfterChainRun(t, "run-qc011-merge-rerun", decisions, slots, mergeHumanTrapRoots)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	completeSuccessfulMergeCandidate(t, h, awaitMergeEnqueueForEpoch(t, h, "merge.integrate", 1), shaMerge)

	firstCardID := awaitNibWaitingCardForHost(t, h, decisions, "merge.integrate", 1)
	assert.True(t, strings.HasSuffix(firstCardID, "-0-1"),
		"merge epoch-1 human trap card id must carry MergeEpoch: %s", firstCardID)
	decisions.answer(firstCardID, `{"selected_option":"approve"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "merge.integrate", run.StatusSucceeded)

	rerun, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "merge.integrate",
		Reason:   "qc011 merge rerun with a different commit",
	})
	require.NoError(t, err)
	require.True(t, rerun.Accepted, rerun.ErrorMessage)
	completeSuccessfulMergeCandidate(t, h, awaitMergeEnqueueForEpoch(t, h, "merge.integrate", 2), shaMerge2)

	secondCardID := awaitNibWaitingCardForHost(t, h, decisions, "merge.integrate", 2)
	assert.NotEqual(t, firstCardID, secondCardID, "rerun must issue a distinct epoch-2 card")
	assert.True(t, strings.HasSuffix(secondCardID, "-0-2"),
		"merge epoch-2 human trap card id must carry MergeEpoch: %s", secondCardID)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "stale_approval_probe"})
	require.NoError(t, err)
	waiting := afterChainNode(t, h, "merge.integrate")
	assert.Equal(t, run.StatusWaitingHuman, waiting.AfterSteps[0].Status,
		"the previous epoch approval must not complete the rerun")
	assert.NotEqual(t, run.StatusSucceeded, waiting.Status,
		"the rerun merge must remain parked until its own card is answered")

	listed, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: "merge.integrate"})
	require.NoError(t, err)
	second := findListedDecision(t, listed, secondCardID)
	assert.Equal(t, uint64(2), second.Epoch, "persisted card metadata must use MergeEpoch")
	assert.Equal(t, shaMerge2, second.CommitSHA, "the fresh card must review the rerun commit")

	decisions.answer(secondCardID, `{"selected_option":"approve"}`)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "merge.integrate", run.StatusSucceeded)
	slots.assertZero(t)
}

// TestRunActor_MergeWebhookReplayFencedByMergeEpoch covers QC-012: replaying the PASS observation
// accepted by merge epoch 1 after a rerun into epoch 2 must be ignored, while a current-epoch
// observation advances the new gate.
func TestRunActor_MergeWebhookReplayFencedByMergeEpoch(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc012-merge-webhook", mergeProbeTrapRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	h.procLister.mu.Lock()
	h.procLister.processes = nil
	h.procLister.mu.Unlock()
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	completeSuccessfulMergeCandidate(t, h, awaitMergeEnqueueForEpoch(t, h, "merge.integrate", 1), shaMerge)
	awaitAfterStepStatus(t, h, "merge.integrate", 0, run.StatusArmed)
	awaitAfterStepSettled(t, h, "merge.integrate", 0)
	require.True(t, h.remSched.isRegistered(run.TrapPollReminderName("merge.integrate", 0, 1)),
		"merge epoch-1 probe must register its epoch-1 reminder")

	firstReq := &run.WebhookTrapObservationReq{
		HostNodeAddr: "merge.integrate",
		StepIndex:    0,
		Epoch:        1,
		State:        "PASS",
		Summary:      "ready",
	}
	firstResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, firstReq)
	require.NoError(t, err)
	require.NotNil(t, firstResp)
	assert.True(t, firstResp.Accepted)
	awaitAfterNode(t, h, "merge.integrate", run.StatusSucceeded)

	rerun, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "merge.integrate",
		Reason:   "qc012 merge rerun with a different commit",
	})
	require.NoError(t, err)
	require.True(t, rerun.Accepted, rerun.ErrorMessage)
	completeSuccessfulMergeCandidate(t, h, awaitMergeEnqueueForEpoch(t, h, "merge.integrate", 2), shaMerge2)
	awaitAfterStepStatus(t, h, "merge.integrate", 0, run.StatusArmed)
	awaitAfterStepSettled(t, h, "merge.integrate", 0)
	require.True(t, h.remSched.isRegistered(run.TrapPollReminderName("merge.integrate", 0, 2)),
		"merge epoch-2 probe must register its epoch-2 reminder")

	staleResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, firstReq)
	require.NoError(t, err)
	require.NotNil(t, staleResp)
	assert.False(t, staleResp.Accepted, "replayed epoch-1 PASS must not release the epoch-2 gate")
	assert.True(t, staleResp.IgnoredStale)
	afterStale := afterChainNode(t, h, "merge.integrate")
	assert.Equal(t, run.StatusArmed, afterStale.AfterSteps[0].Status)
	assert.NotEqual(t, run.StatusSucceeded, afterStale.Status)
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)

	secondReq := *firstReq
	secondReq.Epoch = 2
	secondReq.Summary = "ready after rerun"
	secondResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, &secondReq)
	require.NoError(t, err)
	require.NotNil(t, secondResp)
	assert.True(t, secondResp.Accepted)
	awaitAfterNode(t, h, "merge.integrate", run.StatusSucceeded)
	slots.assertZero(t)
}

const hostSandboxAfterActionRoots = `
sandbox "host_env" {
  runtime = "host"
}

action "tool" "publish" {
  tool    = go_tool.list.id
  sandbox = sandbox.host_env
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  sandbox       = sandbox.host_env
  after         = [action.tool.publish]
}
`

const hostSandboxProbeTrapRoots = `
sandbox "host_env" {
  runtime = "host"
}

trap "probe" "gate" {
  tool    = go_tool.list.id
  sandbox = sandbox.host_env
  pass_on = ["ready"]
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  sandbox       = sandbox.host_env
  after         = [trap.probe.gate]
}
`

func setMixedHostWorkerPool(h *runHarness) {
	h.procLister.mu.Lock()
	h.procLister.processes = []registry.ProcessRecord{
		{ProcessID: "proc-a", AppID: "worker-a", Status: registry.StatusHealthy, ActiveSlots: 0, AllowHostSandbox: false},
		{ProcessID: "proc-b", AppID: "worker-b", Status: registry.StatusHealthy, ActiveSlots: 2, AllowHostSandbox: true},
		{ProcessID: "proc-c", AppID: "worker-c", Status: registry.StatusHealthy, ActiveSlots: 1, AllowHostSandbox: true},
	}
	h.procLister.mu.Unlock()
}

// TestRunActor_ZeroSlotHostSandboxActionSelectsHostCapableWorker covers QC-013: a host-sandbox
// action must filter out workers that disallow host execution before ranking the eligible pool by
// load, without claiming any scheduler slot.
func TestRunActor_ZeroSlotHostSandboxActionSelectsHostCapableWorker(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc013-host-action", hostSandboxAfterActionRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	setMixedHostWorkerPool(h)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)

	calls := h.actionDisp.callsSnapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "worker-c", calls[0].AppID,
		"host sandbox must ignore the host-disabled idle worker and pick the least loaded host-capable worker")
	assert.Equal(t, "host", calls[0].Req.Sandbox.Runtime)
	slots.assertZero(t)
}

// TestRunActor_ZeroSlotHostSandboxProbeSelectsHostCapableWorker covers QC-013 for probe traps:
// host-sandbox probes must use the same read-only host eligibility filter before load ordering.
func TestRunActor_ZeroSlotHostSandboxProbeSelectsHostCapableWorker(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-qc013-host-probe", hostSandboxProbeTrapRoots, func(opts *run.RunOptions) {
		opts.SlotManager = slots
	})
	setMixedHostWorkerPool(h)
	h.actionDisp.queuePolls(runner.PollTrapResponse{State: "PASS", Summary: "ready"})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	calls := awaitPolls(t, h, 1)
	require.NotEmpty(t, calls)
	assert.Equal(t, "worker-c", calls[0].AppID,
		"host sandbox probe must ignore the host-disabled idle worker and pick the least loaded host-capable worker")
	assert.Equal(t, "host", calls[0].Req.Sandbox.Runtime)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	slots.assertZero(t)
}

// TestRunActor_NibOnlyWorkerRerunRequiresFreshHumanTrapDecision covers QC-014: rerunning a worker
// in nib-only mode advances the trap epoch with the fresh generation, so the previous approval
// cannot release the rerun; a distinct pending card must be answered first.
func TestRunActor_NibOnlyWorkerRerunRequiresFreshHumanTrapDecision(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h, nibTasks := startNibOnlyAfterChainRun(t, "run-qc014-human-rerun", decisions, slots, nibHumanTrapRoots)
	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	firstCardID := awaitNibWaitingCard(t, h, decisions, 1)
	decisions.answer(firstCardID, `{"selected_option":"approve"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	require.Equal(t, 1, h.actionDisp.dispatchCount())

	rerun, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "qc014 fresh generation"})
	require.NoError(t, err)
	require.True(t, rerun.Accepted, rerun.ErrorMessage)
	require.Eventually(t, func() bool { return nibTasks.submitCount() >= 2 }, 5*time.Second, 2*time.Millisecond)
	submits := nibTasks.snapshot()
	require.Len(t, submits, 2)
	assert.Equal(t, uint64(2), submits[1].Generation, "rerun must dispatch generation 2 through nib")

	rerunEpoch := afterChainNode(t, h, "worker.w1").CurrentEpoch
	recordNodeSuccessAtEpoch(t, h, "worker.w1", workBranch, shaW1, rerunEpoch)
	secondCardID := awaitNibWaitingCard(t, h, decisions, 2)
	assert.NotEqual(t, firstCardID, secondCardID, "rerun must issue a fresh pending human card")
	assert.True(t, strings.HasSuffix(secondCardID, "-0-2"),
		"rerun trap card id must carry the generation-2 trap epoch: %s", secondCardID)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "stale_approval_probe"})
	require.NoError(t, err)
	waiting := afterChainNode(t, h, "worker.w1")
	assert.Equal(t, run.StatusWaitingHuman, waiting.AfterSteps[0].Status,
		"the previous generation approval must not release the rerun gate")
	assert.NotEqual(t, run.StatusSucceeded, waiting.Status)
	assert.Equal(t, 1, h.actionDisp.dispatchCount(), "the rerun after action must wait for fresh approval")

	listed, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), findListedDecision(t, listed, secondCardID).Epoch,
		"the exposed pending card epoch must match the fresh generation")

	decisions.answer(secondCardID, `{"selected_option":"approve"}`)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	assert.Equal(t, 2, h.actionDisp.dispatchCount())
	slots.assertZero(t)
}

// TestRunActor_NibOnlyWorkerRerunFencesStaleProbeWebhook covers QC-014 for webhook-class traps:
// replaying the prior generation's PASS after a nib-only rerun must be ignored, while a fresh
// generation-2 observation advances the new gate.
func TestRunActor_NibOnlyWorkerRerunFencesStaleProbeWebhook(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h, nibTasks := startNibOnlyAfterChainRun(t, "run-qc014-webhook-rerun", nil, slots, zeroSlotProbeRoots)
	h.procLister.mu.Lock()
	h.procLister.processes = nil
	h.procLister.mu.Unlock()
	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, run.StatusArmed)
	awaitAfterStepSettled(t, h, "worker.w1", 0)

	firstReq := &run.WebhookTrapObservationReq{
		HostNodeAddr: "worker.w1",
		StepIndex:    0,
		Epoch:        1,
		State:        "PASS",
		Summary:      "ready",
	}
	firstResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, firstReq)
	require.NoError(t, err)
	require.NotNil(t, firstResp)
	assert.True(t, firstResp.Accepted)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)

	rerun, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "qc014 webhook rerun"})
	require.NoError(t, err)
	require.True(t, rerun.Accepted, rerun.ErrorMessage)
	require.Eventually(t, func() bool { return nibTasks.submitCount() >= 2 }, 5*time.Second, 2*time.Millisecond)
	submits := nibTasks.snapshot()
	require.Len(t, submits, 2)
	assert.Equal(t, uint64(2), submits[1].Generation, "rerun must dispatch generation 2 through nib")

	rerunEpoch := afterChainNode(t, h, "worker.w1").CurrentEpoch
	recordNodeSuccessAtEpoch(t, h, "worker.w1", workBranch, shaW1, rerunEpoch)
	awaitAfterStepStatus(t, h, "worker.w1", 0, run.StatusArmed)
	awaitAfterStepSettled(t, h, "worker.w1", 0)
	require.True(t, h.remSched.isRegistered(run.TrapPollReminderName("worker.w1", 0, 2)),
		"rerun probe must register its generation-2 reminder")

	staleResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, firstReq)
	require.NoError(t, err)
	require.NotNil(t, staleResp)
	assert.False(t, staleResp.Accepted, "replayed generation-1 PASS must not release the rerun gate")
	assert.True(t, staleResp.IgnoredStale)
	afterStale := afterChainNode(t, h, "worker.w1")
	assert.Equal(t, run.StatusArmed, afterStale.AfterSteps[0].Status)
	assert.NotEqual(t, run.StatusSucceeded, afterStale.Status)

	secondReq := *firstReq
	secondReq.Epoch = 2
	secondReq.Summary = "ready after rerun"
	secondResp, err := h.runActor.OnWebhookTrapObservation(h.ctx, &secondReq)
	require.NoError(t, err)
	require.NotNil(t, secondResp)
	assert.True(t, secondResp.Accepted)
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	slots.assertZero(t)
}

// TestRunActor_NibMergeReworkWithClientProviderDoesNotAutoWireNodeController is the Issue #119
// regression test: in sofa server, RunOptions sets ClientProvider alongside NibClient/NibBridge
// with NodeController left nil. NewRunActor must NOT auto-wire a legacy DaprNodeController when
// NibClient or NibBridge is configured, so MergeStatusReworkSource takes applyNibReworkAdvance
// (advancing Generation and clearing TaskID) instead of invoking a non-existent legacy NodeActor.
func TestRunActor_NibMergeReworkWithClientProviderDoesNotAutoWireNodeController(t *testing.T) {
	t.Parallel()
	const runID = "run-119-nib-rework-with-client-provider"
	const reworkBranch = "refs/heads/rework-result"
	const newTargetSHA = shaMerge2

	nibTasks := &nibOnlyTaskClient{}
	h := startAfterChainRunWithNodeControllerTuned(
		t,
		runID,
		nibMergeReworkRoots,
		func(*fakeNodeController) run.NodeController { return nil },
		func(opts *run.RunOptions) {
			opts.ClientProvider = func() dapr.Client { return nil }
			opts.NibBridge = run.NewNibTaskBridge(nibTasks, nil)
		},
	)

	initialSubmissions := nibTasks.snapshot()
	var implOwner model.OwnerRef
	for _, spec := range initialSubmissions {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr == "worker.impl" {
			implOwner = spec.Owner
			break
		}
	}
	require.NotEmpty(t, implOwner.ID, "initial Nib dispatch must include worker.impl")
	implGen1TaskID := model.TaskID(implOwner, 1)

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		implRec := persistedNodeRecord(t, state, "worker.impl")
		implRec["task_id"] = implGen1TaskID
		implRec["generation"] = float64(1)
		implRec["current_epoch"] = float64(1)
		implRec["status"] = string(run.StatusSucceeded)

		mergeRec := persistedNodeRecord(t, state, "merge.integrate")
		mergeRec["merge_epoch"] = float64(1)
		mergeRec["current_epoch"] = float64(1)
		mergeRec["status"] = string(run.StatusRunning)
		mergeRec["merge_candidates"] = map[string]any{
			"worker.impl": map[string]any{
				"source_epoch": float64(1),
				"state":        string(protocol.MergeTrackEnqueued),
			},
		}
	})

	notice := &merge.MergeCandidateNotification{
		RunID:          runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.impl",
		SourceEpoch:    1,
		TargetBranch:   reworkBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    reworkBranch,
			LatestTargetSHA: newTargetSHA,
			FailureReport:   "gatekeeper failed",
		},
		OccurredAt: time.Now().UTC(),
	}
	resp, err := h.runActor.OnMergeCandidateResult(h.ctx, notice)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Accepted)

	// Because opts.ClientProvider is set, RunActor is in async mode: OnMergeCandidateResult
	// persists MergeTrackReworkAdvancing and defers applyReconcileReworkAdvances to Reconcile.
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "merge_rework_issue_119"})
	require.NoError(t, err)

	afterReconcileState := loadPersistedRunStateMap(t, h.runSM)
	implAfter := persistedNodeRecord(t, afterReconcileState, "worker.impl")
	assert.Equal(t, float64(2), implAfter["generation"],
		"merge rework must advance nib generation from 1 to 2")
	assert.Equal(t, reworkBranch, implAfter["based_source"])
	assert.Equal(t, newTargetSHA, implAfter["base_sha"])

	afterReconcile := nibTasks.snapshot()
	require.Len(t, afterReconcile, len(initialSubmissions)+1,
		"rework reconcile must dispatch a fresh generation-2 TaskSpec")
	freshSpec := afterReconcile[len(afterReconcile)-1]
	assert.Equal(t, uint64(2), freshSpec.Generation)
	assert.NotEqual(t, implGen1TaskID, freshSpec.TaskID)
	assert.Equal(t, freshSpec.TaskID, implAfter["task_id"])
}
