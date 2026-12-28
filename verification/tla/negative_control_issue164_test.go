//go:build formal

package tla

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	issue164DispatcherSpecPath  = "nib/contracts/dispatcherregistry/dispatcher_registry_spec.go"
	issue164DispatcherMaxStates = 150000
	issue164FormalTimeout       = 5 * time.Minute
)

func requireIssue164TLC(t *testing.T) string {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath))); err != nil {
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Skipf("no TLC runtime available for the formal check: %v", err)
	}
	return root
}

func renderIssue164DispatcherModel(t *testing.T, root string) ([]byte, []byte) {
	t.Helper()
	specPath := filepath.Join(root, filepath.FromSlash(issue164DispatcherSpecPath))
	ir, issues, err := specgen.Check(specPath)
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", specPath, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected DispatcherRegistry spec issue: %s", issue.String())
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(DispatcherRegistry): %v", err)
	}
	for _, name := range []string{
		"Inv_NoOrphanPreclaimSlot",
		"Inv_NoDoubleReleaseLiveLease",
		"Inv_AtMostOneActivePerSlot",
	} {
		if !strings.Contains(string(tla), name+" ==") {
			t.Fatalf("generated DispatcherRegistry.tla is missing %s", name)
		}
		if !strings.Contains(string(cfg), name) {
			t.Fatalf("generated DispatcherRegistry.cfg is missing %s", name)
		}
	}
	for _, name := range []string{"Live_NoLostWakeup", "Live_RestartRehydrateConverges"} {
		if !strings.Contains(string(tla), name+" ==") {
			t.Fatalf("generated DispatcherRegistry.tla is missing %s", name)
		}
		if !strings.Contains(string(cfg), name) {
			t.Fatalf("generated DispatcherRegistry.cfg is missing %s", name)
		}
	}
	return tla, cfg
}

func runIssue164DispatcherTLC(t *testing.T, root string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, "DispatcherRegistry.tla")
	cfgPath := filepath.Join(dir, "DispatcherRegistry.cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write DispatcherRegistry.tla: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write DispatcherRegistry.cfg: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), issue164FormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name: "DispatcherRegistry", Dir: dir, TLAFile: tlaPath, CFGFile: cfgPath, TLA: tla, CFG: cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for DispatcherRegistry: %v", err)
	}
	t.Logf("DispatcherRegistry: exit=%d distinct_states=%d in %s",
		result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

func issue164ReplaceOnce(t *testing.T, src []byte, old, replacement string) []byte {
	t.Helper()
	text := string(src)
	if n := strings.Count(text, old); n != 1 {
		t.Fatalf("expected exactly one occurrence of %q, found %d", old, n)
	}
	return []byte(strings.Replace(text, old, replacement, 1))
}

func issue164ReplaceAll(t *testing.T, src []byte, old, replacement string, want int) []byte {
	t.Helper()
	text := string(src)
	if n := strings.Count(text, old); n != want {
		t.Fatalf("expected %d occurrences of %q, found %d", want, old, n)
	}
	return []byte(strings.ReplaceAll(text, old, replacement))
}

// issue164SinglePropertyCfg narrows the CFG to one temporal property so a TLC
// liveness counterexample can only be attributed to that property (TLC 2.16
// does not print the violated temporal property name in the counterexample).
func issue164SinglePropertyCfg(t *testing.T, cfg []byte, property string) []byte {
	t.Helper()
	text := string(cfg)
	const marker = "PROPERTIES\n"
	idx := strings.Index(text, marker)
	if idx < 0 {
		t.Fatal("generated DispatcherRegistry.cfg has no PROPERTIES section")
	}
	if !strings.Contains(text[idx:], property) {
		t.Fatalf("generated DispatcherRegistry.cfg is missing property %s", property)
	}
	return []byte(text[:idx] + marker + "  " + property + "\n")
}

func TestFormal_Issue164GeneratedDispatcherArtifactsMatchSpec(t *testing.T) {
	t.Parallel()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name      string
		generated []byte
	}{
		{name: "DispatcherRegistry.tla", generated: tlaBytes},
		{name: "DispatcherRegistry.cfg", generated: cfgBytes},
	} {
		committed, readErr := os.ReadFile(filepath.Join(generatedDir, item.name))
		if readErr != nil {
			t.Fatalf("read committed generated artifact %s: %v", item.name, readErr)
		}
		if !bytes.Equal(committed, item.generated) {
			t.Fatalf("committed %s drifted from generator output; regenerate with sofa-spec-gen",
				item.name)
		}
	}
}

func TestFormal_DispatcherRegistryPositiveAndStateBudget(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	if states, ok := stageProofMatchesLock(root, "DispatcherRegistry", tlaBytes, cfgBytes); ok {
		if states <= 0 || states > issue164DispatcherMaxStates {
			t.Fatalf("distinct states = %d, want 0 < states <= %d", states, issue164DispatcherMaxStates)
		}
		t.Logf("DispatcherRegistry: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)",
			tlcrunner.LockRelPath, states)
		return
	}
	result := runIssue164DispatcherTLC(t, root, tlaBytes, cfgBytes)
	if result.ExitCode != 0 {
		t.Fatalf("positive DispatcherRegistry model failed with exit %d:\n%s%s",
			result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates <= 0 || result.DistinctStates > issue164DispatcherMaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d",
			result.DistinctStates, issue164DispatcherMaxStates)
	}
}

