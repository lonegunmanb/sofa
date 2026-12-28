//go:build formal

package tla

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	issue184Model  = "RunPauseGitMerge"
	issue184Spec   = "contracts/actors/run_pause_git_merge_spec.go"
	issue184Pause  = "Live_PauseGitMergeNoStrandedPausing"
	issue184Stale  = "Inv_PauseGitMergeRejectsStaleCallbacks"
	issue184Resume = "Live_PauseGitMergeConsumesResumeWake"
	issue184Wake   = "Inv_PauseGitMergePreservesResumeWake"
)

func TestFormal_Issue184PauseGitMergeNegativeControls(t *testing.T) {
	t.Parallel()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tlcrunner.ResolveJarPath(root)); err != nil {
		t.Fatalf("pinned TLC jar required (run scripts/fetch-tla2tools): %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Fatalf("executable TLC runtime required: %v", err)
	}
	t.Run("mutation_fixture", func(t *testing.T) {
		checkIssue184Mutations(t, root, []byte(issue184FixtureTLA), []byte(issue184FixtureCFG))
	})
	t.Run("generated_contract", func(t *testing.T) {
		source := filepath.Join(root, filepath.FromSlash(issue184Spec))
		if _, err := os.Stat(source); os.IsNotExist(err) {
			// PENDING_IMPL: run these verified mutations on the generated Issue #184 contract.
			t.Skip("pending implementation in next worker")
		} else if err != nil {
			t.Fatal(err)
		}
		model, cfg := renderIssue184Model(t, source)
		checkIssue184Mutations(t, root, model, cfg)
	})
}

func checkIssue184Mutations(t *testing.T, root string, model, cfg []byte) {
	t.Helper()
	assertIssue184Obligations(t, model, cfg)
	baseline := runStage13TLC(t, root, issue184Model, model, cfg)
	if baseline.ExitCode != 0 || baseline.DistinctStates <= 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("original model did not pass TLC (exit %d):\n%s%s", baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	for _, tc := range issue184Scenarios() {
		t.Run(tc.name, func(t *testing.T) { checkIssue184Scenario(t, root, model, tc) })
	}
	t.Run("stranded_pausing", func(t *testing.T) {
		mutant := issue184Mutate(t, model, "ReconcilePause", `(state.run_status = "PAUSING")`,
			`((state.run_status = "PAUSING") /\ state.git_pending = 0)`, 1)
		result := runStage13TLC(t, root, issue184Model, mutant, cfg)
		trace := assertStage13Violated(t, result, "Temporal properties were violated")
		assertIssue184TraceOrder(t, trace, []string{"StartWork", "PauseRun", "NodeHandIn"})
		if !strings.Contains(trace, "Stuttering") && !strings.Contains(trace, "Back to state") {
			t.Fatalf("missing infinite PAUSING suffix:\n%s", trace)
		}
	})
	t.Run("dropped_outbox_wake", func(t *testing.T) {
		mutant := issue184Mutate(t, model, "AckOutbox", `!.outbox_delivered = FALSE`,
			`!.outbox_delivered = FALSE, !.resume_wake = FALSE`, 1)
		result := runStage13TLC(t, root, issue184Model, mutant, cfg)
		trace := assertStage13Violated(t, result, "Invariant "+issue184Wake+" is violated")
		assertIssue184TraceOrder(t, trace, []string{"StartMerge", "MergeFinish", "MergeResult", "ReconcilePause", "AckOutbox"})
	})
}

type issue184Scenario struct {
	name    string
	actions []string
	checks  map[int]string // state after the numbered action (one-based)
	mutate  func(*testing.T, []byte) []byte
}

func issue184Scenarios() []issue184Scenario {
	git := []string{"StartWork", "PauseRun", "QueueResume", "NodeHandIn", "ReconcilePause", "ConsumeResumeWake"}
	const heldGitIdentity = `state.git_epoch = state.captured_git_epoch /\ state.generation = state.captured_git_generation`
	return []issue184Scenario{
		{
			name: "git_pause_fence_at_resume_commit", actions: append(append([]string(nil), git...), "OnGitTaskResult"),
			checks: map[int]string{
				4: `state.git_delivery = 1 /\ state.git_pending = 1 /\ ~state.node_active`,
				6: `state.run_status = "RUNNING" /\ state.git_delivery = 1 /\ state.git_pending = 0 /\ ` + heldGitIdentity,
				7: `state.git_ignored /\ state.git_delivery = 0 /\ state.git_pending = 0 /\ state.git_published = 0 /\ ` + heldGitIdentity,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				// Keep the callback guard intact. Only pause settlement loses its revocation.
				return issue184Mutate(t, model, "ReconcilePause", `!.git_pending = 0`, `!.git_pending = state.git_pending`, 1)
			},
		},
		{
			name: "stale_git_preserves_fresh_owner", actions: append(append([]string(nil), git...), "PlanFreshGit", "OnGitTaskResult"),
			checks: map[int]string{
				7: `state.git_pending = 2 /\ state.git_delivery = 1 /\ ` + heldGitIdentity,
				8: `state.git_ignored /\ state.git_delivery = 0 /\ state.git_pending = 2 /\ state.git_published = 0 /\ ` + heldGitIdentity,
			},
		},
		{
			name:    "queued_merge_blocks_pause_until_intake",
			actions: []string{"StartWork", "StartMerge", "PauseRun", "QueueResume", "MergeFinish", "NodeHandIn", "MergeResult", "ReconcilePause", "ConsumeResumeWake", "AckOutbox"},
			checks: map[int]string{
				6: `state.run_status = "PAUSING" /\ state.resume_queued /\ ~state.resume_wake /\ ~state.node_active` +
					` /\ state.merge_active /\ state.outbox_pending /\ ~state.outbox_delivered /\ ~(ENABLED ReconcilePause)`,
				7: `~state.merge_active /\ state.outbox_pending /\ state.outbox_delivered /\ state.merge_applied`,
				8: `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake`,
				9: `state.run_status = "RUNNING" /\ ~state.resume_queued /\ ~state.resume_wake /\ state.ticket_epoch = state.merge_epoch`,
			},
		},
		{
			name:    "stale_merge_after_host_reset_and_resume",
			actions: []string{"StartWork", "StartMerge", "MergeFinish", "ResetMergeHost", "PauseRun", "QueueResume", "NodeHandIn", "ReconcilePause", "ConsumeResumeWake", "MergeResult", "AckOutbox"},
			checks: map[int]string{
				4:  `state.merge_epoch > state.ticket_epoch /\ ~state.merge_active /\ state.outbox_pending /\ ~state.outbox_delivered`,
				9:  `state.run_status = "RUNNING" /\ state.merge_epoch > state.ticket_epoch /\ state.outbox_pending /\ ~state.outbox_delivered`,
				10: `state.outbox_pending /\ state.outbox_delivered /\ ~state.merge_applied /\ ~state.merge_active`,
				11: `~state.outbox_pending /\ ~state.outbox_delivered /\ ~state.merge_applied /\ ~state.merge_active`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "MergeResult", `(state.ticket_epoch = state.merge_epoch)`, "TRUE", 2)
			},
		},
	}
}

