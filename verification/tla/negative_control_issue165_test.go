//go:build formal

package tla

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	issue165ModelName = "RunInterventionGit"
	issue165SpecPath  = "contracts/actors/run_intervention_git_spec.go"
	issue165MaxStates = 100_000

	issue165BeforeGitConfirmed  = "Inv_NoSucceededBeforeGitConfirmed"
	issue165SiblingDispatch     = "Inv_NoUnrelatedDispatchWhilePromoting"
	issue165PausedRevival       = "Inv_NoReviveUnderGlobalPause"
	issue165ClearedAcceptance   = "Inv_RerunClearsForceAccepted"
	issue165ResumePreserved     = "Inv_ResumeObligationPreserved"
	issue165ResumeConserved     = "Inv_ResumeObligationConserved"
	issue165CancelledSuperseded = "Inv_CancelledResumeSuperseded"
	issue165DownstreamFresh     = "Inv_DownstreamInputGenerationFresh"
	issue165ParkedPause         = "Inv_ParkedConfirmationRequiresPause"
	issue165ResumeDispatch      = "Live_ResumeFailedDispatches"
	issue165PromotionSettles    = "Live_PromotionEventuallySettles"
)

var issue165PromotingWrite = regexp.MustCompile(`(!\.node_status = (?:\[state\.node_status EXCEPT !\[[^\]\n]+\] = )?)"PROMOTING"`)

const (
	issue165OrderedReach     = "Reach165_OrderedResumeWitness"
	issue165OrderedInvariant = "Inv165_OrderedResumeWitnessNegation"
	issue165OrderedReachBody = `  /\ hist = 4
  /\ state.resume_state["w1"] = "DISPATCHED"
  /\ state.node_status["w1"] = "RUNNING"
  /\ state.resume_gen["w1"] = 1
  /\ state.node_gen["w1"] = 1
  /\ state.node_status["w3"] = "SUCCEEDED"
  /\ state.run_status = "RUNNING"`
)

// issue165OrderedHistStep advances a test-only history variable only through
// the ordered witness: accept w1 gen 1, fail w3 while w1 is still PENDING,
// confirm w3's force promotion to restore RUNNING, then dispatch w1 gen 1.
const issue165OrderedHistStep = `HistStep ==
  hist' = IF ((hist = 0) /\ (state.run_status = "FAILED") /\ (state.resume_state["w1"] = "IDLE") /\ (state.node_status["w1"] = "FAILED") /\ (state.node_gen["w1"] = 0) /\ (state'.run_status = "RUNNING") /\ (state'.resume_state["w1"] = "PENDING") /\ (state'.node_status["w1"] = "PENDING") /\ (state'.node_gen["w1"] = 1) /\ (state'.resume_gen["w1"] = 1))
              THEN 1
              ELSE IF ((hist = 1) /\ (state.run_status = "RUNNING") /\ (state.resume_state["w1"] = "PENDING") /\ (state.node_status["w1"] = "PENDING") /\ (state.node_gen["w1"] = 1) /\ (state.resume_gen["w1"] = 1) /\ (state.node_status["w3"] = "RUNNING") /\ (state'.run_status = "FAILED") /\ (state'.resume_state["w1"] = "PENDING") /\ (state'.node_status["w1"] = "PENDING") /\ (state'.node_gen["w1"] = 1) /\ (state'.node_status["w3"] = "FAILED"))
              THEN 2
              ELSE IF ((hist = 2) /\ (state.run_status = "FAILED") /\ (state.global_paused = FALSE) /\ (state.resume_state["w1"] = "PENDING") /\ (state.node_status["w1"] = "PENDING") /\ (state.node_gen["w1"] = 1) /\ (state.node_status["w3"] = "PROMOTING") /\ (state'.run_status = "RUNNING") /\ (state'.global_paused = FALSE) /\ (state'.resume_state["w1"] = "PENDING") /\ (state'.node_status["w1"] = "PENDING") /\ (state'.node_gen["w1"] = 1) /\ (state'.node_status["w3"] = "SUCCEEDED") /\ (state'.git_confirmed["w3"] = TRUE) /\ (state'.pending_git_op["w3"] = "NONE"))
              THEN 3
              ELSE IF ((hist = 3) /\ (state.run_status = "RUNNING") /\ (state.global_paused = FALSE) /\ (state.resume_state["w1"] = "PENDING") /\ (state.node_status["w1"] = "PENDING") /\ (state.node_gen["w1"] = 1) /\ (state.resume_gen["w1"] = 1) /\ (state.node_status["w3"] = "SUCCEEDED") /\ (state'.run_status = "RUNNING") /\ (state'.resume_state["w1"] = "DISPATCHED") /\ (state'.node_status["w1"] = "RUNNING") /\ (state'.node_gen["w1"] = 1) /\ (state'.resume_gen["w1"] = 1) /\ (state'.node_status["w3"] = "SUCCEEDED"))
              THEN 4
              ELSE hist`

