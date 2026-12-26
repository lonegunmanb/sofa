//go:build formal

package specgen_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

const workerStateFormalTimeout = 10 * time.Minute

func requireWorkerStateFormalPrereqs(t *testing.T) string {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	requireWorkerStateFormalPrereqsAt(t, root)
	return root
}

// requireWorkerStateFormalPrereqsAt fails hard when the pinned TLC jar or a
// runnable TLC container runtime is unavailable. The WorkerState formal suite
// must never report a green result without actually checking the model.
func requireWorkerStateFormalPrereqsAt(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Stat(tlcrunner.ResolveJarPath(root)); err != nil {
		t.Fatalf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Fatalf("no container runtime available for the formal TLC check: %v", err)
	}
}

func renderWorkerStateFormalModel(t *testing.T, root string) ([]byte, []byte) {
	t.Helper()
	specDir := filepath.Join(root, "nib", "contracts", "workerstate")
	ir, issues, err := specgen.Check(specDir)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", specDir, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected TaskWorker spec issue: %s", issue.String())
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(TaskWorker): %v", err)
	}
	if len(ir.Invariants) != 9 {
		t.Fatalf("TaskWorker spec emitted %d invariants, want 9", len(ir.Invariants))
	}
	return tla, cfg
}

func runWorkerStateFormalModel(t *testing.T, root, modelName string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, modelName+".tla")
	cfgPath := filepath.Join(dir, modelName+".cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write %s.tla: %v", modelName, err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write %s.cfg: %v", modelName, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), workerStateFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:    modelName,
		Dir:     dir,
		TLAFile: tlaPath,
		CFGFile: cfgPath,
		TLA:     tla,
		CFG:     cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for %q: %v", modelName, err)
	}
	t.Logf("%s: exit=%d distinct_states=%d in %s",
		modelName, result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

func runWorkerStateNegativeControl(t *testing.T, name, oldText, newText string, expectedCount int, invariant string) {
	t.Helper()
	root := requireWorkerStateFormalPrereqs(t)
	tla, cfg := renderWorkerStateFormalModel(t, root)
	if n := strings.Count(string(tla), oldText); n != expectedCount {
		t.Fatalf("%s: expected %d occurrence(s) of %q, found %d", name, expectedCount, oldText, n)
	}
	mutated := []byte(strings.ReplaceAll(string(tla), oldText, newText))
	result := runWorkerStateFormalModel(t, root, "TaskWorker", mutated, cfg)
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted mutation %q without a counterexample:\n%s", name, result.Stdout)
	}
	combined := result.Stdout + result.Stderr
	want := "Invariant " + invariant + " is violated"
	if !strings.Contains(combined, want) {
		t.Fatalf("TLC did not report %q for mutation %q:\n%s", want, name, combined)
	}
}

// TestFormalWorkerState_PrerequisiteFailuresAreFatal locks in that a missing
// pinned jar or an invalid TLC runner fails the explicitly requested WorkerState
// formal gate instead of skipping to a false green.
func TestFormalWorkerState_PrerequisiteFailuresAreFatal(t *testing.T) {
	const modeEnv = "NIB_TEST_WORKERSTATE_PREREQ_MODE"
	switch os.Getenv(modeEnv) {
	case "invalid_runner":
		root, err := tlcrunner.FindRepoRoot()
		if err != nil {
			t.Fatalf("FindRepoRoot: %v", err)
		}
		t.Setenv(tlcrunner.RuntimeEnv, "dokcer")
		requireWorkerStateFormalPrereqsAt(t, root)
		return
	case "missing_jar":
		t.Setenv(tlcrunner.RuntimeEnv, "java")
		requireWorkerStateFormalPrereqsAt(t, t.TempDir())
		return
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	runChild := func(mode string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestFormalWorkerState_PrerequisiteFailuresAreFatal$")
		cmd.Env = append(os.Environ(), modeEnv+"="+mode)
		if mode == "missing_jar" {
			cmd.Env = append(cmd.Env, "TLA2TOOLS_JAR=")
		}
		output, runErr := cmd.CombinedOutput()
		return string(output), runErr
	}
	if output, runErr := runChild("invalid_runner"); runErr == nil {
		t.Fatalf("invalid SOFA_TLC_RUNNER unexpectedly passed:\n%s", output)
	} else if !strings.Contains(output, "no container runtime available") {
		t.Fatalf("invalid SOFA_TLC_RUNNER did not fail on runtime detection:\n%s", output)
	}
	if output, runErr := runChild("missing_jar"); runErr == nil {
		t.Fatalf("missing pinned TLC jar unexpectedly passed:\n%s", output)
	} else if !strings.Contains(output, "pinned TLC jar is missing") {
		t.Fatalf("missing pinned TLC jar did not fail on prerequisite check:\n%s", output)
	}
}

func TestFormalWorkerState_GeneratedArtifactsMatchSpec(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	generatedTLA, generatedCFG := renderWorkerStateFormalModel(t, root)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name      string
		generated []byte
	}{
		{name: "TaskWorker.tla", generated: generatedTLA},
		{name: "TaskWorker.cfg", generated: generatedCFG},
	} {
		committedPath := filepath.Join(generatedDir, item.name)
		committed, readErr := os.ReadFile(committedPath)
		if readErr != nil {
			t.Fatalf("read committed generated artifact %s: %v", item.name, readErr)
		}
		if !bytes.Equal(committed, item.generated) {
			t.Fatalf("committed %s drifted from generator output; run scripts/verify-tla.sh --update-lock", item.name)
		}
	}
}