func issue184Mutate(t *testing.T, model []byte, action, old, replacement string, want int) []byte {
	t.Helper()
	return mutateIssue165Action(t, model, action, func(body string) string {
		if got := strings.Count(body, old); got != want {
			t.Fatalf("%s: found %d copies of %q, want %d", action, got, old, want)
		}
		return strings.ReplaceAll(body, old, replacement)
	})
}

// Compose a test driver with the actual actions. An intentional reachability
// violation distinguishes a completed baseline schedule from an unreachable one.
func issue184Schedule(t *testing.T, model []byte, tc issue184Scenario) []byte {
	t.Helper()
	var operators strings.Builder
	operators.WriteString("VARIABLE step\nScenarioInit == Init /\\ step = 0\n\n")
	for i, action := range tc.actions {
		fmt.Fprintf(&operators, "Scheduled%d%s == step = %d /\\ %s /\\ step' = %d\n", i+1, action, i, action, i+1)
	}
	operators.WriteString("\nScenarioNext ==\n")
	for i, action := range tc.actions {
		fmt.Fprintf(&operators, "  \\/ Scheduled%d%s\n", i+1, action)
	}
	operators.WriteString("\nScenarioChecks ==\n")
	for i := range tc.actions {
		if check := tc.checks[i+1]; check != "" {
			fmt.Fprintf(&operators, "  /\\ step = %d => (%s)\n", i+1, check)
		}
	}
	fmt.Fprintf(&operators, "\nScenarioNotReached == ~(step = %d /\\ ScenarioChecks)\n", len(tc.actions))
	return appendStage13Operator(t, model, operators.String())
}

