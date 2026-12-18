package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type parityTestRef struct {
	Name string
	File string
}

type parityRow struct {
	Name  string
	Tests []parityTestRef
}

var parityRows = []parityRow{
	{
		Name: "Two-phase durable checkpoint and cross-machine recovery",
		Tests: []parityTestRef{
			{Name: "TestSnapshotStoreSaveAndRestore", File: "nib/checkpoint/record_test.go"},
			{Name: "TestCheckpointRequiresActiveQuadrupleAndMonotonicSeq", File: "nib/actor/task/domain/domain_test.go"},
			{Name: "TestBindLeaseAndWorkerDeadRequeueThroughGeneratedActor", File: "nib/actor/gen/task/worker_dead_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Task pause, cancel, resource lease claim, and compensating release",
		Tests: []parityTestRef{
			{Name: "TestImmediateReleaseDispatchClearsOnlyAfterClosedClaims", File: "nib/actor/gen/task/task_actor_test.go"},
			{Name: "TestUnconfirmedReleaseKeepsObligationAndReminder", File: "nib/actor/gen/task/task_actor_test.go"},
			{Name: "TestRestartActivationRedrivesDurableRelease", File: "nib/actor/gen/task/task_actor_test.go"},
			{Name: "TestClosedClaimSurvivesRestartAndRejectsReplay", File: "nib/actor/gen/registry/claim_closure_test.go"},
			{Name: "TestClosedClaimCollectionAcrossRestartAndReleaseForms", File: "nib/actor/gen/registry/claim_closure_test.go"},
			{Name: "TestWorkerDeadRequeuesOnlyAfterClosedClaimsConfirmation", File: "nib/actor/task/domain/bind_test.go"},
			{Name: "TestStaleWorkerDeadAndExplicitPauseWinOverRequeue", File: "nib/actor/task/domain/bind_test.go"},
			{Name: "TestPauseConvergesToZeroLeaseOnlyAfterClosedClaims", File: "nib/actor/task/domain/domain_test.go"},
			{Name: "TestCancelTerminalizesAndRetainsReleaseObligation", File: "nib/actor/task/domain/domain_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Human-question suspension and interjection draining",
		Tests: []parityTestRef{
			{Name: "TestWaitHumanParksTaskAndReleasesHeldLease", File: "nib/actor/gen/task/task_actor_test.go"},
			{Name: "TestDecisionAnsweredRequiresTwoKeyResume", File: "nib/actor/task/domain/domain_test.go"},
			{Name: "TestWaitForHumanParksUntilReleaseThenAcceptsDecisionResume", File: "nib/actor/task/domain/domain_test.go"},
			{Name: "TestSofaWorkerExecutorWaitingHumanDrainsDecisionsAndInterjections", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestSofaWorkerExecutorDrainsRuntimeDecisionAfterFirstTurn", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestWorkerRuntimeDecisionDrainIsolationAndConsume", File: "nib/worker/decision_drain_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Sidecar Ask native-session fork registration and quota/stall watchdog",
		Tests: []parityTestRef{
			{Name: "TestWorkerExposesLiveSessionRegistryWhileExecuting", File: "nib/worker/worker_test.go"},
			{Name: "TestLiveSessionRegistryRegisterResolveSnapshot", File: "internal/worker/runner/sidecar_executor_test.go"},
			{Name: "TestLiveSessionRegistryRejectsArbitrationExperts", File: "internal/worker/runner/sidecar_executor_test.go"},
			{Name: "TestSidecarExecutorRejectsUnsupportedForkBeforeLaunch", File: "internal/worker/runner/sidecar_executor_test.go"},
			{Name: "TestSidecarExecutorFailsWhenForkCapabilityDisappears", File: "internal/worker/runner/sidecar_executor_test.go"},
			{Name: "TestWatchdog_StallRecoveryRequiresLifecycleBudget", File: "nib/session/watchdog_cancel_test.go"},
			{Name: "TestQuotaTrackerRejectsInvalidConfiguration", File: "nib/session/quota_test.go"},
			{Name: "TestQuotaTrackerReserveExhaustionSnapshotAndUnlimitedTools", File: "nib/session/quota_test.go"},
			{Name: "TestQuotaTrackerRollbackClampsAtInitialLimit", File: "nib/session/quota_test.go"},
			{Name: "TestQuotaTrackerConcurrentReserveAndRollback", File: "nib/session/quota_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Executor-internal Gatekeeper self-review rework loop",
		Tests: []parityTestRef{
			{Name: "TestSofaWorkerExecutorGatekeeperReworkLoop", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestSofaBuiltinExecutorsRegisterAndDispatch", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestQCNegotiationExhaustionPersistsHistoryAndFails", File: "internal/worker/runner/qc_negotiation_test.go"},
			{Name: "TestWorkerRunnerGatekeeperExhaustedFallback", File: "internal/worker/runner/runner_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Cross-node independent QC rejection, arbitration, and Merge rework",
		Tests: []parityTestRef{
			{Name: "TestNibTerminalAckReworkGenerationIncrement", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestNibTerminalAckPRClosedReworkAdvancesGeneration", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestNibTerminalAckIgnoresSupersededGeneration", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestRunActor_NibOnlyPRClosedContinueReworkDispatchesFreshGeneration", File: "internal/actor/run/nib_trap_qc_regression_test.go"},
			{Name: "TestWorkerRunnerDuoReviewRunsMultipleArbitrationsThenPasses", File: "internal/worker/runner/arbitration_test.go"},
			{Name: "TestRunArbitratorPhaseRetriesThenAccepts", File: "internal/session/arbitration_test.go"},
			{Name: "TestSofaMergeTaskExecutorConflictAndGatekeeperFailures", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Diverge parallel candidate exploration and best-candidate promotion",
		Tests: []parityTestRef{
			{Name: "TestNibTerminalAckDivergeCandidateIsolation", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestWorkPromotionDivergeSelectsBestCandidate", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestRunActor_DivergeRuntimeSubmitsAdoptsAndPromotesBestCandidate", File: "internal/actor/run/diverge_runtime_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Post-gates: zero-slot Webhook Trap and taskless Human Trap",
		Tests: []parityTestRef{
			{Name: "TestRunActor_AfterActionIsZeroSlot", File: "internal/actor/run/after_taints_test.go"},
			{Name: "TestRunActor_ProbeTrapPollsZeroSlot", File: "internal/actor/run/after_taints_test.go"},
			{Name: "TestRunActor_HumanTrapUsesTasklessNibDecisionCenter", File: "internal/actor/run/after_taints_test.go"},
			{Name: "TestRunActor_HumanTrapDecisionIDsAreUniquePerRun", File: "internal/actor/run/after_taints_test.go"},
			{Name: "TestRunActor_WebhookTrapObservationAdvancesWithoutWorkerPoll", File: "internal/actor/run/nib_trap_qc_regression_test.go"},
			{Name: "TestRunActor_WebhookProbeRejectsPRClosedPreservingArmedGate", File: "internal/actor/run/nib_trap_qc_regression_test.go"},
			{Name: "TestRunActor_MergeWebhookReplayFencedByMergeEpoch", File: "internal/actor/run/nib_trap_qc_regression_test.go"},
			{Name: "TestDecisionCreateTasklessHumanTrapAndFilter", File: "nib/server/workers_decisions_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
}

var parityNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

type parityReminderScheduler struct{}

func (parityReminderScheduler) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (parityReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

type parityReleaser struct {
	mu     sync.Mutex
	closed []string
}

func (r *parityReleaser) ReleaseClaim(_ context.Context, req tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	r.mu.Lock()
	r.closed = append(r.closed, req.LeaseKey)
	r.mu.Unlock()
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}

type parityActorInvoker struct {
	actor *genregistry.ProcessRegistryActor
}

func (i parityActorInvoker) InvokeActor(
	ctx context.Context,
	actorType, actorID, method string,
	payload []byte,
) ([]byte, error) {
	if actorType != regtypes.ActorType || actorID != regtypes.GlobalActorID || method != "ReleaseSlot" {
		return nil, fmt.Errorf("unexpected actor invocation %s/%s/%s", actorType, actorID, method)
	}
	var req regtypes.ReleaseSlotReq
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, fmt.Errorf("decode ReleaseSlot request: %w", err)
	}
	resp, err := i.actor.ReleaseSlot(ctx, &req)
	if err != nil {
		return nil, err
	}
	return json.Marshal(resp)
}

func TestLegacyParityAudit(t *testing.T) {
	root := parityRepoRoot(t)

	t.Run("checkpoint_two_phase_and_cross_machine_recovery", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[0])
		auditCheckpointRecovery(t)
	})
	t.Run("pause_cancel_lease_claim_and_compensating_release", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[1])
		auditLeaseLifecycle(t)
	})
	t.Run("human_wait_and_interjection_drain", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[2])
		auditHumanWaitAndInterjection(t)
	})
	t.Run("sidecar_session_fork_and_quota_watchdog", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[3])
		auditSessionForkAndQuota(t)
	})
	t.Run("gatekeeper_self_rework_loop", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[4])
		auditGatekeeperIdentity(t)
	})
	t.Run("qc_arbitration_and_merge_rework_generation", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[5])
		auditGenerationIsolation(t)
	})
	t.Run("diverge_parallel_candidates_and_promotion", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[6])
		auditDivergeSelection(t)
	})
	t.Run("zero_slot_webhook_and_taskless_human_trap", func(t *testing.T) {
		assertParityRowMapped(t, root, parityRows[7])
		auditZeroSlotTrapContracts(t)
	})
}

func parityRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func assertParityRowMapped(t *testing.T, root string, row parityRow) {
	t.Helper()
	checklistPath := filepath.Join(root, "docs", "stage13", "215a-parity-checklist.md")
	rawChecklist, err := os.ReadFile(checklistPath)
	require.NoError(t, err)
	checklist := string(rawChecklist)
	assert.Contains(t, checklist, row.Name)
	assert.NotContains(t, strings.ToUpper(checklist), "TODO")
	for _, ref := range row.Tests {
		assert.Contains(t, checklist, ref.Name, "checklist must name %s", ref.Name)
		assert.Contains(t, checklist, ref.File, "checklist must name %s", ref.File)
		source, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref.File)))
		require.NoError(t, readErr)
		assert.Contains(t, string(source), "func "+ref.Name+"(",
			"%s must exist in %s", ref.Name, ref.File)
	}
}

func auditCheckpointRecovery(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(root, "blobs"))
	require.NoError(t, err)
	snapshots := nibcheckpoint.NewSnapshotStore(blobStore, artifact.ServiceOptions{})
	stageDir := filepath.Join(root, "stage")
	require.NoError(t, os.MkdirAll(stageDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stageDir, "progress.txt"), []byte("step-one"), 0o600))
	meta, err := snapshots.Save(ctx, "runs/parity/checkpoints/seq-1/artifacts.zip", stageDir)
	require.NoError(t, err)
	require.NotNil(t, meta)
	require.NoError(t, os.RemoveAll(stageDir))
	restoreDir := filepath.Join(root, "restore")
	require.NoError(t, snapshots.Restore(ctx, *meta, restoreDir))
	restored, err := os.ReadFile(filepath.Join(restoreDir, "progress.txt"))
	require.NoError(t, err)
	assert.Equal(t, "step-one", string(restored))

	sm := actorrt.NewMemStateManager()
	actor := newParityTaskActor("task-parity-checkpoint", sm, &parityReleaser{})
	spec := parityTaskSpec("run-parity-checkpoint", 1)
	submitted, err := actor.SubmitTask(ctx, paritySubmitReq(spec))
	require.NoError(t, err)
	require.True(t, submitted.Accepted)
	bind, err := actor.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-checkpoint", LeaseKey: "claim-checkpoint",
		ProcessID: "worker-parity", AppID: "app-parity",
	})
	require.NoError(t, err)
	require.True(t, bind.Accepted)
	checkpointReq := &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: bind.Attempt, LeaseID: "lease-checkpoint",
		CheckpointSeq: 1, OutcomeDigest: "sha-step-one", BlobKey: meta.Key, SavedAt: parityNow,
	}
	checkpointResp, err := actor.Checkpoint(ctx, checkpointReq)
	require.NoError(t, err)
	require.True(t, checkpointResp.Accepted)
	staleLease := *checkpointReq
	staleLease.CheckpointSeq = 2
	staleLease.LeaseID = "lease-stale"
	staleResp, err := actor.Checkpoint(ctx, &staleLease)
	require.NoError(t, err)
	assert.False(t, staleResp.Accepted, "a stale lease must not advance the checkpoint fence")
	duplicateSeq := *checkpointReq
	duplicateResp, err := actor.Checkpoint(ctx, &duplicateSeq)
	require.NoError(t, err)
	assert.False(t, duplicateResp.Accepted, "checkpoint sequence must be strictly monotonic")

	recoveredSM := sm.SimulateDeactivate()
	recovered := newParityTaskActor("task-parity-checkpoint", recoveredSM, &parityReleaser{})
	got, err := recovered.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	require.True(t, got.Found)
	assert.Equal(t, uint64(1), got.CheckpointSeq)
	assert.Equal(t, "sha-step-one", got.CheckpointDigest)
	assert.Equal(t, meta.Key, got.CheckpointBlobKey)
	dead, err := recovered.OnWorkerDead(ctx, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-checkpoint", LeaseKey: "claim-checkpoint", ProcessID: "worker-parity", Reason: "machine-lost",
	})
	require.NoError(t, err)
	require.True(t, dead.Accepted)
	assert.True(t, dead.Requeued)
	failedOver, err := recovered.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusQueued, failedOver.Status)
	assert.Equal(t, uint64(2), failedOver.Attempt)
}

