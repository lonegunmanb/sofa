package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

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
)

type parityTestRef struct {
	Name string
	File string
}

type parityRow struct {
	Name       string
	Tests      []parityTestRef
	Superseded []parityTestRef
}

var parityRows = []parityRow{
	{
		Name: "Two-phase durable checkpoint and cross-machine recovery",
		Tests: []parityTestRef{
			{Name: "TestSnapshotStoreSaveAndRestore", File: "nib/checkpoint/record_test.go"},
			{Name: "TestCheckpointRequiresActiveQuadrupleAndMonotonicSeq", File: "nib/actor/task/domain/domain_test.go"},
			{Name: "TestCheckpointPersistsBlobFirstAndAdvancesOnlyOnAcceptance", File: "nib/worker/worker_test.go"},
			{Name: "TestThreeProcessCheckpointFailoverAndServerRestart", File: "nib/examples/checkpoint_failover/failover_e2e_test.go"},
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
			{Name: "TestDecisionCreateLinkedTaskParksViaWaitHumanOnly", File: "nib/server/workers_decisions_test.go"},
			{Name: "TestSofaWorkerExecutorWaitingHumanDrainsDecisionsAndInterjections", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestSofaWorkerExecutorDrainsRuntimeDecisionAfterFirstTurn", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestWorkerRuntimeDecisionDrainIsolationAndConsume", File: "nib/worker/decision_drain_test.go"},
			{Name: "TestWorkerRuntimeDecisionDrainIsolatedAcrossAttempts", File: "nib/worker/decision_drain_test.go"},
			{Name: "TestLegacyParityAudit", File: "tests/integration/legacy_parity_audit_test.go"},
		},
	},
	{
		Name: "Sidecar Ask native-session fork registration and quota/stall watchdog",
		Superseded: []parityTestRef{
			{Name: "TestLiveSessionRegistryRejectsArbitrationExperts", File: "internal/worker/runner/sidecar_executor_test.go"},
		},
		Tests: []parityTestRef{
			{Name: "TestSlice285eProductionFactoriesInjectSidecarOpener", File: "internal/cli/sidecar_events_qc_test.go"},
			{Name: "TestSlice285eInteractTaskStreamsNDJSON", File: "internal/cli/sidecar_events_qc_test.go"},
			{Name: "TestSlice285eFactoryInteractTaskStreamsProductionSidecar", File: "internal/cli/sidecar_events_qc_test.go"},
			{Name: "TestLiveSessionRegistrationFromWorkAndQCMountLayouts", File: "internal/worker/runner/sidecar_executor_test.go"},
			{Name: "TestSidecarExecutorContainerReadOnlyLayoutAndForkConfig", File: "internal/worker/runner/sidecar_executor_test.go"},
			{Name: "TestLiveSessionRegistryRegisterResolveSnapshot", File: "internal/worker/runner/sidecar_executor_test.go"},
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
		Superseded: []parityTestRef{
			{Name: "TestWorkerRunnerDuoReviewRunsMultipleArbitrationsThenPasses", File: "internal/worker/runner/arbitration_test.go"},
			{Name: "TestRunArbitratorPhaseRetriesThenAccepts", File: "internal/session/arbitration_test.go"},
		},
		Tests: []parityTestRef{
			{Name: "TestNibTerminalAckReworkGenerationIncrement", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestNibTerminalAckPRClosedReworkAdvancesGeneration", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestNibTerminalAckIgnoresSupersededGeneration", File: "internal/actor/run/nib_terminal_ack_test.go"},
			{Name: "TestRunActor_NibOnlyPRClosedContinueReworkDispatchesFreshGeneration", File: "internal/actor/run/nib_trap_qc_regression_test.go"},
			{Name: "TestRunActor_NibOnlyMergeReworkDispatchesFreshGeneration", File: "internal/actor/run/nib_trap_qc_regression_test.go"},
			{Name: "TestSofaMergeTaskExecutorConflictAndGatekeeperFailures", File: "internal/worker/runner/sofa_executors_test.go"},
			{Name: "TestGeneratedMergeActor_AdoptsAuthoritativeTargetTip", File: "internal/actor/gen/merge/qc_rework_test.go"},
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
	require.NoError(t, validateParityRowEvidenceWithSuperseded(root, row.Name, row.Tests, row.Superseded))
}

func TestLegacyParityEvidenceValidation(t *testing.T) {
	const rowName = "Checkpoint QC"
	expected := []parityTestRef{{Name: "TestQCProof", File: "checks/a_test.go"}}
	validSource := "package checks\n\nimport \"testing\"\n\nfunc TestQCProof(t *testing.T) {}\n"
	validRow := "| 1 | " + rowName + " | owner | TestQCProof (checks/a_test.go) | stale rejected | Complete |"
	emptyRow := "| 1 | " + rowName + " | owner |  | stale rejected | Complete |"
	leaseRow := "| 2 | Lease QC | owner | TestQCProof (checks/a_test.go) | stale rejected | Complete |"

	cases := []struct {
		name      string
		rows      []string
		files     map[string]string
		wantError bool
	}{
		{name: "valid", rows: []string{validRow, leaseRow}, files: map[string]string{"checks/a_test.go": validSource}},
		{name: "evidence_wrong_row", rows: []string{emptyRow, leaseRow}, files: map[string]string{"checks/a_test.go": validSource}, wantError: true},
		{
			name: "evidence_wrong_file_pair",
			rows: []string{"| 1 | " + rowName + " | owner | TestQCProof (checks/b_test.go) and TestOther (checks/a_test.go) | stale rejected | Complete |"},
			files: map[string]string{
				"checks/a_test.go": validSource,
				"checks/b_test.go": "package checks\n\nimport \"testing\"\n\nfunc TestQCProof(t *testing.T) {}\n",
			},
			wantError: true,
		},
		{
			name:      "evidence_comment_only",
			rows:      []string{validRow},
			files:     map[string]string{"checks/a_test.go": "package checks\n\nimport \"testing\"\n\n// func TestQCProof(t *testing.T) {}\n"},
			wantError: true,
		},
		{
			name:      "receiver_only",
			rows:      []string{validRow},
			files:     map[string]string{"checks/a_test.go": "package checks\n\nimport \"testing\"\n\ntype fixture struct{}\n\nfunc (fixture) TestQCProof(t *testing.T) {}\n"},
			wantError: true,
		},
		{
			name:      "evidence_owner_cell",
			rows:      []string{"| 1 | " + rowName + " | TestQCProof (checks/a_test.go) |"},
			files:     map[string]string{"checks/a_test.go": validSource},
			wantError: true,
		},
		{
			name:      "evidence_generic_signature",
			rows:      []string{validRow},
			files:     map[string]string{"checks/a_test.go": "package checks\n\nimport \"testing\"\n\nfunc TestQCProof[A any](t *testing.T) {}\n"},
			wantError: true,
		},
		{
			name:      "wrong_signature",
			rows:      []string{validRow},
			files:     map[string]string{"checks/a_test.go": "package checks\n\nfunc TestQCProof(t string) {}\n"},
			wantError: true,
		},
		{
			name:      "extra_pair",
			rows:      []string{"| 1 | " + rowName + " | owner | TestQCProof (checks/a_test.go); TestExtra (checks/a_test.go) | stale rejected | Complete |"},
			files:     map[string]string{"checks/a_test.go": validSource + "func TestExtra(t *testing.T) {}\n"},
			wantError: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeParityFixture(t, root, parityChecklistFixture(tc.rows...), tc.files)
			err := validateParityRowEvidence(root, rowName, expected)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLegacyParitySupersededEvidenceValidation(t *testing.T) {
	const rowName = "Superseded parity fixture"
	validPair := parityTestRef{Name: "TestSupersededProof", File: "checks/a_test.go"}
	retiredPair := parityTestRef{Name: "TestLiveSessionRegistryRejectsArbitrationExperts", File: "internal/worker/runner/sidecar_executor_test.go"}
	validSource := "package checks\n\nimport \"testing\"\n\nfunc TestSupersededProof(t *testing.T) {}\n"
	retiredNamedSource := "package checks\n\nimport \"testing\"\n\nfunc TestLiveSessionRegistryRejectsArbitrationExperts(t *testing.T) {}\n"

	row := func(cell string) string {
		return "| 1 | " + rowName + " | owner | " + cell + " | stale rejected | Complete |"
	}
	pair := func(ref parityTestRef) string {
		return ref.Name + " (" + ref.File + ")"
	}
	validCell := pair(validPair)
	retiredCell := pair(retiredPair)
	expected := []parityTestRef{validPair}
	superseded := []parityTestRef{retiredPair}

	cases := []struct {
		name       string
		cell       string
		superseded []parityTestRef
		files      map[string]string
		wantError  bool
	}{
		{
			name:       "valid_plus_recognized_retired",
			cell:       validCell + "; " + retiredCell,
			superseded: superseded,
			files:      map[string]string{"checks/a_test.go": validSource},
		},
		{
			name:       "append_missing_test",
			cell:       validCell + "; " + retiredCell + "; TestMissing (checks/missing_test.go)",
			superseded: superseded,
			files:      map[string]string{"checks/a_test.go": validSource},
			wantError:  true,
		},
		{
			name:       "substitute_retired_file",
			cell:       validCell + "; " + retiredPair.Name + " (checks/other_test.go)",
			superseded: superseded,
			files: map[string]string{
				"checks/a_test.go":     validSource,
				"checks/other_test.go": retiredNamedSource,
			},
			wantError: true,
		},
		{
			name:       "substitute_valid_file",
			cell:       "TestSupersededProof (checks/b_test.go); " + retiredCell,
			superseded: superseded,
			files: map[string]string{
				"checks/a_test.go": validSource,
				"checks/b_test.go": validSource,
			},
			wantError: true,
		},
		{
			name:       "duplicate_valid_pair",
			cell:       validCell + "; " + validCell + "; " + retiredCell,
			superseded: superseded,
			files:      map[string]string{"checks/a_test.go": validSource},
			wantError:  true,
		},
		{
			name:       "duplicate_retired_pair",
			cell:       validCell + "; " + retiredCell + "; " + retiredCell,
			superseded: superseded,
			files:      map[string]string{"checks/a_test.go": validSource},
			wantError:  true,
		},
		{
			name:       "retired_pair_without_exemption",
			cell:       validCell + "; " + retiredCell,
			superseded: nil,
			files:      map[string]string{"checks/a_test.go": validSource},
			wantError:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeParityFixture(t, root, parityChecklistFixture(row(tc.cell)), tc.files)
			err := validateParityRowEvidenceWithSuperseded(root, rowName, expected, tc.superseded)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func parityChecklistFixture(rows ...string) string {
	return "# Parity fixture\n\n" +
		"| # | Section 2.4 legacy responsibility | New architecture owner | Runnable new-path tests (file paths) | Negative / rerun / compatibility evidence | Status |\n" +
		"| :---: | :--- | :--- | :--- | :--- | :---: |\n" +
		strings.Join(rows, "\n") + "\n"
}

func writeParityFixture(t *testing.T, root, checklist string, files map[string]string) {
	t.Helper()
	checklistPath := filepath.Join(root, "docs", "stage13", "215a-parity-checklist.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(checklistPath), 0o755))
	require.NoError(t, os.WriteFile(checklistPath, []byte(checklist), 0o600))
	for rel, source := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	}
}

func validateParityRowEvidence(root, rowName string, expected []parityTestRef) error {
	return validateParityRowEvidenceWithSuperseded(root, rowName, expected, nil)
}

func validateParityRowEvidenceWithSuperseded(root, rowName string, expected, superseded []parityTestRef) error {
	if strings.TrimSpace(rowName) == "" {
		return errors.New("parity row name is required")
	}
	checklistPath := filepath.Join(root, "docs", "stage13", "215a-parity-checklist.md")
	rawChecklist, err := os.ReadFile(checklistPath)
	if err != nil {
		return err
	}
	checklist := string(rawChecklist)
	if strings.Contains(strings.ToUpper(checklist), "TODO") {
		return errors.New("checklist contains TODO")
	}
	evidenceCell, err := checklistEvidenceCell(checklist, rowName)
	if err != nil {
		return err
	}
	actual, err := parseParityEvidencePairs(evidenceCell)
	if err != nil {
		return fmt.Errorf("row %q evidence: %w", rowName, err)
	}
	actual = filterSupersededPairs(actual, superseded)
	if err := compareParityPairs(expected, actual); err != nil {
		return fmt.Errorf("row %q: %w", rowName, err)
	}
	for _, ref := range expected {
		if err := validateRunnableGoTest(root, ref.File, ref.Name); err != nil {
			return fmt.Errorf("row %q evidence %s (%s): %w", rowName, ref.Name, ref.File, err)
		}
	}
	return nil
}

func checklistEvidenceCell(checklist, rowName string) (string, error) {
	nameCol, testCol := 1, 3
	var matches []string
	for _, line := range strings.Split(checklist, "\n") {
		cells, ok := markdownTableCells(line)
		if !ok || isMarkdownSeparator(cells) {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimSpace(cells[0])); err != nil {
			nameCol, testCol = checklistColumns(cells)
			continue
		}
		if nameCol >= len(cells) || strings.TrimSpace(cells[nameCol]) != rowName {
			continue
		}
		if testCol < 0 || testCol >= len(cells) {
			return "", fmt.Errorf("checklist row %q lacks evidence column %d", rowName, testCol)
		}
		matches = append(matches, strings.TrimSpace(cells[testCol]))
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("checklist row %q not found", rowName)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("checklist row %q is duplicated", rowName)
	}
	return matches[0], nil
}

func markdownTableCells(line string) ([]string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "|") || !strings.HasSuffix(trimmed, "|") {
		return nil, false
	}
	raw := strings.Split(strings.Trim(trimmed, "|"), "|")
	cells := make([]string, len(raw))
	for i, cell := range raw {
		cells[i] = strings.TrimSpace(cell)
	}
	return cells, true
}

func isMarkdownSeparator(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		trimmed := strings.TrimSpace(cell)
		if trimmed == "" || !strings.Contains(trimmed, "-") {
			return false
		}
		for _, r := range trimmed {
			if r != '-' && r != ':' {
				return false
			}
		}
	}
	return true
}

func checklistColumns(header []string) (int, int) {
	nameCol, testCol := 1, -1
	for i, cell := range header {
		lower := strings.ToLower(strings.TrimSpace(cell))
		if strings.Contains(lower, "responsibility") || strings.Contains(lower, "legacy") {
			nameCol = i
		}
		if (strings.Contains(lower, "runnable") || strings.Contains(lower, "test")) && !strings.Contains(lower, "negative") {
			testCol = i
		}
	}
	if nameCol >= len(header) {
		nameCol = 0
	}
	if testCol < 0 || testCol >= len(header) {
		testCol = len(header) - 1
		if testCol > 0 && strings.EqualFold(strings.TrimSpace(header[testCol]), "status") {
			testCol--
		}
	}
	return nameCol, testCol
}

func parseParityEvidencePairs(cell string) ([]parityTestRef, error) {
	var pairs []parityTestRef
	for offset := 0; offset < len(cell); {
		openRel := strings.IndexByte(cell[offset:], '(')
		if openRel < 0 {
			if err := requireOnlyParitySeparators(cell[offset:]); err != nil {
				return nil, err
			}
			break
		}
		open := offset + openRel
		closeRel := strings.IndexByte(cell[open+1:], ')')
		if closeRel < 0 {
			return nil, errors.New("unterminated evidence file reference")
		}
		closeIndex := open + 1 + closeRel
		names, err := parseParityTestNames(cell[offset:open])
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("missing test name before %q", cell[open:closeIndex+1])
		}
		file := strings.TrimSpace(strings.Trim(cell[open+1:closeIndex], "`"))
		if !validParityEvidencePath(file) {
			return nil, fmt.Errorf("invalid evidence file path %q", file)
		}
		for _, name := range names {
			pairs = append(pairs, parityTestRef{Name: name, File: file})
		}
		offset = closeIndex + 1
	}
	return pairs, nil
}

func parseParityTestNames(raw string) ([]string, error) {
	cleaned := strings.ReplaceAll(raw, "`", " ")
	fields := strings.FieldsFunc(cleaned, func(r rune) bool {
		return r == ',' || r == ';' || unicode.IsSpace(r)
	})
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		if strings.EqualFold(field, "and") {
			continue
		}
		if !isRunnableTestName(field) {
			return nil, fmt.Errorf("invalid test name %q in evidence", field)
		}
		names = append(names, field)
	}
	return names, nil
}

func requireOnlyParitySeparators(raw string) error {
	cleaned := strings.ReplaceAll(raw, "`", " ")
	for _, field := range strings.FieldsFunc(cleaned, func(r rune) bool {
		return r == ',' || r == ';' || unicode.IsSpace(r)
	}) {
		if !strings.EqualFold(field, "and") {
			return fmt.Errorf("unexpected evidence token %q", field)
		}
	}
	return nil
}

func validParityEvidencePath(path string) bool {
	if path == "" || strings.ContainsAny(path, "() `,;\t\r\n") {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(path))
	return !filepath.IsAbs(clean) && clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

func isRunnableTestName(name string) bool {
	if !strings.HasPrefix(name, "Test") || len(name) == len("Test") {
		return false
	}
	next, _ := utf8.DecodeRuneInString(name[len("Test"):])
	if unicode.IsLower(next) {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if r != '_' && !unicode.IsLetter(r) {
				return false
			}
			continue
		}
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func compareParityPairs(expected, actual []parityTestRef) error {
	if len(expected) == 0 {
		return errors.New("expected evidence pairs are empty")
	}
	if len(expected) != len(actual) {
		return fmt.Errorf("evidence pair count mismatch: want %d, got %d", len(expected), len(actual))
	}
	wantCounts := parityPairCounts(expected)
	gotCounts := parityPairCounts(actual)
	for key, want := range wantCounts {
		if gotCounts[key] != want {
			return fmt.Errorf("evidence pair mismatch for %q", strings.ReplaceAll(key, "\x00", " @ "))
		}
	}
	return nil
}

func filterSupersededPairs(actual, superseded []parityTestRef) []parityTestRef {
	if len(superseded) == 0 {
		return actual
	}
	remaining := parityPairCounts(superseded)
	filtered := make([]parityTestRef, 0, len(actual))
	for _, pair := range actual {
		key := parityPairKey(pair)
		if remaining[key] > 0 {
			remaining[key]--
			continue
		}
		filtered = append(filtered, pair)
	}
	return filtered
}

func parityPairKey(pair parityTestRef) string {
	return pair.Name + "\x00" + pair.File
}

func parityPairCounts(pairs []parityTestRef) map[string]int {
	counts := make(map[string]int, len(pairs))
	for _, pair := range pairs {
		counts[parityPairKey(pair)]++
	}
	return counts
}

func validateRunnableGoTest(root, relFile, testName string) error {
	if !isRunnableTestName(testName) {
		return fmt.Errorf("%q is not a runnable Go test name", testName)
	}
	if !validParityEvidencePath(relFile) {
		return fmt.Errorf("invalid test file path %q", relFile)
	}
	path := filepath.Join(root, filepath.FromSlash(relFile))
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
	if err != nil {
		return fmt.Errorf("parse %s: %w", relFile, err)
	}
	testingNames := testingImportNames(file)
	found := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != testName {
			continue
		}
		found = true
		if isRunnableTestDecl(fn, testingNames) {
			return nil
		}
	}
	if found {
		return fmt.Errorf("%s declares %s without a top-level runnable func %s(t *testing.T) signature", relFile, testName, testName)
	}
	return fmt.Errorf("%s does not declare top-level func %s(t *testing.T)", relFile, testName)
}

func testingImportNames(file *ast.File) map[string]bool {
	names := make(map[string]bool)
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != "testing" {
			continue
		}
		if imp.Name == nil {
			names["testing"] = true
			continue
		}
		if imp.Name.Name != "_" && imp.Name.Name != "." {
			names[imp.Name.Name] = true
		}
	}
	return names
}

func isRunnableTestDecl(fn *ast.FuncDecl, testingNames map[string]bool) bool {
	if fn.Type.TypeParams != nil && len(fn.Type.TypeParams.List) > 0 {
		return false
	}
	if fn.Recv != nil || fn.Body == nil || fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
		return false
	}
	field := fn.Type.Params.List[0]
	if len(field.Names) > 1 {
		return false
	}
	star, ok := field.Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	selector, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	if !ok || !testingNames[pkg.Name] || selector.Sel.Name != "T" {
		return false
	}
	return fn.Type.Results == nil || len(fn.Type.Results.List) == 0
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
	quota, err := session.NewQuotaTracker(map[string]int{"shell": 1})
	require.NoError(t, err)
	require.NoError(t, quota.Reserve("shell"))
	require.ErrorIs(t, quota.Reserve("shell"), session.ErrQuotaExhausted)
	quota.Rollback("shell")
	require.NoError(t, quota.Reserve("shell"))

	sessions := runner.NewLiveSessionRegistry()
	require.True(t, sessions.Register(runner.LiveSessionRecord{
		Role: runner.SidecarRoleWork, SessionID: "native-work-session", SupportsSessionFork: true, HarnessName: "codex",
	}))
	record, err := sessions.Resolve("work")
	require.NoError(t, err)
	assert.Equal(t, "native-work-session", record.SessionID)
	assert.True(t, record.SupportsSessionFork)
	_, err = sessions.Resolve("missing-role")
	assert.Error(t, err)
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
