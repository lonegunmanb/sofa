package run_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/require"
)

func TestIssue198_ForceSucceedPendingGitOpIdempotent(t *testing.T) {
	t.Parallel()
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-issue198-force-accept", fake)
	failed := failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, failed.TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	require.NoError(t, h.runActor.ReconcileNibTerminalReceipts(h.ctx))

	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	pub := &relayAsyncPublisher{}
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}
	req := run.ForceSucceedNodeReq{NodeAddr: "worker.w1", Reason: issue158Reason, ExpectedCheckpointSHA: issue158FinalSHA}
	first, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.True(t, first.Pending, "%+v", first)
	h.pumpAsync(t, "issue198 hold promotion")
	pubs := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, pubs, 1)

	// Recreate the actor while the original promotion owns the durable Git token.
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}
	before := loadPersistedRunStateMap(t, h.runSM)
	req.Reason = "a replay must not replace the original acceptance reason"
	replay, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.Equal(t, first, replay)
	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.w1")
	require.Equal(t, issue158Reason, rec["force_accept_reason"])
	require.Equal(t, before, loadPersistedRunStateMap(t, h.runSM), "a pending retry must not write run state")

	req.ExpectedCheckpointSHA = strings.Repeat("9", 40)
	conflict, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.Equal(t, run.ErrCodeConflict, conflict.ErrorCode)
	require.Equal(t, issue158FinalSHA, conflict.CheckpointSHA)
	require.Equal(t, before, loadPersistedRunStateMap(t, h.runSM))
	h.pumpAsync(t, "issue198 retry while pending")
	require.Equal(t, pubs, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion))

	publish := pubs[0]
	h.gitAdapter.setBranchSHA(publish.RepoURL, publish.Ref, publish.BaseSHA)
	result := run.GitTaskResultReq{
		RunID: h.runID, NodeAddr: publish.NodeAddr, Kind: publish.Kind, Token: publish.Token,
		Ref: publish.Ref, BaseSHA: publish.BaseSHA, ResolvedSHA: publish.BaseSHA, OccurredAt: h.clock.Now(),
	}
	applied, err := h.runActor.OnGitTaskResult(h.ctx, &result)
	require.NoError(t, err)
	require.True(t, applied.Accepted)
	settled := loadPersistedRunStateMap(t, h.runSM)
	duplicate, err := h.runActor.OnGitTaskResult(h.ctx, &result)
	require.NoError(t, err)
	require.True(t, duplicate.IgnoredStale)
	require.Equal(t, settled, loadPersistedRunStateMap(t, h.runSM))
	h.pumpAsync(t, "issue198 finalize promotion")
	require.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
	require.Len(t, h.events.eventsOfKind("node_force_accepted"), 1)
}

// A failed run is not reawakened by active-run recovery. Inject a failure on
// both scheduling transports after the acceptance has made it to storage.
func TestIssue198_ForceSucceedRetryRestoresScheduling(t *testing.T) {
	t.Parallel()
	h, fake, req := issue198FailedWorker(t, "run-issue198-retry-accept")
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	broken := &issue198Scheduling{err: context.DeadlineExceeded}
	issue198BindAsync(t, h, fake, disp, broken)
	first, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.True(t, first.Pending)
	require.Positive(t, broken.reminderCalls)
	require.Positive(t, broken.wakeCalls)
	require.Empty(t, broken.wakeSnapshot())
	require.Empty(t, disp.gitTasks())
	before := loadPersistedRunStateMap(t, h.runSM)

	restored := &issue198Scheduling{}
	issue198BindAsync(t, h, fake, disp, restored)
	req.Reason = "do not replace the saved acceptance"
	req.ExpectedCheckpointSHA = strings.Repeat("9", 40)
	conflict, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.Equal(t, run.ErrCodeConflict, conflict.ErrorCode)
	require.Equal(t, issue158FinalSHA, conflict.CheckpointSHA)
	require.Zero(t, restored.wakeCalls)
	require.Zero(t, restored.reminderCalls)

	req.ExpectedCheckpointSHA = issue158FinalSHA
	retry, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.Equal(t, first, retry)
	require.Equal(t, before, loadPersistedRunStateMap(t, h.runSM))
	require.Equal(t, 1, restored.reminderCalls)
	wakes := restored.wakeSnapshot()
	require.Len(t, wakes, 1)
	require.Equal(t, h.runID, wakes[0].TargetActorID)
	require.Equal(t, "Reconcile", wakes[0].TargetMethod)
	h.pumpAsync(t, wakes[0].Reason)
	issue198ConfirmAcceptance(t, h, disp)
}