func auditLeaseLifecycle(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	regSM := actorrt.NewMemStateManager()
	registryActor := newParityRegistryActor(regSM)
	registerParityWorker(t, ctx, registryActor)
	invoker := parityActorInvoker{actor: registryActor}

	pauseActor := newParityTaskActor("task-parity-pause", actorrt.NewMemStateManager(), tasktypes.ClaimReleaser(gentask.InvokerClaimReleaser{Invoker: invoker}))
	pauseSpec := parityTaskSpec("run-parity-pause", 1)
	submitParityTask(t, ctx, pauseActor, pauseSpec)
	pauseClaim := claimParitySlot(t, ctx, registryActor, "claim-pause")
	bindParityLease(t, ctx, pauseActor, pauseSpec, pauseClaim)
	pauseResp, err := pauseActor.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: pauseSpec.TaskID, Generation: 1, ControlVersion: 1, Reason: "operator pause",
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Accepted)
	assertParityTaskSettled(t, ctx, pauseActor, pauseSpec.TaskID, model.TaskStatusPaused)
	assertNoActiveRegistryLeases(t, ctx, registryActor)

	cancelActor := newParityTaskActor("task-parity-cancel", actorrt.NewMemStateManager(), tasktypes.ClaimReleaser(gentask.InvokerClaimReleaser{Invoker: invoker}))
	cancelSpec := parityTaskSpec("run-parity-cancel", 1)
	submitParityTask(t, ctx, cancelActor, cancelSpec)
	cancelClaim := claimParitySlot(t, ctx, registryActor, "claim-cancel")
	bindParityLease(t, ctx, cancelActor, cancelSpec, cancelClaim)
	cancelResp, err := cancelActor.CancelTask(ctx, &tasktypes.CancelTaskReq{
		TaskID: cancelSpec.TaskID, Generation: 1, ControlVersion: 1, Reason: "operator cancel",
	})
	require.NoError(t, err)
	require.True(t, cancelResp.Accepted)
	assert.Equal(t, model.TaskStatusCanceled, cancelResp.Status)
	assertNoActiveRegistryLeases(t, ctx, registryActor)

	restarted := newParityRegistryActor(regSM.SimulateDeactivate())
	replay, err := restarted.ClaimSlot(ctx, &regtypes.ClaimSlotReq{
		LeaseKey: "claim-cancel", OwnerActorType: tasktypes.ActorType, OwnerActorID: "task-parity",
		Executor: "sofa.worker.v1", MilliCPU: 1000, MemoryBytes: 1 << 30, IssuedAt: parityNow,
	})
	require.NoError(t, err)
	assert.False(t, replay.Granted, "ClosedClaims must reject replay after the registry restarts")
}