var issue165TLADefinition = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*(?:\([^)]*\))?) ==`)

func renderIssue165RunInterventionGit(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	specPath := filepath.Join(root, filepath.FromSlash(issue165SpecPath))
	ir, issues, err := specgen.Check(specPath)
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", specPath, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected %s spec issue: %s", issue165ModelName, issue.String())
	}
	if ir.Name != issue165ModelName {
		t.Fatalf("actor model = %q, want %q", ir.Name, issue165ModelName)
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(%s): %v", issue165ModelName, err)
	}
	for _, name := range []string{
		issue165BeforeGitConfirmed, issue165SiblingDispatch, issue165PausedRevival,
		issue165ClearedAcceptance, issue165ResumePreserved, issue165ResumeConserved,
		issue165CancelledSuperseded, issue165DownstreamFresh, issue165ParkedPause,
		issue165ResumeDispatch, issue165PromotionSettles,
	} {
		if !strings.Contains(string(tla), "\n"+name+" ==") || !strings.Contains(string(cfg), "\n  "+name+"\n") {
			t.Fatalf("generated %s artifacts are missing %s", issue165ModelName, name)
		}
	}
	return root, tla, cfg
}

func TestFormal_Issue165RunInterventionGitPositiveAndStateBudget(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name string
		data []byte
	}{
		{issue165ModelName + ".tla", tla},
		{issue165ModelName + ".cfg", cfg},
	} {
		committed, err := os.ReadFile(filepath.Join(generatedDir, item.name))
		if err != nil {
			t.Fatalf("read committed generated artifact %s: %v", item.name, err)
		}
		if !bytes.Equal(bytes.ReplaceAll(committed, []byte("\r\n"), []byte("\n")), bytes.ReplaceAll(item.data, []byte("\r\n"), []byte("\n"))) {
			t.Fatalf("committed %s drifted from generator output; regenerate with sofa-spec-gen", item.name)
		}
	}
	if states, ok := stageProofMatchesLock(root, issue165ModelName, tla, cfg); ok {
		assertIssue165StateBudget(t, states)
		t.Logf("%s: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", issue165ModelName, tlcrunner.LockRelPath, states)
		return
	}
	requireStage13Prereqs(t)
	result := runStage13TLC(t, root, issue165ModelName, tla, cfg)
	if result.ExitCode != 0 || !strings.Contains(result.Stdout+result.Stderr, "No error has been found") {
		t.Fatalf("positive %s model did not pass TLC (exit %d):\n%s%s", issue165ModelName, result.ExitCode, result.Stdout, result.Stderr)
	}
	assertIssue165StateBudget(t, result.DistinctStates)
}

func assertIssue165StateBudget(t *testing.T, states int64) {
	t.Helper()
	if states <= 0 || states > issue165MaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", states, issue165MaxStates)
	}
}

// mutateIssue165Action also visits the generator's numbered action branches,
// and the post-cut action, which can appear in Next or fairness clauses
// separately from the main action.
func mutateIssue165Action(t *testing.T, tla []byte, action string, edit func(string) string) []byte {
	t.Helper()
	text := string(tla)
	headers := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(action) + `(?:_Branch[0-9]+|_Resume)? ==\n`)
	var out strings.Builder
	lastEnd := 0
	changed := false
	for _, location := range headers.FindAllStringIndex(text, -1) {
		bodyStart := location[1]
		bodyLen := strings.Index(text[bodyStart:], "\n\n")
		if bodyLen < 0 {
			t.Fatalf("generated %s has no action terminator after %s", issue165ModelName, text[location[0]:bodyStart])
		}
		bodyEnd := bodyStart + bodyLen
		body := text[bodyStart:bodyEnd]
		mutated := edit(body)
		changed = changed || mutated != body
		out.WriteString(text[lastEnd:bodyStart])
		out.WriteString(mutated)
		lastEnd = bodyEnd
	}
	if !changed {
		t.Fatalf("mutation did not change any %s action in generated %s", action, issue165ModelName)
	}
	out.WriteString(text[lastEnd:])
	return []byte(out.String())
}

// Generated actions emit separate disjuncts for each path, with the binders
// and guards before the state update. Edit that prefix using the path's update
// to identify the relevant transition.
func mutateIssue165Guards(body string, edit func(guards, update string) string) string {
	const disjunct = "\n  \\/ "
	const stateWrite = `/\ state' = `
	paths := strings.Split(body, disjunct)
	for i, path := range paths {
		guards, update, ok := strings.Cut(path, stateWrite)
		if ok {
			paths[i] = edit(guards, update) + stateWrite + update
		}
	}
	return strings.Join(paths, disjunct)
}