func checkIssue184Scenario(t *testing.T, root string, model []byte, tc issue184Scenario) {
	t.Helper()
	cfg := "INIT ScenarioInit\nNEXT ScenarioNext\nCHECK_DEADLOCK FALSE\nINVARIANTS\n  " + issue184Stale + "\n  " + issue184Wake + "\n"
	baselineCfg := []byte(cfg + "  ScenarioChecks\n  ScenarioNotReached\n")
	baseline := runStage13TLC(t, root, issue184Model, issue184Schedule(t, model, tc), baselineCfg)
	trace := assertStage13Violated(t, baseline, "Invariant ScenarioNotReached is violated")
	assertIssue184TraceOrder(t, trace, issue184ScheduledActions(tc.actions))
	if tc.mutate == nil {
		return
	}
	mutant := issue184Schedule(t, tc.mutate(t, model), tc)
	result := runStage13TLC(t, root, issue184Model, mutant, []byte(cfg))
	trace = assertStage13Violated(t, result, "Invariant "+issue184Stale+" is violated")
	failedAt := tc.actions
	if tc.actions[len(tc.actions)-1] == "AckOutbox" {
		failedAt = tc.actions[:len(tc.actions)-1] // The invalid write is at intake, before ack.
	}
	assertIssue184TraceOrder(t, trace, issue184ScheduledActions(failedAt))
}

func issue184ScheduledActions(actions []string) []string {
	names := make([]string, 0, len(actions))
	for i, action := range actions {
		names = append(names, fmt.Sprintf("Scheduled%d%s", i+1, action))
	}
	return names
}

func renderIssue184Model(t *testing.T, source string) ([]byte, []byte) {
	t.Helper()
	ir, issues, err := specgen.Check(source)
	if err != nil || len(issues) != 0 {
		t.Fatalf("specgen.Check(%s): %v, %v", issue184Spec, err, issues)
	}
	if ir.Name != issue184Model {
		t.Fatalf("model name = %q, want %q", ir.Name, issue184Model)
	}
	model, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatal(err)
	}
	return model, cfg
}

func assertIssue184Obligations(t *testing.T, model, cfg []byte) {
	t.Helper()
	for _, property := range []string{issue184Pause, issue184Stale, issue184Wake, issue184Resume} {
		if !strings.Contains(string(model), "\n"+property+" ==") || !strings.Contains(string(cfg), "\n  "+property+"\n") {
			t.Fatalf("%s must be defined and enabled", property)
		}
	}
	for _, action := range []string{"ReconcilePause", "ConsumeResumeWake"} {
		if !strings.Contains(string(model), "WF_vars("+action+")") {
			t.Fatalf("%s must be weakly fair", action)
		}
	}
}

func assertIssue184TraceOrder(t *testing.T, trace string, actions []string) {
	t.Helper()
	remaining := trace
	for _, action := range actions {
		_, rest, ok := strings.Cut(remaining, ": <"+action)
		if !ok {
			t.Fatalf("counterexample lacks ordered transition %s:\n%s", action, trace)
		}
		remaining = rest
	}
}