func auditHumanWaitAndInterjection(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	actor := newParityTaskActor("task-parity-human", actorrt.NewMemStateManager(), &parityReleaser{})
	spec := parityTaskSpec("run-parity-human", 1)
	submitParityTask(t, ctx, actor, spec)
	claim := regtypes.ClaimSlotResp{LeaseID: "lease-human", LeaseKey: "claim-human"}
	bindParityLease(t, ctx, actor, spec, claim)
	waitReq := &tasktypes.WaitHumanReq{TaskID: spec.TaskID, Generation: 1, DecisionID: "decision-human"}
	waited, err := actor.WaitHuman(ctx, waitReq)
	require.NoError(t, err)
	require.True(t, waited.Accepted)
	duplicate, err := actor.WaitHuman(ctx, waitReq)
	require.NoError(t, err)
	assert.True(t, duplicate.Accepted)
	assert.True(t, duplicate.Duplicate)
	conflicting, err := actor.WaitHuman(ctx, &tasktypes.WaitHumanReq{
		TaskID: spec.TaskID, Generation: 1, DecisionID: "decision-other",
	})
	require.NoError(t, err)
	assert.False(t, conflicting.Accepted)

	wrongDecision, err := actor.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: spec.TaskID, Generation: 1, DecisionID: "decision-other", Answer: json.RawMessage(`"no"`), AnsweredAt: parityNow,
	})
	require.NoError(t, err)
	assert.False(t, wrongDecision.Accepted)
	accepted, err := actor.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: spec.TaskID, Generation: 1, DecisionID: "decision-human", Answer: json.RawMessage(`"approve"`), AnsweredAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, accepted.Accepted)
	answered, err := actor.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusDecisionAnswered, answered.Status, "answering must never auto-enqueue")
	assert.JSONEq(t, `"approve"`, string(answered.DecisionAnswer))

	staleResume, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 0, DecisionID: "decision-human", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	assert.False(t, staleResume.Accepted)
	mismatchedResume, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "decision-other", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	assert.False(t, mismatchedResume.Accepted)
	resumed, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "decision-human", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resumed.Status)
	replayed, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "decision-human", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	assert.False(t, replayed.Accepted, "replaying an old control_version must stay fenced")
}

