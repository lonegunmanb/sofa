//go:build formal

package tla

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const issue155MaxDistinctStates = 200000

func renderIssue155OperatorRunGlobalModel(t *testing.T, root string) ([]byte, []byte) {
	t.Helper()
	specPath := filepath.Join(root, "contracts", "actors", "operator_run_global_spec.go")
	ir, issues, err := specgen.Check(specPath)
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", specPath, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected OperatorRunGlobal spec issue: %s", issue.String())
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(OperatorRunGlobal): %v", err)
	}
	for _, name := range []string{
		"Inv_NoAdmitOrResumeWhilePaused",
		"Inv_AdmissionFencedByRegistration",
		"Inv_ManualPausePreserved",
		"Inv_NoStaleQueuedResume",
		"Inv_PendingIntentConsistent",
		"Inv_TerminalImmutable",
		"Inv_PendingIntentNotManualOrTerminal",
		"Inv_IndexMonotonic",
		"Inv_OutboxCarriesSource",
		"Live_PendingIntentConverges",
		"Live_OpIndexConverges",
	} {
		if !strings.Contains(string(tla), name) || !strings.Contains(string(cfg), name) {
			t.Fatalf("generated OperatorRunGlobal artifacts are missing %s", name)
		}
	}
	return tla, cfg
}

// issue155ReplaceInAction replaces every occurrence of old inside one generated
// action block and fails when the expected number of occurrences is missing.
func issue155ReplaceInAction(t *testing.T, tla []byte, action, old, replacement string, want int) []byte {
	t.Helper()
	text := string(tla)
	header := action + " ==\n"
	start := strings.Index(text, header)
	if start < 0 {
		t.Fatalf("generated OperatorRunGlobal.tla has no %s action", action)
	}
	bodyStart := start + len(header)
	rest := text[bodyStart:]
	end := strings.Index(rest, "\n\n")
	if end < 0 {
		t.Fatalf("generated OperatorRunGlobal.tla has no action terminator after %s", action)
	}
	block := rest[:end]
	if count := strings.Count(block, old); count != want {
		t.Fatalf("%s block expected %d occurrence(s) of %q, found %d", action, want, old, count)
	}
	mutated := strings.ReplaceAll(block, old, replacement)
	return []byte(text[:bodyStart] + mutated + rest[end:])
}

// issue155SingleTemporalCfg keeps the specification and every safety invariant
// but leaves only the expected temporal property so TLC diagnostics cannot be
// satisfied by an unrelated liveness failure (QC-008).
func issue155SingleTemporalCfg(t *testing.T, cfg []byte, property string) []byte {
	t.Helper()
	base := string(cfg)
	for _, name := range []string{"Live_PendingIntentConverges", "Live_OpIndexConverges"} {
		if !strings.Contains(base, name) {
			t.Fatalf("base cfg is missing temporal property %s", name)
		}
	}
	lines := strings.Split(base, "\n")
	out := make([]string, 0, len(lines))
	inProperties := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "PROPERTIES" {
			inProperties = true
			out = append(out, line, "  "+property)
			continue
		}
		if inProperties {
			continue
		}
		out = append(out, line)
	}
	isolated := strings.Join(out, "\n")
	if strings.Count(isolated, "Live_") != 1 {
		t.Fatalf("isolated cfg must contain exactly one temporal property:\n%s", isolated)
	}
	return []byte(isolated)
}

func assertIssue155TraceContainsAnyAction(t *testing.T, combined string, actions ...string) {
	t.Helper()
	for _, action := range actions {
		if strings.Contains(combined, action) {
			return
		}
	}
	t.Fatalf("counterexample trace does not contain any of %v:\n%s", actions, combined)
}

func TestFormal_Issue155OperatorRunGlobalPositiveAndStateBudget(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name      string
		generated []byte
	}{
		{name: "OperatorRunGlobal.tla", generated: tlaBytes},
		{name: "OperatorRunGlobal.cfg", generated: cfgBytes},
	} {
		committed, err := os.ReadFile(filepath.Join(generatedDir, item.name))
		if err != nil {
			t.Fatalf("read committed generated artifact %s: %v", item.name, err)
		}
		if !bytes.Equal(bytes.ReplaceAll(committed, []byte("\r\n"), []byte("\n")), bytes.ReplaceAll(item.generated, []byte("\r\n"), []byte("\n"))) {
			t.Fatalf("committed %s drifted from generator output; regenerate with sofa-spec-gen", item.name)
		}
	}
	if states, ok := stageProofMatchesLock(root, "OperatorRunGlobal", tlaBytes, cfgBytes); ok {
		if states <= 0 || states > issue155MaxDistinctStates {
			t.Fatalf("distinct states = %d, want 0 < states <= %d", states, issue155MaxDistinctStates)
		}
		t.Logf("OperatorRunGlobal: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)",
			tlcrunner.LockRelPath, states)
		return
	}
	result := runStage13TLC(t, root, "OperatorRunGlobal", tlaBytes, cfgBytes)
	if result.ExitCode != 0 {
		t.Fatalf("positive OperatorRunGlobal model failed with exit %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates <= 0 || result.DistinctStates > issue155MaxDistinctStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", result.DistinctStates, issue155MaxDistinctStates)
	}
	if !strings.Contains(result.Stdout+result.Stderr, "No error has been found") {
		t.Fatalf("TLC did not report a clean OperatorRunGlobal run:\n%s%s", result.Stdout, result.Stderr)
	}
}