func issue165SingleTemporalCfg(t *testing.T, cfg []byte, property string) []byte {
	t.Helper()
	const marker = "\nPROPERTIES\n"
	before, properties, ok := strings.Cut(string(cfg), marker)
	if !ok || !strings.Contains("\n"+properties, "\n  "+property+"\n") {
		t.Fatalf("generated %s.cfg has no temporal property %s", issue165ModelName, property)
	}
	return []byte(before + marker + "  " + property + "\n")
}

func runIssue165NegativeControl(t *testing.T, root string, tla, cfg []byte, obligation string, actions ...string) {
	t.Helper()
	want := "Invariant " + obligation + " is violated"
	if strings.HasPrefix(obligation, "Live_") {
		// TLC reports a generic temporal failure. Keep the full safety section
		// and a single property to identify which liveness obligation failed.
		cfg = issue165SingleTemporalCfg(t, cfg, obligation)
		want = "Temporal properties were violated"
	}
	requireStage13Prereqs(t)
	result := runStage13TLC(t, root, issue165ModelName, tla, cfg)
	trace := assertStage13Violated(t, result, want)
	assertStage13TraceContains(t, trace, actions...)
}

// F1 (#158 QC-005) publishes success at acceptance while confirmation is still absent.
func TestFormal_Issue165ForceSucceedBeforeGitConfirmedNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	mutant := mutateIssue165Action(t, tla, "ForceSucceed", func(body string) string {
		return issue165PromotingWrite.ReplaceAllString(body, `${1}"SUCCEEDED"`)
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165BeforeGitConfirmed, "ForceSucceed")
}

// F2 (#158 QC-014) lets Reconcile dispatch w3 while a failed run has a different node promoting.
func TestFormal_Issue165ReconcileUnrelatedDispatchNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const running = `(state.run_status = "RUNNING")`
	const whilePromoting = `((state.run_status = "FAILED") /\ (\E w \in DOMAIN state.node_status : w # "w3" /\ state.node_status[w] = "PROMOTING"))`
	// Submission can queue the node before a separate worker start transition.
	dispatch := regexp.MustCompile(`!\.node_status = \[state\.node_status EXCEPT !\[("w3"|[A-Za-z_][A-Za-z0-9_]*)\] = "(?:QUEUED_SLOT|RUNNING)"\]`)
	mutant := mutateIssue165Action(t, tla, "Reconcile", func(body string) string {
		return mutateIssue165Guards(body, func(guards, update string) string {
			match := dispatch.FindStringSubmatch(update)
			if match == nil {
				return guards
			}
			exception := whilePromoting
			if key := match[1]; key != `"w3"` {
				if !strings.Contains(guards, `\E `+key+` \in `) {
					return guards
				}
				exception = `((` + key + ` = "w3") /\ ` + exception + `)`
			}
			return strings.ReplaceAll(guards, running, `(`+running+` \/ `+exception+`)`)
		})
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165SiblingDispatch, "ForceSucceed", "Reconcile")
}

// F3 (#158 QC-009) lets ForceSucceed commit after global pause takes effect.
func TestFormal_Issue165ForceSucceedUnderGlobalPauseNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	pausePredicate := regexp.MustCompile(`~\(state\.global_paused\)|\(state\.global_paused = FALSE\)`)
	mutant := mutateIssue165Action(t, tla, "ForceSucceed", func(body string) string {
		return mutateIssue165Guards(body, func(guards, update string) string {
			// The late guard covers both Git acceptance and immediate run revival.
			if !issue165PromotingWrite.MatchString(update) && !strings.Contains(update, `!.run_status = "RUNNING"`) {
				return guards
			}
			return pausePredicate.ReplaceAllString(guards, "TRUE")
		})
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165PausedRevival, "GlobalPause", "ForceSucceed")
}