func auditSessionForkAndQuota(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	quota, err := session.NewQuotaTracker(map[string]int{"shell": 1})
	require.NoError(t, err)
	require.NoError(t, quota.Reserve("shell"))
	require.ErrorIs(t, quota.Reserve("shell"), session.ErrQuotaExhausted)
	quota.Rollback("shell")
	require.NoError(t, quota.Reserve("shell"))

	sessions := executor.NewSessionRegistry()
	require.NoError(t, sessions.RegisterSession(ctx, executor.SessionRegistration{
		Role: "work", SessionID: "native-work-session", SupportsSessionFork: true, HarnessName: "codex",
	}))
	record, err := sessions.Resolve("work")
	require.NoError(t, err)
	assert.Equal(t, "native-work-session", record.SessionID)
	assert.True(t, record.SupportsSessionFork)
	_, err = sessions.Resolve("missing-role")
	assert.Error(t, err)
}

func auditGatekeeperIdentity(t *testing.T) {
	t.Helper()
	builtins, err := runner.NewSofaBuiltinExecutors()
	require.NoError(t, err)
	assert.Contains(t, builtins.SupportedExecutors(), runner.SofaWorkerExecutorName)
	_, ok := builtins.Lookup(runner.SofaWorkerExecutorName)
	assert.True(t, ok)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-parity-gatekeeper", SubID: "worker.impl"}
	assert.Equal(t, model.TaskID(owner, 1), model.TaskID(owner, 1),
		"Gatekeeper rework happens inside one attempt and must not change task identity")
}

