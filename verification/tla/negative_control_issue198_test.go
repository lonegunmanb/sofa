//go:build formal

package tla

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	issue198ModelName = "RunPendingGitOp"
	issue198ModelDir  = "verification/tla/runpendinggitop"
	issue198MaxStates = 250_000
)

func TestFormal_Issue198RunPendingGitOpNegativeControls(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue198RunPendingGitOp(t)
	baseline := runStage13TLC(t, root, issue198ModelName, model, cfg)
	if baseline.ExitCode != 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("unmutated model did not pass TLC (exit %d):\n%s%s", baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	if baseline.DistinctStates <= 0 || baseline.DistinctStates > issue198MaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", baseline.DistinctStates, issue198MaxStates)
	}
	for _, tc := range []struct {
		invariant, old, replacement string
		actions                     []string
	}{
		{
			invariant: "BaseSHALineagePreservedAcrossMergeRework",
			old:       `IF state.multiHop THEN state.base ELSE Tips[state.hops + 1]`, replacement: `Tips[state.hops + 1]`,
			actions: []string{"MergeRework"},
		},
		{
			invariant: "ForceSucceedPendingGitOpIdempotent",
			old:       `!.retried = TRUE, !.checkpoint = @, !.intentWrites = @`, replacement: `!.retried = TRUE, !.checkpoint = @, !.intentWrites = @ + 1`,
			actions: []string{"ForceSucceed", "ForceSucceedRetry"},
		},
		{
			invariant: "PausedNeverDispatchesAfterPendingGitOp",
			old:       `state.pauseMode \in {"Running", "Cooperative"} /\ state.queued = state.pending`, replacement: `state.pauseMode = "Forced"`,
			actions: []string{"PlanGitTask", "PauseRun", "ForcePause", "HandoffGitTask"},
		},
		{
			invariant:   "PausedNeverDispatchesAfterPendingGitOp",
			old:         `state.mergeQueued /\ state.pauseMode \in {"Running", "Cooperative"}`,
			replacement: `state.mergeQueued /\ state.pauseMode \in {"Running", "Cooperative", "Forced", "Parked"}`,
			actions:     []string{"PlanMergeRecovery", "ForcePause", "HandoffMergeRecovery"},
		},
	} {
		t.Run(tc.invariant, func(t *testing.T) {
			mutant := replaceStage13Once(t, model, tc.old, tc.replacement)
			result := runStage13TLC(t, root, issue198ModelName, mutant, cfg)
			trace := assertStage13Violated(t, result, "Invariant "+tc.invariant+" is violated")
			assertIssue197OrderedActions(t, trace, tc.actions)
		})
	}
}

func TestFormal_Issue198RunPendingGitOpReachability(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue198RunPendingGitOp(t)
	for _, tc := range []struct {
		invariant string
		actions   []string
	}{
		{"NoTwoMultiHopReworks", []string{"MergeRework", "ApplyMergeRework", "DispatchWorker", "MergeRework", "ApplyMergeRework"}},
		{"NoRetriedForceSucceedCompletes", []string{"ForceSucceed", "ForceSucceedRetry", "PlanGitTask", "HandoffGitTask", "OnGitTaskResult", "FinalizeForceSucceed", "DispatchWorker"}},
		{"NoPromotionCallbackReplay", []string{"ForceSucceed", "HandoffGitTask", "OnGitTaskResult", "IgnoreStaleGitTaskResult"}},
		{"NoStaleReplyWhilePaused", []string{"ForcePause", "IgnoreStaleGitTaskResult"}},
		{"NoMergeRecoveryAfterForce", []string{"PauseRun", "PlanMergeRecovery", "ForcePause"}},
		{"NoSameEpochRecoveryLoss", []string{"ForceSucceed", "PlanGitTask", "HandoffGitTask", "ExpirePromotionLease", "IgnoreStaleGitTaskResult"}},
		{"NoRetokenedPromotionCompletes", []string{"ForceSucceed", "PlanGitTask", "HandoffGitTask", "ExpirePromotionLease", "HandoffGitTask", "IgnoreStaleGitTaskResult", "OnGitTaskResult"}},
		{"NoReplayBeforeFirstHandoff", []string{"ForceSucceed", "ForceSucceedRetry", "PlanGitTask", "HandoffGitTask", "OnGitTaskResult", "FinalizeForceSucceed", "DispatchWorker"}},
		{"NoPausedWorkerHandoff", []string{"OnGitTaskResult", "PlanWorkerDispatch", "ParkPause"}},
		{"NoRetokenedRerun", []string{"HandoffGitTask", "RerunNode", "IgnoreStaleGitTaskResult"}},
	} {
		t.Run(tc.invariant, func(t *testing.T) {
			witnessCfg := []byte(string(cfg) + "INVARIANT " + tc.invariant + "\n")
			result := runStage13TLC(t, root, issue198ModelName, model, witnessCfg)
			trace := assertStage13Violated(t, result, "Invariant "+tc.invariant+" is violated")
			assertIssue197OrderedActions(t, trace, tc.actions)
		})
	}
}

func readIssue198RunPendingGitOp(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := issue190DependencyError(root, nil); err != nil {
		t.Fatalf("Issue198 needs the pinned TLC jar and an executable runtime: %v", err)
	}
	model, err := os.ReadFile(filepath.Join(root, issue198ModelDir, issue198ModelName+".tla"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(root, issue198ModelDir, issue198ModelName+".cfg"))
	if err != nil {
		t.Fatal(err)
	}
	return root, model, cfg
}