// F4 (#158 QC-008) preserves the prior force acceptance when Rerun advances the generation.
func TestFormal_Issue165RerunRetainsForceAcceptedNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	clear := regexp.MustCompile(`!\.force_accepted = (?:\[state\.force_accepted EXCEPT !\[[^\]\n]+\] = )?FALSE`)
	cascade := regexp.MustCompile(`!\.force_accepted = \[([A-Za-z_][A-Za-z0-9_]*) \\in [A-Za-z_][A-Za-z0-9_]* \|-> IF [^\n]+? ELSE state\.force_accepted\[[A-Za-z_][A-Za-z0-9_]*\]\]`)
	mutant := mutateIssue165Action(t, tla, "Rerun", func(body string) string {
		body = clear.ReplaceAllStringFunc(body, func(write string) string {
			if strings.Contains(write, " EXCEPT ") {
				return strings.TrimSuffix(write, "FALSE") + "@"
			}
			return "!.force_accepted = state.force_accepted"
		})
		return cascade.ReplaceAllStringFunc(body, func(write string) string {
			key := cascade.FindStringSubmatch(write)[1]
			// Keep the cascade's conditions and use the prior value for each clear.
			return strings.ReplaceAll(write, " THEN FALSE ELSE ", " THEN state.force_accepted["+key+"] ELSE ")
		})
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165ClearedAcceptance, "ForceSucceed", "Rerun")
}

// F5 (#157) strands the accepted resume in QUEUED_SLOT before dispatch.
func TestFormal_Issue165ResumeFailedSkipsPendingNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	pending := regexp.MustCompile(`(!\.node_status = (?:\[state\.node_status EXCEPT !\[[^\]\n]+\] = )?)"PENDING"`)
	mutant := mutateIssue165Action(t, tla, "ResumeFailed", func(body string) string {
		return pending.ReplaceAllString(body, `${1}"QUEUED_SLOT"`)
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165ResumeDispatch, "ResumeFailed", `"QUEUED_SLOT"`)
}

// F6 drops callback delivery after a promotion has been accepted.
func TestFormal_Issue165MissingGitPromotionCallbackNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	mutant := mutateIssue165Action(t, tla, "GitPromotionCallback", func(string) string {
		return `  /\ FALSE
  /\ UNCHANGED vars`
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165PromotionSettles, "ForceSucceed", `"PROMOTING"`)
}

// F1b (#165 QC-002) publishes success while skipping the Git attempt entirely,
// so absence of a pending operation cannot masquerade as confirmation.
func TestFormal_Issue165ForceSucceedWithoutGitAttemptNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	mutant := mutateIssue165Action(t, tla, "ForceSucceed", func(body string) string {
		body = issue165PromotingWrite.ReplaceAllString(body, `${1}"SUCCEEDED"`)
		return strings.ReplaceAll(body, `"PROMOTE_IN_FLIGHT"`, `"NONE"`)
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165BeforeGitConfirmed, "ForceSucceed")
}

// F3b (#165 QC-004) revives a paused failed run when a late Git confirmation
// arrives after Pause All committed during an in-flight promotion.
func TestFormal_Issue165PausedGitPromotionCallbackRevivesRunNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const parked = `!.parked_confirmation = TRUE`
	mutant := mutateIssue165Action(t, tla, "GitPromotionCallback", func(body string) string {
		return strings.ReplaceAll(body, parked, `!.parked_confirmation = TRUE, !.run_status = "RUNNING"`)
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165PausedRevival, "GlobalPause", "ForceSucceed", "GitPromotionCallback")
}

// F4b (#165 QC-005) omits the downstream w2 generation reset on Rerun(w1).
func TestFormal_Issue165RerunOmitsDownstreamCascadeNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const cascade = `((req_node = "w1") /\ (k = "w2"))`
	mutant := mutateIssue165Action(t, tla, "Rerun", func(body string) string {
		return strings.ReplaceAll(body, cascade, "FALSE")
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165DownstreamFresh, "ForceSucceed", "Rerun")
}

// F7 (#165 QC-001) changes node status without recording the sticky dispatch
// witness, so a status change alone cannot discharge the resume obligation.
func TestFormal_Issue165ResumeStatusChangeWithoutDispatchNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	mutant := mutateIssue165Action(t, tla, "Reconcile", func(body string) string {
		return strings.ReplaceAll(body, `"DISPATCHED"`, `"PENDING"`)
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165ResumeDispatch, "ResumeFailed", "Reconcile")
}

