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
	issue197ModelName = "WorkerRunner"
	issue197ModelDir  = "verification/tla/workerrunner"
	issue197MaxStates = 5_000
)

func TestFormal_Issue197WorkerRunnerNegativeControls(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue197WorkerRunner(t)
	baseline := runStage13TLC(t, root, issue197ModelName, model, cfg)
	if baseline.ExitCode != 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("unmutated model did not pass TLC (exit %d):\n%s%s", baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	if baseline.DistinctStates <= 0 || baseline.DistinctStates > issue197MaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", baseline.DistinctStates, issue197MaxStates)
	}
	for _, tc := range []struct {
		invariant, old, replacement string
		actions                     []string
	}{
		{
			invariant: "GatekeeperVerifiedStickyPerCommit",
			old:       `!.round = @ + 1, !.credentials = @`, replacement: `!.round = @ + 1, !.credentials = {}`,
			actions: []string{"GatekeeperPass", "DecisionPause", "DecisionResume"},
		},
		{
			invariant: "EveryChangedRationaleTriaged",
			old:       `IF TriageEligible(delta) THEN "ReviseTriage"`, replacement: `IF TriageEligible(delta \ {"summary"}) THEN "ReviseTriage"`,
			actions: []string{"QCRevise", "ReviseTriage", "FinishRevise", "QCRevise"},
		},
		{
			invariant: "AllDowngradedNeverExhausts",
			old:       `IF state.openBlockers = 0`, replacement: `IF state.openBlockers = 0 /\ state.round < state.budget`,
			actions: []string{"QCRevise", "ReviseTriage", "FinishRevise"},
		},
		{
			invariant: "ForceSucceedNeverPublishesUncheckedDiff",
			old:       `(allow \/ state.checkpoint \in state.credentials)`, replacement: `(allow \/ state.checkpoint \in state.credentials \/ (state.checkpoint = state.active /\ state.credentials # {}))`,
			actions: []string{"GatekeeperPass", "FinishRevise", "EditWork", "SaveCheckpoint", "GatekeeperFail", "ForceSucceed"},
		},
	} {
		t.Run(tc.invariant, func(t *testing.T) {
			mutant := replaceStage13Once(t, model, tc.old, tc.replacement)
			result := runStage13TLC(t, root, issue197ModelName, mutant, cfg)
			trace := assertStage13Violated(t, result, "Invariant "+tc.invariant+" is violated")
			assertIssue197OrderedActions(t, trace, tc.actions)
		})
	}
}

func TestFormal_Issue197WorkerRunnerReachability(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue197WorkerRunner(t)
	for _, tc := range []struct {
		invariant string
		actions   []string
	}{
		{"NoSameCommitForceAfterResume", []string{"GatekeeperPass", "DecisionPause", "DecisionResume", "ResumeWorkFails", "ForceSucceed"}},
		{"NoNewBlockerTriage", []string{"QCRevise", "ReviseTriage", "QCRevise", "ReviseTriage"}},
		{"NoRepairHintTriage", []string{"QCRevise", "ReviseTriage", "QCRevise", "ReviseTriage"}},
		{"NoChangedSummaryTriage", []string{"QCRevise", "ReviseTriage", "QCRevise", "ReviseTriage"}},
		{"NoFrozenChangedSummaryExhausted", []string{"ReviseTriage", "DecisionPause", "DecisionResume", "QCRevise", "FinishRevise"}},
		{"NoUnchangedReviseExhausted", []string{"QCRevise", "ReviseTriage", "QCRevise", "FinishRevise"}},
		{"NoFinalRoundDowngradeApproval", []string{"QCRevise", "ReviseTriage", "FinishRevise"}},
		{"NoUncheckpointedDiffPublishesA", []string{"SaveCheckpoint", "GatekeeperPass", "FinishRevise", "EditWork", "GatekeeperFail", "ForceSucceed"}},
		{"NoCheckpointedDiffRejected", []string{"SaveCheckpoint", "GatekeeperPass", "FinishRevise", "EditWork", "SaveCheckpoint", "GatekeeperFail", "ForceSucceed"}},
		{"NoCheckpointedDiffOverridden", []string{"SaveCheckpoint", "GatekeeperPass", "FinishRevise", "EditWork", "SaveCheckpoint", "GatekeeperFail", "ForceSucceed"}},
	} {
		t.Run(tc.invariant, func(t *testing.T) {
			witnessCfg := []byte(string(cfg) + "INVARIANT " + tc.invariant + "\n")
			result := runStage13TLC(t, root, issue197ModelName, model, witnessCfg)
			trace := assertStage13Violated(t, result, "Invariant "+tc.invariant+" is violated")
			assertIssue197OrderedActions(t, trace, tc.actions)
		})
	}
}

func assertIssue197OrderedActions(t *testing.T, trace string, actions []string) {
	t.Helper()
	remaining := trace
	for _, action := range actions {
		_, rest, ok := strings.Cut(remaining, ": <"+action+" ")
		if !ok {
			t.Fatalf("counterexample lacks ordered %s transition:\n%s", action, trace)
		}
		remaining = rest
	}
}

func readIssue197WorkerRunner(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := issue190DependencyError(root, nil); err != nil {
		t.Fatalf("Issue197 needs the pinned TLC jar and an executable runtime: %v", err)
	}
	model, err := os.ReadFile(filepath.Join(root, issue197ModelDir, issue197ModelName+".tla"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(root, issue197ModelDir, issue197ModelName+".cfg"))
	if err != nil {
		t.Fatal(err)
	}
	return root, model, cfg
}