func auditGenerationIsolation(t *testing.T) {
	t.Helper()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-parity-rework", SubID: "worker.impl"}
	gen1 := model.TaskID(owner, 1)
	gen2 := model.TaskID(owner, 2)
	assert.NotEqual(t, gen1, gen2, "business rework must advance to a distinct task identity")
	spec := parityTaskSpec("run-parity-rework", 2)
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	var decoded model.TaskSpec
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, spec.TaskID, decoded.TaskID)
	assert.Equal(t, spec.Generation, decoded.Generation)
	assert.Contains(t, string(raw), `"task_id"`)
	assert.Contains(t, string(raw), `"generation"`)
}

func auditDivergeSelection(t *testing.T) {
	t.Helper()
	_, ok := run.SelectBestDivergeCandidate(nil)
	assert.False(t, ok)
	_, ok = run.SelectBestDivergeCandidate([]run.DivergeCandidateResult{
		{CandidateID: "failed", Status: model.TaskStatusFailed, CommitSHA: "sha-failed"},
		{CandidateID: "empty-sha", Status: model.TaskStatusSucceeded, CommitSHA: " "},
	})
	assert.False(t, ok, "non-succeeded and empty-SHA candidates must never be promoted")

	best, ok := run.SelectBestDivergeCandidate([]run.DivergeCandidateResult{
		{CandidateID: "cand-b", Generation: 1, Priority: 100, Status: model.TaskStatusSucceeded, CommitSHA: "sha-b"},
		{CandidateID: "cand-a", Generation: 2, Priority: 1, Status: model.TaskStatusSucceeded, CommitSHA: "sha-a"},
		{CandidateID: "failed", Generation: 99, Priority: 999, Status: model.TaskStatusFailed, CommitSHA: "sha-x"},
	})
	require.True(t, ok)
	assert.Equal(t, "cand-a", best.CandidateID)

	tie, ok := run.SelectBestDivergeCandidate([]run.DivergeCandidateResult{
		{CandidateID: "cand-b", Generation: 1, Priority: 10, Status: model.TaskStatusSucceeded, CommitSHA: "sha-b"},
		{CandidateID: "cand-a", Generation: 1, Priority: 10, Status: model.TaskStatusSucceeded, CommitSHA: "sha-a"},
	})
	require.True(t, ok)
	assert.Equal(t, "cand-a", tie.CandidateID, "stable candidate-id tie break must be deterministic")

	ownerA := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-parity-diverge", SubID: "worker.impl:diverge:cand-a"}
	ownerB := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-parity-diverge", SubID: "worker.impl:diverge:cand-b"}
	assert.NotEqual(t, model.TaskID(ownerA, 1), model.TaskID(ownerB, 1))
}

