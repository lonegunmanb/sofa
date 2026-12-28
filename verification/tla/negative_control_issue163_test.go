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

const issue163FormalTimeout = 5 * time.Minute

func requireIssue163TLC(t *testing.T) string {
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

func renderIssue163TaskModel(t *testing.T, root string) ([]byte, []byte) {
	t.Helper()
	specPath := filepath.Join(root, "nib", "contracts", "task", "task_spec.go")
	ir, issues, err := specgen.Check(specPath)
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", specPath, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected Task spec issue: %s", issue.String())
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(Task): %v", err)
	}
	for _, name := range []string{"Inv_PausedNoUnansweredDecision", "Inv_DecisionAnsweredRequiresID"} {
		if !strings.Contains(string(tla), name) {
			t.Fatalf("generated Task.tla is missing %s", name)
		}
		if !strings.Contains(string(cfg), name) {
			t.Fatalf("generated Task.cfg is missing %s", name)
		}
	}
	return tla, cfg
}

func runIssue163TaskTLC(t *testing.T, root string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, "Task.tla")
	cfgPath := filepath.Join(dir, "Task.cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write Task.tla: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write Task.cfg: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), issue163FormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name: "Task", Dir: dir, TLAFile: tlaPath, CFGFile: cfgPath, TLA: tla, CFG: cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for Task: %v", err)
	}
	t.Logf("Task: exit=%d distinct_states=%d in %s",
		result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

func TestFormal_Issue163GeneratedTaskArtifactsMatchSpec(t *testing.T) {
	t.Parallel()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	tlaBytes, cfgBytes := renderIssue163TaskModel(t, root)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name      string
		generated []byte
	}{
		{name: "Task.tla", generated: tlaBytes},
		{name: "Task.cfg", generated: cfgBytes},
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

func mutateIssue163PauseTask(t *testing.T, tla []byte) []byte {
	t.Helper()
	text := string(tla)
	const header = "PauseTask ==\n"
	start := strings.Index(text, header)
	if start < 0 {
		t.Fatal("generated Task.tla has no PauseTask action")
	}
	rest := text[start+len(header):]
	end := strings.Index(rest, "\n\n")
	if end < 0 {
		t.Fatal("generated Task.tla has no action terminator after PauseTask")
	}
	block := rest[:end]
	const fragment = `!.decision_id = "none", `
	const want = 5
	if n := strings.Count(block, fragment); n != want {
		t.Fatalf("PauseTask expected %d decision-clear projections, found %d", want, n)
	}
	mutated := strings.ReplaceAll(block, fragment, "")
	return []byte(text[:start+len(header)] + mutated + rest[end:])
}

const issue163DecisionGuardProperties = `
Issue163WaitHumanStuttersFromPaused ==
    [][(state.status = "PAUSED") /\ WaitHuman => (state' = state)]_vars

Issue163PauseTaskStuttersFromDecisionAnswered ==
    [][(state.status = "DECISION_ANSWERED") /\ PauseTask => (state' = state)]_vars

Issue163LegalWaitReachesWaitingHuman ==
    [][(state.status = "QUEUED") /\ ~state.lease_held /\ ~state.claim_pending /\ WaitHuman => (state'.status = "WAITING_HUMAN")]_vars

Issue163PauseOverUnansweredWaitReachesPaused ==
    [][(state.status = "WAITING_HUMAN") /\ state.decision_present /\ ~state.decision_answered /\ ~state.lease_held /\ ~state.claim_pending /\ PauseTask => (state'.status = "PAUSED")]_vars
`

func appendIssue163Properties(t *testing.T, tla []byte, props string) []byte {
	t.Helper()
	text := string(tla)
	idx := strings.LastIndex(text, "\n====")
	if idx < 0 {
		t.Fatal("generated Task.tla has no module terminator")
	}
	return []byte(text[:idx] + "\n" + props + text[idx:])
}

func issue163PropertyCfg(t *testing.T, cfg []byte, properties ...string) []byte {
	t.Helper()
	if len(properties) == 0 {
		t.Fatal("issue163PropertyCfg requires at least one property")
	}
	out := append([]byte(nil), cfg...)
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	out = append(out, []byte("\nPROPERTY\n")...)
	for _, property := range properties {
		out = append(out, []byte("  "+property+"\n")...)
	}
	return out
}

func replaceIssue163ActionGuard(t *testing.T, tla []byte, action, old, replacement string) []byte {
	t.Helper()
	text := string(tla)
	header := action + " ==\n"
	start := strings.Index(text, header)
	if start < 0 {
		t.Fatalf("generated Task.tla has no %s action", action)
	}
	rest := text[start+len(header):]
	end := strings.Index(rest, "\n\n")
	if end < 0 {
		t.Fatalf("generated Task.tla has no action terminator after %s", action)
	}
	block := rest[:end]
	if !strings.Contains(block, old) {
		t.Fatalf("%s block is missing expected guard %q", action, old)
	}
	mutated := strings.ReplaceAll(block, old, replacement)
	return []byte(text[:start+len(header)] + mutated + rest[end:])
}

func TestFormal_Issue163DecisionTransitionGuardsHold(t *testing.T) {
	t.Parallel()
	root := requireIssue163TLC(t)
	tlaBytes, cfgBytes := renderIssue163TaskModel(t, root)
	if states, ok := stageProofMatchesLock(root, "Task", tlaBytes, cfgBytes); ok {
		t.Logf("Task (Issue163 guards): SKIP redundant TLC (matched proofs.lock.json, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", states)
		return
	}
	withProps := appendIssue163Properties(t, tlaBytes, issue163DecisionGuardProperties)
	cfg := issue163PropertyCfg(t, cfgBytes,
		"Issue163WaitHumanStuttersFromPaused",
		"Issue163PauseTaskStuttersFromDecisionAnswered",
		"Issue163LegalWaitReachesWaitingHuman",
		"Issue163PauseOverUnansweredWaitReachesPaused",
	)
	result := runIssue163TaskTLC(t, root, withProps, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected decision transition guard properties:\n%s", combined)
	}
	if !strings.Contains(combined, "No error has been found") {
		t.Fatalf("TLC did not report a clean run:\n%s", combined)
	}
}

func TestFormal_Issue163WaitHumanRejectsPausedNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue163TLC(t)
	tlaBytes, cfgBytes := renderIssue163TaskModel(t, root)
	withProps := appendIssue163Properties(t, tlaBytes, issue163DecisionGuardProperties)
	mutant := replaceIssue163ActionGuard(t, withProps, "WaitHuman", `(state.status # "PAUSED")`, "TRUE")
	cfg := issue163PropertyCfg(t, cfgBytes, "Issue163WaitHumanStuttersFromPaused")
	result := runIssue163TaskTLC(t, root, mutant, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted WaitHuman reopening a paused task:\n%s", combined)
	}
	const want = "Action property Issue163WaitHumanStuttersFromPaused is violated"
	if !strings.Contains(combined, want) {
		t.Fatalf("TLC output does not contain %q:\n%s", want, combined)
	}
}

func TestFormal_Issue163PauseTaskRejectsAnsweredNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue163TLC(t)
	tlaBytes, cfgBytes := renderIssue163TaskModel(t, root)
	withProps := appendIssue163Properties(t, tlaBytes, issue163DecisionGuardProperties)
	mutant := replaceIssue163ActionGuard(t, withProps, "PauseTask", `(state.status # "DECISION_ANSWERED")`, "TRUE")
	mutant = replaceIssue163ActionGuard(t, mutant, "PauseTask", `~(state.decision_answered)`, "TRUE")
	cfg := issue163PropertyCfg(t, cfgBytes, "Issue163PauseTaskStuttersFromDecisionAnswered")
	result := runIssue163TaskTLC(t, root, mutant, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted PauseTask erasing an answered decision:\n%s", combined)
	}
	const want = "Action property Issue163PauseTaskStuttersFromDecisionAnswered is violated"
	if !strings.Contains(combined, want) {
		t.Fatalf("TLC output does not contain %q:\n%s", want, combined)
	}
}

func TestFormal_Issue163PauseTaskOmitsDecisionClearNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireIssue163TLC(t)
	tlaBytes, cfgBytes := renderIssue163TaskModel(t, root)
	mutated := mutateIssue163PauseTask(t, tlaBytes)
	result := runIssue163TaskTLC(t, root, mutated, cfgBytes)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted PauseTask without clearing DecisionID:\n%s", combined)
	}
	const want = "Invariant Inv_PausedNoUnansweredDecision is violated"
	if !strings.Contains(combined, want) {
		t.Fatalf("TLC output does not contain %q:\n%s", want, combined)
	}
}