// F7b (#165 QC-001) requires one ordered history witness: accept w1 gen 1,
// fail w3 while w1 is still PENDING, confirm w3's force promotion to restore
// RUNNING, then dispatch that same w1 gen 1.
func TestFormal_Issue165SiblingFailureResumeDispatchReachable(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	extended, cfgBytes := issue165OrderedReachabilityModel(t, tla, cfg)
	runIssue165NegativeControl(t, root, extended, cfgBytes, issue165OrderedInvariant,
		"NodeFail", "ResumeFailed", "ForceSucceed", "GitPromotionCallback", "Reconcile")
}

// F7c (#165 QC-001) blocks w3 from failing while w1's resume is PENDING and
// proves the ordered witness is no longer reachable.
func TestFormal_Issue165OrderedWitnessRequiresSiblingFailureNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const running = `(state.node_status[req_node] = "RUNNING")`
	mutant := mutateIssue165Action(t, tla, "NodeFail", func(body string) string {
		return strings.ReplaceAll(body, running,
			running+` /\ ~((req_node = "w3") /\ (state.resume_state["w1"] = "PENDING"))`)
	})
	extended, cfgBytes := issue165OrderedReachabilityModel(t, mutant, cfg)
	requireStage13Prereqs(t)
	result := runStage13TLC(t, root, issue165ModelName, extended, cfgBytes)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 || !strings.Contains(combined, "No error has been found") {
		t.Fatalf("mutant unexpectedly reached ordered witness (exit %d):\n%s", result.ExitCode, combined)
	}
}

// F2c (#165 QC-003) lets the resumed-sibling branch dispatch w3 into RUNNING
// while the run is FAILED and a different node is PROMOTING.
func TestFormal_Issue165ResumedSiblingDispatchDuringFailureNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const running = `(state.run_status = "RUNNING")`
	const whilePromoting = `((state.run_status = "FAILED") /\ (\E w \in DOMAIN state.node_status : state.node_status[w] = "PROMOTING"))`
	mutant := mutateIssue165Action(t, tla, "Reconcile", func(body string) string {
		return mutateIssue165Guards(body, func(guards, update string) string {
			if !strings.Contains(update, `"DISPATCHED"`) {
				return guards
			}
			return strings.ReplaceAll(guards, running, `(`+running+` \/ `+whilePromoting+`)`)
		})
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165SiblingDispatch, "ResumeFailed", "ForceSucceed", "Reconcile")
}

// F4c (#165 QC-005) preserves w2's old generation on the Rerun(w1) cascade
// even while its status and force acceptance are correctly reset.
func TestFormal_Issue165RerunPreservesDownstreamGenerationNegativeControl(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const cascadeGen = `IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN ClampMaxNodeGen((state.node_gen[k] + 1)) ELSE state.node_gen[k]`
	const ownOnly = `IF (k = req_node) THEN ClampMaxNodeGen((state.node_gen[k] + 1)) ELSE state.node_gen[k]`
	mutant := mutateIssue165Action(t, tla, "Rerun", func(body string) string {
		return strings.ReplaceAll(body, cascadeGen, ownOnly)
	})
	runIssue165NegativeControl(t, root, mutant, cfg, issue165CancelledSuperseded, "ForceSucceed", "ResumeFailed", "Rerun")
}

// F2b (#165 QC-003) proves the failed run with an active sibling and an
// in-flight force promotion is reachable, rather than excluded by a guard.
func TestFormal_Issue165SiblingActiveForceAcceptanceReachable(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	const reach = `  /\ state.run_status = "FAILED"
  /\ state.node_status["w1"] = "PROMOTING"
  /\ state.node_status["w3"] = "RUNNING"`
	runIssue165ReachabilityControl(t, root, tla, cfg,
		"Reach165_SiblingActiveWithPromotion", reach,
		"Inv165_SiblingActivePromotionNegation",
		"NodeFail", "ForceSucceed")
}

// runIssue165ReachabilityControl appends a reachability predicate and its
// negation invariant to the generated module and asserts TLC refutes the
// negation with a trace containing the expected actions.
func runIssue165ReachabilityControl(t *testing.T, root string, tla, cfg []byte, reachName, reachBody, invariant string, actions ...string) {
	t.Helper()
	extended, cfgBytes := extendIssue165Reachability(t, tla, cfg, reachName, reachBody, invariant)
	runIssue165NegativeControl(t, root, extended, cfgBytes, invariant, actions...)
}