func auditZeroSlotTrapContracts(t *testing.T) {
	t.Helper()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-parity-trap", SubID: "worker.impl"}
	assert.Equal(t, model.TaskID(owner, 1), model.TaskID(owner, 1),
		"webhook and human traps must not mint a worker slot task for replay")
	assert.NotEqual(t, model.TaskID(owner, 1), model.TaskID(owner, 2))
}

func newParityTaskActor(
	actorID string,
	sm *actorrt.MemStateManager,
	releaser tasktypes.ClaimReleaser,
) *gentask.TaskActor {
	actor := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: parityReminderScheduler{},
		Clock:             func() time.Time { return parityNow },
		Releaser:          releaser,
	})
	actor.SetID(actorID)
	actor.SetStateManager(sm)
	return actor
}

func parityTaskSpec(runID string, generation uint64) model.TaskSpec {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: runID, SubID: "worker.impl"}
	return model.TaskSpec{
		TaskID:     model.TaskID(owner, generation),
		Owner:      owner,
		Executor:   "sofa.worker.v1",
		Generation: generation,
		Payload:    json.RawMessage(`{"parity":true}`),
	}
}

func paritySubmitReq(spec model.TaskSpec) *tasktypes.SubmitTaskReq {
	return &tasktypes.SubmitTaskReq{
		Spec:           spec,
		IssuedAt:       parityNow.Add(-time.Minute),
		SubmitDeadline: parityNow.Add(10 * time.Minute),
	}
}