func TestIssue198_ManualResumePreservesPendingForceAcceptance(t *testing.T) {
	t.Parallel()
	h, fake, req := issue198FailedWorker(t, "run-issue198-resume-accept")
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	issue198BindAsync(t, h, fake, disp, &issue198Scheduling{})
	first, err := h.runActor.ForceSucceedNode(h.ctx, &req)
	require.NoError(t, err)
	require.True(t, first.Pending)
	h.pumpAsync(t, "send promotion before resume")
	require.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1)
	before := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), req.NodeAddr)
	require.NotEmpty(t, before["pending_git_op"])
	submissions := fake.submissions()

	resume, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, resume.Resumed, "%+v", resume)
	h.pumpAsync(t, "resume while promotion is outstanding")
	after := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), req.NodeAddr)
	for _, key := range []string{"generation", "task_id", "force_accept_pending", "force_accept_reason", "force_accept_checkpoint_sha", "pending_git_op"} {
		require.Equal(t, before[key], after[key], key)
	}
	require.Equal(t, submissions, fake.submissions())
	require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.w3").Status)
	require.Empty(t, h.events.eventsOfKind("node_force_accepted"))
	issue198ConfirmAcceptance(t, h, disp)
	h.pumpAsync(t, "release downstream after its anchor confirms")
	require.Equal(t, run.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w3").Status)
	require.Len(t, fake.submissions(), len(submissions)+1)
}

func issue198FailedWorker(t *testing.T, id string) (*runHarness, *issue157NibClient, run.ForceSucceedNodeReq) {
	t.Helper()
	fake := newIssue157NibClient()
	h := startIssue157Run(t, id, fake)
	const addr = "worker.w1"
	failed := failIssue157Node(t, h, fake, addr, "qc exhausted")
	require.Equal(t, run.RunStatusFailed, qcRunStatus(t, h))
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, addr, seq)
	issue158PutCheckpoint(t, h, fake, failed.TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	require.NoError(t, h.runActor.ReconcileNibTerminalReceipts(h.ctx))
	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), addr)
	require.Equal(t, true, rec["base_anchor_published"])
	return h, fake, run.ForceSucceedNodeReq{NodeAddr: addr, Reason: issue158Reason, ExpectedCheckpointSHA: issue158FinalSHA}
}

func issue198ConfirmAcceptance(t *testing.T, h *runHarness, disp *captureTaskDispatcher) {
	t.Helper()
	pubs := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, pubs, 1)
	publish := pubs[0]
	h.gitAdapter.setBranchSHA(publish.RepoURL, publish.Ref, publish.BaseSHA)
	applied, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID: h.runID, NodeAddr: publish.NodeAddr, Kind: publish.Kind, Token: publish.Token,
		Ref: publish.Ref, BaseSHA: publish.BaseSHA, ResolvedSHA: publish.BaseSHA, OccurredAt: h.clock.Now(),
	})
	require.NoError(t, err)
	require.True(t, applied.Accepted)
	h.pumpAsync(t, "confirm saved acceptance")
	require.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
	events := h.events.eventsOfKind("node_force_accepted")
	require.Len(t, events, 1)
	require.Equal(t, issue158Reason, events[0]["reason"])
	require.Equal(t, issue158FinalSHA, events[0]["checkpoint_sha"])
}

type issue198Scheduling struct {
	relayAsyncPublisher
	run.ReminderScheduler
	err                      error
	reminderCalls, wakeCalls int
}

func (s *issue198Scheduling) EnsureReconcileReminder(ctx context.Context, actorType, actorID, name string, due, period time.Duration) error {
	s.reminderCalls++
	if s.err != nil {
		return s.err
	}
	return s.ReminderScheduler.EnsureReconcileReminder(ctx, actorType, actorID, name, due, period)
}

func (s *issue198Scheduling) PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error {
	s.wakeCalls++
	if s.err != nil {
		return s.err
	}
	return s.relayAsyncPublisher.PublishWake(ctx, wake)
}

func issue198BindAsync(t *testing.T, h *runHarness, fake *issue157NibClient, disp *captureTaskDispatcher, scheduling *issue198Scheduling) {
	t.Helper()
	scheduling.ReminderScheduler = h.remSched
	a := run.NewRunActor(run.RunOptions{
		Hooks: sofahooks.SofaRunHooks{}, RelayPublisher: scheduling, TaskDispatcher: disp,
		BlobStore: h.blobStore, BundleCacheRoot: t.TempDir(), MergeController: h.mergeCtrl,
		NibBridge: run.NewNibTaskBridge(fake, h.clock.Now), OperatorIndex: &operatorAdapter{op: h.opActor},
		ConfigManager: h.cfgMgr, EventPublisher: h.events, ReminderScheduler: scheduling,
		GitAdapter: h.gitAdapter, ProcessLister: h.procLister, Clock: h.clock.Now,
	})
	a.SetID(h.runID)
	a.SetStateManager(h.runSM)
	h.runActor, h.runClient = a, run.NewDirectRunClient(a)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: a}
}