func extendIssue165Reachability(t *testing.T, tla, cfg []byte, reachName, reachBody, invariant string) ([]byte, []byte) {
	t.Helper()
	moduleEnd := bytes.LastIndex(tla, []byte("\n===="))
	if moduleEnd < 0 {
		t.Fatalf("generated %s has no module terminator", issue165ModelName)
	}
	extended := make([]byte, 0, len(tla)+len(reachName)+len(reachBody)+len(invariant)+64)
	extended = append(extended, tla[:moduleEnd]...)
	extended = append(extended, []byte("\n\n"+reachName+" ==\n"+reachBody+"\n"+invariant+" == ~"+reachName)...)
	extended = append(extended, tla[moduleEnd:]...)

	cfgText := string(cfg)
	if idx := strings.Index(cfgText, "\nPROPERTIES\n"); idx >= 0 {
		cfgText = cfgText[:idx]
	}
	const invariants = "INVARIANTS\n"
	if !strings.Contains(cfgText, invariants) {
		t.Fatalf("generated %s.cfg has no invariants section", issue165ModelName)
	}
	cfgText = strings.Replace(cfgText, invariants, invariants+"  "+invariant+"\n", 1)
	return extended, []byte(cfgText)
}

func issue165OrderedResumeHistory(t *testing.T, tla []byte) []byte {
	t.Helper()
	extended := replaceStage13Once(t, tla,
		"VARIABLES state, outbox, network, reminders, probes",
		"VARIABLES state, outbox, network, reminders, probes, hist")
	extended = replaceStage13Once(t, extended,
		"vars == <<state, outbox, network, reminders, probes>>",
		"vars == <<state, outbox, network, reminders, probes, hist>>")
	extended = replaceStage13Once(t, extended, "Init ==\n", "Init ==\n  /\\ hist = 0\n")
	extended = replaceStage13Once(t, extended, "Kick ==\n", issue165OrderedHistStep+"\n\nKick ==\n")
	return wrapIssue165ActionBodies(t, extended)
}

func issue165OrderedReachabilityModel(t *testing.T, tla, cfg []byte) ([]byte, []byte) {
	t.Helper()
	ordered := issue165OrderedResumeHistory(t, tla)
	return extendIssue165Reachability(t, ordered, cfg,
		issue165OrderedReach, issue165OrderedReachBody, issue165OrderedInvariant)
}

func issue165OrderedWrappedActions() map[string]bool {
	names := []string{
		"Kick", "NodeFail", "ResumeFailed", "ForceSucceed", "Rerun",
		"GlobalPause", "SystemResume", "PublishHeadOutbox", "RetryHeadOutbox",
		"SettleNetworkMsg(m)", "NormalComplete", "Diverge", "DeleteRun", "ImportArtifact",
	}
	for i := 0; i < 9; i++ {
		names = append(names, "Reconcile_Branch"+strconv.Itoa(i))
		names = append(names, "GitPromotionCallback_Branch"+strconv.Itoa(i))
	}
	wrapped := make(map[string]bool, len(names))
	for _, name := range names {
		wrapped[name] = true
	}
	return wrapped
}

func wrapIssue165ActionBodies(t *testing.T, tla []byte) []byte {
	t.Helper()
	lines := strings.SplitAfter(string(tla), "\n")
	starts := issue165TLADefinitionStarts(lines)
	if len(starts) == 0 {
		return tla
	}
	wrapped := issue165OrderedWrappedActions()
	var b strings.Builder
	b.WriteString(strings.Join(lines[:starts[0]], ""))
	for i, start := range starts {
		end := len(lines)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		writeIssue165WrappedDefinition(&b, lines, start, end, wrapped)
	}
	return []byte(b.String())
}

func issue165TLADefinitionStarts(lines []string) []int {
	starts := make([]int, 0, len(lines)/8)
	for i, line := range lines {
		if issue165TLADefinition.MatchString(line) {
			starts = append(starts, i)
		}
	}
	return starts
}

func writeIssue165WrappedDefinition(b *strings.Builder, lines []string, start, end int, wrapped map[string]bool) {
	match := issue165TLADefinition.FindStringSubmatch(lines[start])
	if match == nil || !wrapped[match[1]] {
		b.WriteString(strings.Join(lines[start:end], ""))
		return
	}
	bodyEnd := end
	for bodyEnd > start+1 && strings.TrimSpace(lines[bodyEnd-1]) == "" {
		bodyEnd--
	}
	b.WriteString(lines[start])
	b.WriteString("  (\n")
	b.WriteString(strings.Join(lines[start+1:bodyEnd], ""))
	b.WriteString("  ) /\\ HistStep\n")
	b.WriteString(strings.Join(lines[bodyEnd:end], ""))
}