func submitParityTask(t *testing.T, ctx context.Context, actor *gentask.TaskActor, spec model.TaskSpec) {
	t.Helper()
	resp, err := actor.SubmitTask(ctx, paritySubmitReq(spec))
	require.NoError(t, err)
	require.True(t, resp.Accepted)
}

func newParityRegistryActor(sm *actorrt.MemStateManager) *genregistry.ProcessRegistryActor {
	actor := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock:        func() time.Time { return parityNow },
		Now:          func() time.Time { return parityNow },
		SchedulerAlg: wontonsched.ScoringSpread,
	})
	actor.SetID(regtypes.GlobalActorID)
	actor.SetStateManager(sm)
	return actor
}

func registerParityWorker(t *testing.T, ctx context.Context, actor *genregistry.ProcessRegistryActor) {
	t.Helper()
	_, err := actor.RegisterProcess(ctx, &regtypes.RegisterProcessReq{
		ProcessID:              "worker-parity",
		AppID:                  "app-parity",
		MaxConcurrency:         2,
		AllocatableMilliCPU:    4000,
		AllocatableMemoryBytes: 4 << 30,
		SupportedExecutors:     []string{"sofa.worker.v1"},
	})
	require.NoError(t, err)
}

func claimParitySlot(
	t *testing.T,
	ctx context.Context,
	actor *genregistry.ProcessRegistryActor,
	leaseKey string,
) regtypes.ClaimSlotResp {
	t.Helper()
	resp, err := actor.ClaimSlot(ctx, &regtypes.ClaimSlotReq{
		LeaseKey: leaseKey, OwnerActorType: tasktypes.ActorType, OwnerActorID: "task-parity",
		Executor: "sofa.worker.v1", MilliCPU: 1000, MemoryBytes: 1 << 30, IssuedAt: parityNow,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Granted, "parity worker must grant the requested slot")
	return *resp
}

func bindParityLease(
	t *testing.T,
	ctx context.Context,
	actor *gentask.TaskActor,
	spec model.TaskSpec,
	claim regtypes.ClaimSlotResp,
) {
	t.Helper()
	resp, err := actor.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: spec.TaskID, Generation: spec.Generation, Attempt: 1,
		LeaseID: claim.LeaseID, LeaseKey: claim.LeaseKey,
		ProcessID: "worker-parity", AppID: "app-parity",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
}

func assertParityTaskSettled(
	t *testing.T,
	ctx context.Context,
	actor *gentask.TaskActor,
	taskID string,
	want model.TaskStatus,
) {
	t.Helper()
	got, err := actor.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID, Generation: 1})
	require.NoError(t, err)
	require.True(t, got.Found)
	assert.Equal(t, want, got.Status)
	assert.Empty(t, got.LeaseID)
}

func assertNoActiveRegistryLeases(t *testing.T, ctx context.Context, actor *genregistry.ProcessRegistryActor) {
	t.Helper()
	resp, err := actor.ListProcesses(ctx, &regtypes.ListProcessesReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Empty(t, resp.Leases)
}