func TestFormal_Issue164SuppressedLaunchAfterReservationNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`!.task_status = [state.task_status EXCEPT !["t1"] = "RUNNING"]]`,
		`!.task_status = [state.task_status EXCEPT !["t1"] = "LAUNCHING"]]`)
	mutant = issue164ReplaceOnce(t, mutant,
		`!.task_status = [state.task_status EXCEPT !["t2"] = "RUNNING"]]`,
		`!.task_status = [state.task_status EXCEPT !["t2"] = "LAUNCHING"]]`)
	cfg := issue164SinglePropertyCfg(t, cfgBytes, "Live_NoLostWakeup")
	result := runIssue164DispatcherTLC(t, root, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "BindT", "Stuttering")
}

func TestFormal_Issue164EarlyBusyWakeBeforeConfirmedReleaseNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	// Preserve only an already-pending wake at release confirmation: the
	// healthy path re-arms a wake consumed early by ReconcileBusy while the
	// completing task still owns the slot.
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`!.task_lease = [state.task_lease EXCEPT !["t1"] = ClampMaxTaskLease(0)], !.wake_pending = TRUE]`,
		`!.task_lease = [state.task_lease EXCEPT !["t1"] = ClampMaxTaskLease(0)], !.wake_pending = state.wake_pending]`)
	mutant = issue164ReplaceOnce(t, mutant,
		`!.task_lease = [state.task_lease EXCEPT !["t2"] = ClampMaxTaskLease(0)], !.wake_pending = TRUE]`,
		`!.task_lease = [state.task_lease EXCEPT !["t2"] = ClampMaxTaskLease(0)], !.wake_pending = state.wake_pending]`)
	cfg := issue164SinglePropertyCfg(t, cfgBytes, "Live_NoLostWakeup")
	result := runIssue164DispatcherTLC(t, root, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "ReconcileBusy", "ConfirmRelease")
}

func TestFormal_Issue164PreclaimRejectionDropsCleanupKeyNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`     /\ state' = CanonicalizeState([state EXCEPT !.slot_phase = "BIND_BLOCKED"], probes, reminders)`,
		`     /\ state' = CanonicalizeState([state EXCEPT !.preclaim_lease = [state.preclaim_lease EXCEPT ![req_task] = "none"], !.slot_phase = "BIND_BLOCKED"], probes, reminders)`)
	result := runIssue164DispatcherTLC(t, root, mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_NoOrphanPreclaimSlot is violated")
	assertStage13TraceContains(t, combined, "RejectPreclaim")
}

func TestFormal_Issue164AbandonedHeldLeaseWithStaleKeyNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`!.canceled_task = req_task, !.slot_phase = "RELEASE_PENDING"`,
		`!.canceled_task = req_task, !.slot_phase = "IDLE"`)
	result := runIssue164DispatcherTLC(t, root, mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_NoOrphanPreclaimSlot is violated")
	assertStage13TraceContains(t, combined, "CancelBlockedLaunch")
}

func TestFormal_Issue164OverlappingStaleReleaseOnLiveLeaseNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`     /\ (state.task_status[req_task] # "RUNNING")`,
		`     /\ TRUE`)
	result := runIssue164DispatcherTLC(t, root, mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_NoDoubleReleaseLiveLease is violated")
	assertStage13TraceContains(t, combined, "Restart", "StaleRelease", "StartT")
}

func TestFormal_Issue164StaleReleaseBeforeStartNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`     /\ ~((((state.task_status[req_task] = "LAUNCHING") /\ (state.slot_phase = "BOUND"))))`,
		`     /\ TRUE`)
	result := runIssue164DispatcherTLC(t, root, mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_NoDoubleReleaseLiveLease is violated")
	assertStage13TraceContains(t, combined, "Restart", "StaleRelease", "BindT")
}

func TestFormal_Issue164RestartReserveWithoutStartNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`!.task_status = [state.task_status EXCEPT !["t1"] = "RUNNING"]]`,
		`!.task_status = [state.task_status EXCEPT !["t1"] = "LAUNCHING"]]`)
	mutant = issue164ReplaceOnce(t, mutant,
		`!.task_status = [state.task_status EXCEPT !["t2"] = "RUNNING"]]`,
		`!.task_status = [state.task_status EXCEPT !["t2"] = "LAUNCHING"]]`)
	cfg := issue164SinglePropertyCfg(t, cfgBytes, "Live_RestartRehydrateConverges")
	result := runIssue164DispatcherTLC(t, root, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "Restart", "Rehydrate", "BindT")
}

func TestFormal_Issue164RestartWithoutRehydrateNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceAll(t, tlaBytes,
		`(reminders \cup {[name |-> "dispatch-rehydrate", epoch |-> 0]})`,
		`reminders`, 2)
	cfg := issue164SinglePropertyCfg(t, cfgBytes, "Live_RestartRehydrateConverges")
	result := runIssue164DispatcherTLC(t, root, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "Restart")
}

func TestFormal_Issue164TrackingOnlyRehydrateNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceAll(t, tlaBytes,
		`!.rehydrate_pending = FALSE, !.wake_pending = TRUE]`,
		`!.rehydrate_pending = FALSE, !.wake_pending = FALSE]`, 4)
	cfg := issue164SinglePropertyCfg(t, cfgBytes, "Live_RestartRehydrateConverges")
	result := runIssue164DispatcherTLC(t, root, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "Rehydrate_Branch")
}

func TestFormal_Issue164BlindTrackingRehydrateNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue164TLC(t)
	tlaBytes, cfgBytes := renderIssue164DispatcherModel(t, root)
	mutant := issue164ReplaceOnce(t, tlaBytes,
		`!.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = FALSE] EXCEPT !["t2"] = FALSE], !.rehydrate_pending = FALSE`,
		`!.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = TRUE] EXCEPT !["t2"] = TRUE], !.rehydrate_pending = FALSE`)
	cfg := issue164SinglePropertyCfg(t, cfgBytes, "Live_RestartRehydrateConverges")
	result := runIssue164DispatcherTLC(t, root, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "Rehydrate_Branch3")
}
