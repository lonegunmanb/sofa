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
	issue203ModelName = "MergeRework"
	issue203ModelDir  = "verification/tla/mergerework"
	issue203MaxStates = 250_000
)

func TestFormal_Issue203MergeReworkNegativeControls(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue203MergeRework(t)
	baseline := runStage13TLC(t, root, issue203ModelName, model, cfg)
	if baseline.ExitCode != 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("unmutated model did not pass TLC (exit %d):\n%s%s", baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	if baseline.DistinctStates <= 0 || baseline.DistinctStates > issue203MaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", baseline.DistinctStates, issue203MaxStates)
	}
	for _, tc := range []struct {
		invariant, old, replacement string
		actions                     []string
	}{
		{
			invariant:   "BoundedMergeRework",
			old:         `Exhausted(pair) == state.counts[pair] >= state.maxReworks`,
			replacement: `Exhausted(pair) == state.counts[pair] > state.maxReworks`,
			actions:     []string{"ReportConflict"},
		},
		{
			invariant: "RepeatedIdenticalGateFailureCircuits",
			old:       `IF repeated THEN "Circuit"`, replacement: `IF FALSE THEN "Circuit"`,
			actions: []string{"ReportGateFailure", "DispatchWorker", "ReportGateFailure"},
		},
	} {
		t.Run(tc.invariant, func(t *testing.T) {
			mutant := replaceStage13Once(t, model, tc.old, tc.replacement)
			result := runStage13TLC(t, root, issue203ModelName, mutant, cfg)
			trace := assertStage13Violated(t, result, "Invariant "+tc.invariant+" is violated")
			assertIssue197OrderedActions(t, trace, tc.actions)
		})
	}
}

func TestFormal_Issue203MergeReworkReachability(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue203MergeRework(t)
	for _, tc := range []struct {
		invariant string
		actions   []string
	}{
		{"NoDefaultBudgetExhaustion", []string{"DispatchWorker", "DispatchWorker", "DispatchWorker", "ReportConflict"}},
		{"NoZeroBudgetFailure", []string{"ReportConflict"}},
		{"NoGateCircuit", []string{"ReportGateFailure", "DispatchWorker", "ReportGateFailure"}},
		{"NoReplayAtCircuit", []string{"ReportGateFailure", "DispatchWorker", "ReportGateFailure", "ReplayResult"}},
		{"NoTwoPairsReworked", nil},
		{"NoChangedGateRetried", []string{"DispatchWorker", "ReportGateFailure"}},
	} {
		t.Run(tc.invariant, func(t *testing.T) {
			witnessCfg := []byte(string(cfg) + "INVARIANT " + tc.invariant + "\n")
			result := runStage13TLC(t, root, issue203ModelName, model, witnessCfg)
			trace := assertStage13Violated(t, result, "Invariant "+tc.invariant+" is violated")
			assertIssue197OrderedActions(t, trace, tc.actions)
		})
	}
}

func readIssue203MergeRework(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := issue190DependencyError(root, nil); err != nil {
		t.Fatalf("Issue203 needs the pinned TLC jar and an executable runtime: %v", err)
	}
	model, err := os.ReadFile(filepath.Join(root, issue203ModelDir, issue203ModelName+".tla"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(root, issue203ModelDir, issue203ModelName+".cfg"))
	if err != nil {
		t.Fatal(err)
	}
	return root, model, cfg
}