func TestFormalWorkerState_PositiveAndStateBudget(t *testing.T) {
	root := requireWorkerStateFormalPrereqs(t)
	tla, cfg := renderWorkerStateFormalModel(t, root)
	if states, ok := specgenProofMatchesLock(root, "TaskWorker", tla, cfg); ok {
		if states <= 0 || states > 100000 {
			t.Fatalf("TaskWorker distinct states = %d, want 0 < states <= 100000", states)
		}
		t.Logf("TaskWorker: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)",
			tlcrunner.LockRelPath, states)
		return
	}
	result := runWorkerStateFormalModel(t, root, "TaskWorker", tla, cfg)
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the positive TaskWorker model with exit code %d:\n%s%s",
			result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates <= 0 || result.DistinctStates > 100000 {
		t.Fatalf("TaskWorker distinct states = %d, want 0 < states <= 100000", result.DistinctStates)
	}
}

func TestFormalWorkerState_NegControl_StaleProcessAdmittedOnReserve(t *testing.T) {
	runWorkerStateNegativeControl(t,
		"stale_process_admitted_on_reserve",
		`((state.initialized /\ ~(state.draining)) /\ (req_process_id = state.current_process))`,
		`(state.initialized /\ ~(state.draining))`,
		2,
		"Inv_StaleProcessNeverAdmitted",
	)
}

// TestFormalWorkerState_NegControl_EpochExecutionFenceRemovedAllowsPostEvictionReexec
// is the delivered F4 negative control. Slice 257 blueprint line 249 named
// suppressing the SettleCompleted completion-ledger write instead, but under
// the revised model OnBeginReserve carries an independent epoch execution
// fence (state.exec_count[req_key] = 0) that CommitLaunch increments, so
// omitting the completion write alone still blocks reexecution of the same
// process attempt and cannot independently witness Inv_AtMostOncePerProcessAttempt.
// Removing the epoch execution fence itself is therefore the mutation that
// directly exercises the at-most-once invariant in real TLC.
func TestFormalWorkerState_NegControl_EpochExecutionFenceRemovedAllowsPostEvictionReexec(t *testing.T) {
	runWorkerStateNegativeControl(t,
		"epoch_execution_fence_removed_allows_post_eviction_reexec",
		`(state.exec_count[req_key] = 0)`,
		`(TRUE)`,
		2,
		"Inv_AtMostOncePerProcessAttempt",
	)
}

func TestFormalWorkerState_NegControl_SkipCapacityCheckOnReserve(t *testing.T) {
	runWorkerStateNegativeControl(t,
		"skip_capacity_check_on_reserve",
		`state.active_count < state.max_concurrency`,
		`state.active_count < MaxActiveCount`,
		2,
		"Inv_CapacityNeverExceeded",
	)
}

func TestFormalWorkerState_NegControl_RotationForgetsToClearCompleted(t *testing.T) {
	runWorkerStateNegativeControl(t,
		"rotation_forgets_to_clear_completed",
		`!.completed = [k \in Keys |-> FALSE], !.completed_order = <<>>, !.completed_owner = [k \in Keys |-> "none"], `,
		`!.completed_order = <<>>, `,
		1,
		"Inv_RotatedProcessIsolated",
	)
}

func TestFormalWorkerState_NegControl_UnboundedCompletedRetentionDrift(t *testing.T) {
	runWorkerStateNegativeControl(t,
		"unbounded_completed_retention_drift",
		`Len(state.completed_order) >= state.ledger_limit`,
		`FALSE`,
		4,
		"Inv_CompletedRetentionBounded",
	)
}