// TestFormal_Issue155ManualPauseOwnershipNegativeControl models #150 QC-001:
// GlobalEStop overwrites a manually settling PAUSING run's durable ownership
// witness, so the run can later be auto-resumed by a global resume.
func TestFormal_Issue155ManualPauseOwnershipNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "GlobalEStop",
		`!.global_mode = "ESTOP",`,
		`!.global_mode = "ESTOP", !.manual_paused = [state.manual_paused EXCEPT !["r1"] = FALSE],`, 16)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_ManualPausePreserved is violated")
	assertStage13TraceContains(t, combined, "ManualPauseRun", "GlobalEStop")
}

// TestFormal_Issue155StaleReplayNegativeControl models #149 QC-002: a retained
// prior PAUSE command replays after a newer RESUME already started the run and
// the epoch fence is ignored, corrupting the run status and provenance.
func TestFormal_Issue155StaleReplayNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "ReplayPriorCmdR1_Branch16",
		`/\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))`,
		`/\ TRUE`, 1)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_PendingIntentConsistent is violated")
	assertStage13TraceContains(t, combined, "GlobalPause", "GlobalResume", "ReplayPriorCmdR1")
}

// TestFormal_Issue155StaleQueuedGlobalResumeNegativeControl models #149
// QC-003: a queued global resume is consumed after a newer GlobalEStop
// superseded it while the worker was still settling.
func TestFormal_Issue155StaleQueuedGlobalResumeNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "RunSettlePausedR1_Branch1",
		`/\ (((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1)))`,
		`/\ (state.queued_resume_epoch["r1"] # 0)`, 1)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_NoAdmitOrResumeWhilePaused is violated")
	assertStage13TraceContains(t, combined, "GlobalPause", "GlobalResume", "GlobalEStop", "RunSettlePausedR1")
}

// TestFormal_Issue155CrashLostPendingIntentNegativeControl models #149
// QC-004: a crash/restart drops the durable pending intent, so fairness can no
// longer converge the run to the global target status.
func TestFormal_Issue155CrashLostPendingIntentNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "CrashRestart",
		`/\ (state.crash_count < 1)`,
		`/\ ((state.crash_count < 1) /\ (state.global_mode # "NONE"))`, 1)
	mutant = issue155ReplaceInAction(t, mutant, "CrashRestart",
		`!.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]]`,
		`!.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]]`, 1)
	isolatedCfg := issue155SingleTemporalCfg(t, cfgBytes, "Live_PendingIntentConverges")
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, isolatedCfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	if strings.Contains(combined, "Invariant Inv_") {
		t.Fatalf("safety invariant should remain satisfied in temporal control:\n%s", combined)
	}
	assertIssue155TraceContainsAnyAction(t, combined, "GlobalPause", "GlobalEStop")
	assertStage13TraceContains(t, combined, "CrashRestart")
}

// TestFormal_Issue155EpochOnlyAckNegativeControl models #149 QC-004: the
// receiver clears pending intent without applying the target PAUSING status,
// so epoch agreement alone is insufficient.
func TestFormal_Issue155EpochOnlyAckNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "DeliverOpToRunCmdR1_Branch17",
		`!.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], `,
		``, 1)
	mutant = issue155ReplaceInAction(t, mutant, "DeliverOpToRunCmdR1_Branch17",
		`, !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSING"]`,
		``, 1)
	isolatedCfg := issue155SingleTemporalCfg(t, cfgBytes, "Live_PendingIntentConverges")
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, isolatedCfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	if strings.Contains(combined, "Invariant Inv_") {
		t.Fatalf("safety invariant should remain satisfied in temporal control:\n%s", combined)
	}
	assertStage13TraceContains(t, combined, "GlobalPause", "DeliverOpToRunCmdR1")
}

// TestFormal_Issue155UnfencedAdmissionNegativeControl models #149 QC-005 (F1):
// apply/fork/diverge registers a new pending index entry while a global lock is
// active because the admission guard is missing.
func TestFormal_Issue155UnfencedAdmissionNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "OperatorAdmitRun",
		"/\\ (state.global_mode = \"NONE\")\n     /\\ (state.op_index[req_run] = \"NONE\")\n     /\\ (state.run_status[req_run] = \"QUEUED\")\n     /\\ (state.global_mode # \"NONE\")",
		"/\\ TRUE\n     /\\ (state.op_index[req_run] = \"NONE\")\n     /\\ (state.run_status[req_run] = \"QUEUED\")\n     /\\ (state.global_mode # \"NONE\")", 1)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_AdmissionFencedByRegistration is violated")
	assertIssue155TraceContainsAnyAction(t, combined, "GlobalPause", "GlobalEStop")
	assertStage13TraceContains(t, combined, "OperatorAdmitRun")
}