// The fixture covers one cooperative pause. Both senders can retain an old
// delivery independently of the RunActor ownership that authorizes a write.
const issue184FixtureTLA = `---- MODULE RunPauseGitMerge ----
EXTENDS Naturals
VARIABLE state
vars == <<state>>

Init ==
  state = [run_status |-> "RUNNING", resumed |-> FALSE, node_active |-> FALSE,
           git_epoch |-> 1, generation |-> 1, git_pending |-> 0, git_delivery |-> 0,
           captured_git_epoch |-> 0, captured_git_generation |-> 0,
           git_ignored |-> FALSE, git_published |-> 0, late_git_write |-> FALSE,
           merge_epoch |-> 1, merge_active |-> FALSE, ticket_epoch |-> 0,
           merge_applied |-> FALSE, applied_merge_epoch |-> 0,
           resume_queued |-> FALSE, resume_wake |-> FALSE,
           outbox_pending |-> FALSE, outbox_delivered |-> FALSE]

StartWork ==
  /\ state.run_status = "RUNNING" /\ ~state.resumed /\ ~state.node_active
  /\ state' = [state EXCEPT !.node_active = TRUE, !.git_pending = 1, !.git_delivery = 1,
                            !.captured_git_epoch = state.git_epoch, !.captured_git_generation = state.generation]

StartMerge ==
  /\ state.run_status = "RUNNING" /\ ~state.resumed /\ state.ticket_epoch = 0
  /\ state' = [state EXCEPT !.merge_active = TRUE, !.ticket_epoch = state.merge_epoch]

PauseRun ==
  /\ state.run_status = "RUNNING" /\ ~state.resumed /\ state.node_active
  /\ state' = [state EXCEPT !.run_status = "PAUSING"]

NodeHandIn ==
  /\ state.run_status = "PAUSING" /\ state.node_active
  /\ state' = [state EXCEPT !.node_active = FALSE]

QueueResume ==
  /\ state.run_status = "PAUSING" /\ ~state.resume_queued
  /\ state' = [state EXCEPT !.resume_queued = TRUE]

ReconcilePause ==
  /\ (state.run_status = "PAUSING")
  /\ ~(state.node_active \/ state.merge_active)
  /\ state' = [state EXCEPT !.run_status = "PAUSED", !.resume_wake = state.resume_queued,
                            !.git_pending = 0]

ConsumeResumeWake ==
  /\ state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake
  /\ state' = [state EXCEPT !.run_status = "RUNNING", !.resumed = TRUE,
                            !.resume_queued = FALSE, !.resume_wake = FALSE]

PlanFreshGit ==
  /\ state.resumed /\ state.git_pending = 0 /\ state.git_published = 0
  /\ state' = [state EXCEPT !.git_pending = 2]

OwnsGitDelivery ==
  /\ state.run_status # "PAUSED"
  /\ state.git_pending = state.git_delivery
  /\ state.captured_git_epoch = state.git_epoch
  /\ state.captured_git_generation = state.generation

OnGitTaskResult ==
  /\ state.git_delivery # 0
  /\ \/ /\ OwnsGitDelivery
        /\ state' = [state EXCEPT !.git_delivery = 0, !.git_pending = 0,
                                  !.git_published = state.git_delivery, !.late_git_write = state.resumed]
     \/ /\ ~OwnsGitDelivery
        /\ state' = [state EXCEPT !.git_delivery = 0, !.git_ignored = TRUE]

MergeFinish ==
  /\ state.merge_active /\ ~state.outbox_pending
  /\ state' = [state EXCEPT !.outbox_pending = TRUE]

ResetMergeHost ==
  /\ state.run_status = "RUNNING" /\ state.merge_active
  /\ state.outbox_pending /\ ~state.outbox_delivered
  /\ state' = [state EXCEPT !.merge_active = FALSE, !.merge_epoch = 2]

MergeResult ==
  /\ state.outbox_pending /\ ~state.outbox_delivered
  /\ \/ /\ (state.ticket_epoch = state.merge_epoch)
        /\ state' = [state EXCEPT !.outbox_delivered = TRUE, !.merge_active = FALSE, !.merge_applied = TRUE,
                                  !.applied_merge_epoch = state.ticket_epoch]
     \/ /\ ~(state.ticket_epoch = state.merge_epoch)
        /\ state' = [state EXCEPT !.outbox_delivered = TRUE]

AckOutbox ==
  /\ state.outbox_pending /\ state.outbox_delivered
  /\ state' = [state EXCEPT !.outbox_pending = FALSE, !.outbox_delivered = FALSE]

Next == StartWork \/ StartMerge \/ PauseRun \/ NodeHandIn \/ QueueResume \/ ReconcilePause
        \/ ConsumeResumeWake \/ PlanFreshGit \/ OnGitTaskResult \/ MergeFinish \/ ResetMergeHost \/ MergeResult \/ AckOutbox

Spec == Init /\ [][Next]_vars /\ WF_vars(ReconcilePause) /\ WF_vars(ConsumeResumeWake)

Inv_PauseGitMergeRejectsStaleCallbacks ==
  /\ state.late_git_write => state.git_published # 1
  /\ state.merge_applied => state.applied_merge_epoch = state.merge_epoch

Inv_PauseGitMergePreservesResumeWake ==
  (state.run_status = "PAUSED" /\ state.resume_queued) => state.resume_wake

Live_PauseGitMergeNoStrandedPausing ==
  [](([](state.run_status = "PAUSING" /\ ~state.node_active /\ ~state.merge_active))
     => <>(state.run_status # "PAUSING"))

Live_PauseGitMergeConsumesResumeWake ==
  (state.run_status = "PAUSED" /\ state.resume_queued) ~> state.resumed
====
`

const issue184FixtureCFG = `SPECIFICATION Spec
CHECK_DEADLOCK FALSE
INVARIANTS
  Inv_PauseGitMergeRejectsStaleCallbacks
  Inv_PauseGitMergePreservesResumeWake
PROPERTIES
  Live_PauseGitMergeNoStrandedPausing
  Live_PauseGitMergeConsumesResumeWake
`