// TestFormal_Issue155InterveningLockDispatchNegativeControl models #149
// QC-005: a run registered while unlocked is dispatched after an intervening
// GlobalPause because the first-dispatch transition ignores the lock.
func TestFormal_Issue155InterveningLockDispatchNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "RunStartDispatchR1",
		`/\ (state.global_mode = "NONE")`,
		`/\ TRUE`, 1)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_NoAdmitOrResumeWhilePaused is violated")
	assertIssue155TraceContainsAnyAction(t, combined, "GlobalPause", "GlobalEStop")
	assertStage13TraceContains(t, combined, "OperatorAdmitRun", "RunStartDispatchR1")
}

// TestFormal_Issue155TerminalRevivalNegativeControl models #150 QC-006: a
// delayed global command delivers PAUSE to an already FAILED run, reviving its
// status and violating terminal immutability.
func TestFormal_Issue155TerminalRevivalNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "DeliverOpToRunCmdR1_Branch7",
		`/\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))`,
		`/\ TRUE`, 1)
	mutant = issue155ReplaceInAction(t, mutant, "DeliverOpToRunCmdR1_Branch7",
		`/\ (state.run_status["r1"] = "RUNNING")`,
		`/\ (((state.run_status["r1"] = "RUNNING") \/ (state.run_status["r1"] = "SUCCEEDED")) \/ (state.run_status["r1"] = "FAILED"))`, 1)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_TerminalImmutable is violated")
	assertStage13TraceContains(t, combined, "GlobalEStop", "RunFinishTerminal", "DeliverOpToRunCmdR1")
}

// TestFormal_Issue155TerminalOutcomeMutationNegativeControl models #150
// QC-006: a terminal run rewrites its recorded outcome from FAILED to
// SUCCEEDED, which terminal immutability must reject.
func TestFormal_Issue155TerminalOutcomeMutationNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "RunFinishTerminal",
		`!.run_status = [state.run_status EXCEPT ![req_run] = "FAILED"]`,
		`!.run_status = [state.run_status EXCEPT ![req_run] = "SUCCEEDED"]`, 1)
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, cfgBytes)
	combined := assertStage13Violated(t, result, "Invariant Inv_TerminalImmutable is violated")
	assertStage13TraceContains(t, combined, "RunFinishTerminal")
}

// TestFormal_Issue155IndexRevisionRegressionNegativeControl models #154
// QC-007: a delayed prior PAUSING outbox report overwrites the settled PAUSED
// operator index because the receiver revision guard is missing, leaving the
// index stuck at PAUSING.
func TestFormal_Issue155IndexRevisionRegressionNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "DrainPriorOutboxR1_Branch2",
		`/\ (2 > state.op_index_rev["r1"])`,
		`/\ TRUE`, 1)
	mutant = issue155ReplaceInAction(t, mutant, "DrainPriorOutboxR1_Branch2",
		`ClampMaxOpIndexRev(2)`,
		`ClampMaxOpIndexRev(8)`, 1)
	isolatedCfg := issue155SingleTemporalCfg(t, cfgBytes, "Live_OpIndexConverges")
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, isolatedCfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	if strings.Contains(combined, "Invariant Inv_") {
		t.Fatalf("safety invariant should remain satisfied in temporal control:\n%s", combined)
	}
	assertStage13TraceContains(t, combined, "RunSettlePausedR1", "DrainRunToOpOutboxR1", "DrainPriorOutboxR1")
}

// TestFormal_Issue155MissingSettleOutboxNegativeControl models #154:
// RunSettlePaused settles to PAUSED but forgets to write the durable PAUSED
// outbox snapshot, so the OperatorActor index remains stuck at PAUSING.
func TestFormal_Issue155MissingSettleOutboxNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	tlaBytes, cfgBytes := renderIssue155OperatorRunGlobalModel(t, root)
	mutant := issue155ReplaceInAction(t, tlaBytes, "RunSettlePausedR1_Branch6",
		`!.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_GLOBAL"], `,
		``, 1)
	isolatedCfg := issue155SingleTemporalCfg(t, cfgBytes, "Live_OpIndexConverges")
	result := runStage13TLC(t, root, "OperatorRunGlobal", mutant, isolatedCfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	if strings.Contains(combined, "Invariant Inv_") {
		t.Fatalf("safety invariant should remain satisfied in temporal control:\n%s", combined)
	}
	assertStage13TraceContains(t, combined, "GlobalPause", "RunSettlePausedR1")
}
