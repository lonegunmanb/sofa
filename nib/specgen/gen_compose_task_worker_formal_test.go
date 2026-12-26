//go:build formal

package specgen_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

const taskWorkerFormalStateBudget = 200000

func renderTaskWorkerFormalModel(t *testing.T) ([]byte, []byte) {
	t.Helper()
	unit := parseFixtureCompose(t, taskWorkerFixtureDir, taskWorkerCompose)
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("specgen.GenerateCompose(task_worker): %v", err)
	}
	return tla, cfg
}

func TestFormalTaskWorkerCluster_Positive(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderTaskWorkerFormalModel(t)
	if states, ok := specgenProofMatchesLock(root, "TaskWorkerCluster", tla, cfg); ok {
		if states > taskWorkerFormalStateBudget {
			t.Fatalf("TaskWorkerCluster explored %d distinct states, exceeding the %d Stage 15 budget",
				states, taskWorkerFormalStateBudget)
		}
		t.Logf("TaskWorkerCluster: SKIP redundant TLC (matched proofs.lock.json, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", states)
		return
	}
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", tla, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the TaskWorkerCluster model with exit code %d:\n%s", result.ExitCode, combined)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any TaskWorkerCluster state:\n%s", combined)
	}
	if result.DistinctStates > taskWorkerFormalStateBudget {
		t.Fatalf("TaskWorkerCluster explored %d distinct states, exceeding the %d Stage 15 budget",
			result.DistinctStates, taskWorkerFormalStateBudget)
	}
	if strings.Contains(combined, "violated") {
		t.Fatalf("TLC reported a TaskWorkerCluster violation:\n%s", combined)
	}
}

func TestFormalTaskWorkerCluster_LaunchingControlFirstRaceReachable(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, _ := renderTaskWorkerFormalModel(t)
	const sharedState = `
        /\ task_status = %TASK_STATUS%
        /\ terminal_status = %TERMINAL_STATUS%
        /\ active_attempt = NONE
        /\ bound_process = NONE
        /\ pending_releases = {"a1"}
        /\ post_release = %POST_RELEASE%
        /\ graceful_pause_pending = FALSE
        /\ exec_count["a1"] = 0
        /\ worker_active = {}
        /\ worker_completed = {}
        /\ StartTaskPkt("a1", "p1") \in rpc_inflight
        /\ PauseTaskPkt("a1", "p1") \in rpc_inflight
        /\ AbortTaskPkt("a1", "p1") \in rpc_inflight`
	for _, tc := range []struct {
		name          string
		invariantName string
		taskStatus    string
		terminal      string
		postRelease   string
		action        string
	}{
		{
			name:          "cancel",
			invariantName: "TaskWorkerWitness_CancelFromLaunching",
			taskStatus:    `"CANCELED"`,
			terminal:      `"CANCELED"`,
			postRelease:   `"none"`,
			action:        "CancelBindCommit",
		},
		{
			name:          "immediate_pause",
			invariantName: "TaskWorkerWitness_ImmediatePauseFromLaunching",
			taskStatus:    `"PAUSING"`,
			terminal:      `"none"`,
			postRelease:   `"pause"`,
			action:        "TaskRequestPauseImmediate",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.NewReplacer(
				"%TASK_STATUS%", tc.taskStatus,
				"%TERMINAL_STATUS%", tc.terminal,
				"%POST_RELEASE%", tc.postRelease,
			).Replace(sharedState)
			module := injectTaskWorkerInvariant(t, string(tla), tc.invariantName, body)
			cfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\n  " + tc.invariantName + "\n")
			result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", module, cfg)
			combined := result.Stdout + result.Stderr
			if result.ExitCode == 0 {
				t.Fatalf("TLC did not reach the LAUNCHING control-first %s witness:\n%s", tc.name, combined)
			}
			if !strings.Contains(combined, "Invariant "+tc.invariantName+" is violated") {
				t.Fatalf("TLC did not report %s as the witness violation:\n%s", tc.invariantName, combined)
			}
			for _, action := range []string{"TaskBindAndDispatch", "ControllerRequestGracefulPause", tc.action} {
				if !strings.Contains(combined, action) {
					t.Fatalf("witness trace for %s is missing action %s:\n%s", tc.name, action, combined)
				}
			}
		})
	}
}

func injectTaskWorkerInvariant(t *testing.T, module, name, body string) []byte {
	t.Helper()
	const moduleEnd = "\n===="
	index := strings.LastIndex(module, moduleEnd)
	if index < 0 {
		t.Fatalf("rendered TaskWorkerCluster module has no closing ==== marker")
	}
	return []byte(module[:index] + "\n" + name + " ==\n    ~(TRUE" + body + ")\n" + module[index:])
}

func TestFormalTaskWorkerCluster_CompletedDedupNegativeControl(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderTaskWorkerFormalModel(t)
	const completedGuard = `/\ [attempt |-> a, proc |-> p] \notin worker_completed`
	if got := strings.Count(string(tla), completedGuard); got != 1 {
		t.Fatalf("expected exactly one completed-dedup guard %q, found %d", completedGuard, got)
	}
	mutant := []byte(strings.Replace(string(tla), completedGuard, `/\ TRUE`, 1))
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", mutant, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted a TaskWorkerCluster without the completed-dedup guard:\n%s", combined)
	}
	if !strings.Contains(combined, "Invariant ClusterInv_AtMostOneLiveAttempt is violated") {
		t.Fatalf("TLC did not report ClusterInv_AtMostOneLiveAttempt as the violated invariant:\n%s", combined)
	}
	if strings.Count(combined, "WorkerAcceptStartTask") < 2 {
		t.Fatalf("TLC trace did not exercise a second WorkerAcceptStartTask replay:\n%s", combined)
	}
	if !strings.Contains(combined, "NetworkDuplicateStartTask") {
		t.Fatalf("TLC trace did not replay StartTask through NetworkDuplicateStartTask:\n%s", combined)
	}
}

func TestFormalTaskWorkerCluster_DrainingMigrationNegativeControl(t *testing.T) {
	tla, cfg := renderTaskWorkerFormalModel(t)
	root := requireSpecgenFormalPrereqs(t)
	// Run the fixture's existing production model before gating the extension so this test
	// still proves that parsing, code generation, and TLC wiring are valid today.
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", tla, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 || result.DistinctStates == 0 {
		t.Fatalf("baseline TaskWorkerCluster trigger failed (exit=%d):\n%s", result.ExitCode, combined)
	}
	if !strings.Contains(string(tla), "worker_draining") {
		t.Fatalf("TaskWorkerCluster model is missing worker_draining support")
	}
	const stage16Budget = 200000
	if result.DistinctStates < 1 || result.DistinctStates > stage16Budget {
		t.Fatalf("Stage 16 TaskWorkerCluster explored %d states; want 1..%d", result.DistinctStates, stage16Budget)
	}
	t.Run("busy_drain_checkpoint_pause_release", func(t *testing.T) {
		testTaskWorkerDrainWitness(t, root, string(tla))
	})
	t.Run("reserved_start_before_execution_settles", func(t *testing.T) {
		testTaskWorkerReservedStartWitness(t, root, string(tla))
	})
	t.Run("in_flight_start_after_drain_entry", func(t *testing.T) {
		testTaskWorkerDrainMutant(t, root, string(tla), cfg)
	})
}

// QC-004 regression: the cancel-vs-completion interleaving must stay reachable
// through the unmodified production actions while completion is still in flight.
func TestFormalTaskWorkerCluster_CancelWithCompletionInFlightReachable(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, _ := renderTaskWorkerFormalModel(t)
	const witness = "Stage16CancelWithCompletionInFlight"
	end := strings.LastIndex(string(tla), "====")
	if end < 0 {
		t.Fatal("missing TaskWorkerCluster module terminator")
	}
	module := injectTaskWorkerInvariant(t,
		string(tla)[:end]+taskWorkerCancelCompletionWitnessSchedule+string(tla)[end:], witness, `
        /\ stage16CancelStep = 9
        /\ task_status = "CANCELED"
        /\ terminal_status = "CANCELED"
        /\ CompleteTaskPkt("a1") \in rpc_inflight`)
	cfg := []byte("SPECIFICATION Stage16CancelSpec\nINVARIANTS\n  TypeOK\n  " + witness + "\nCHECK_DEADLOCK FALSE\n")
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", module, cfg)
	trace := taskWorkerDrainTrace(t, result.ExitCode, result.Stdout+result.Stderr, witness)
	for _, want := range []string{`task_status = "CANCELED"`, `terminal_status = "CANCELED"`, `op |-> "CompleteTask"`} {
		if !strings.Contains(trace, want) {
			t.Fatalf("cancel-vs-completion witness trace is missing %q:\n%s", want, trace)
		}
	}
}

const taskWorkerCancelCompletionWitnessSchedule = `
VARIABLE stage16CancelStep
Stage16CancelInit == Init /\ stage16CancelStep = 0
Stage16CancelNext ==
    \/ /\ stage16CancelStep = 0 /\ TaskBindAndDispatch("p1") /\ stage16CancelStep' = 1
    \/ /\ stage16CancelStep = 1 /\ WorkerAcceptStartTask("a1", "p1") /\ stage16CancelStep' = 2
    \/ /\ stage16CancelStep = 2 /\ WorkerEmitStartExecution("a1", "p1") /\ stage16CancelStep' = 3
    \/ /\ stage16CancelStep = 3 /\ TaskHandleStartExecution("a1") /\ stage16CancelStep' = 4
    \/ /\ stage16CancelStep = 4 /\ ControllerRequestGracefulPause /\ stage16CancelStep' = 5
    \/ /\ stage16CancelStep = 5 /\ WorkerEmitComplete("a1", "p1") /\ stage16CancelStep' = 6
    \/ /\ stage16CancelStep = 6 /\ TaskRequestPauseImmediate /\ stage16CancelStep' = 7
    \/ /\ stage16CancelStep = 7 /\ CancelStart /\ stage16CancelStep' = 8
    \/ /\ stage16CancelStep = 8 /\ CancelBindCommit /\ stage16CancelStep' = 9
Stage16CancelSpec == Stage16CancelInit /\ [][Stage16CancelNext]_<<vars, stage16CancelStep>>
`

// QC-005 regression: drain entry after a pre-execution reservation must retain
// that slot and allow it to settle to zero active reservations.
const taskWorkerReservedStartWitnessSchedule = `
VARIABLE stage16ReserveStep
Stage16ReserveInit == Init /\ stage16ReserveStep = 0
Stage16ReserveNext ==
    \/ /\ stage16ReserveStep = 0 /\ TaskBindAndDispatch("p1") /\ stage16ReserveStep' = 1
    \/ /\ stage16ReserveStep = 1 /\ WorkerAcceptStartTask("a1", "p1") /\ stage16ReserveStep' = 2
    \/ /\ stage16ReserveStep = 2 /\ WorkerBeginShutdown
       /\ worker_draining'
       /\ drain_entry_reservation' = [attempt |-> "a1", proc |-> "p1"]
       /\ Cardinality(worker_active') = 1
       /\ stage16ReserveStep' = 3
    \/ /\ stage16ReserveStep = 3 /\ WorkerEmitStartExecution("a1", "p1") /\ stage16ReserveStep' = 4
    \/ /\ stage16ReserveStep = 4 /\ TaskHandleStartExecution("a1") /\ stage16ReserveStep' = 5
    \/ /\ stage16ReserveStep = 5 /\ WorkerEmitComplete("a1", "p1") /\ stage16ReserveStep' = 6
    \/ /\ stage16ReserveStep = 6 /\ TaskHandleComplete("a1") /\ stage16ReserveStep' = 7
    \/ /\ stage16ReserveStep = 7 /\ TaskConfirmRelease("a1") /\ stage16ReserveStep' = 8
Stage16ReserveSpec == Stage16ReserveInit /\ [][Stage16ReserveNext]_<<vars, stage16ReserveStep>>
`

func testTaskWorkerReservedStartWitness(t *testing.T, root, model string) {
	t.Helper()
	const witness = "Stage16ReservedStartDrained"
	end := strings.LastIndex(model, "====")
	if end < 0 {
		t.Fatal("missing TaskWorkerCluster module terminator")
	}
	module := injectTaskWorkerInvariant(t,
		model[:end]+taskWorkerReservedStartWitnessSchedule+model[end:], witness, `
        /\ stage16ReserveStep = 8
        /\ worker_draining
        /\ drain_entry_reservation = [attempt |-> "a1", proc |-> "p1"]
        /\ worker_active = {}
        /\ task_status = "SUCCEEDED"
        /\ terminal_status = "SUCCEEDED"
        /\ pending_releases = {}
        /\ active_attempt = NONE
        /\ harnessAlive = FALSE`)
	cfg := []byte("SPECIFICATION Stage16ReserveSpec\nINVARIANTS\n  TypeOK\n  " + witness + "\nCHECK_DEADLOCK FALSE\n")
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", module, cfg)
	trace := taskWorkerDrainTrace(t, result.ExitCode, result.Stdout+result.Stderr, witness)
	for _, want := range []string{`worker_draining = TRUE`, `task_status = "SUCCEEDED"`, `worker_active = {}`} {
		if !strings.Contains(trace, want) {
			t.Fatalf("reserved-start drain witness trace is missing %q:\n%s", want, trace)
		}
	}
}

// The witness schedules original actions and constrains their inputs. The
// unmodified production model and cfg are evaluated independently above.
const taskWorkerDrainWitnessSchedule = `
VARIABLE stage16Step
Stage16WitnessInit == Init /\ stage16Step = 0
Stage16WitnessStep ==
    \/ /\ stage16Step = 0 /\ TaskBindAndDispatch("p1") /\ stage16Step' = 1
    \/ /\ stage16Step = 1 /\ WorkerAcceptStartTask("a1", "p1") /\ stage16Step' = 2
    \/ /\ stage16Step = 2 /\ WorkerEmitStartExecution("a1", "p1") /\ stage16Step' = 3
    \/ /\ stage16Step = 3 /\ TaskHandleStartExecution("a1") /\ stage16Step' = 4
    \/ /\ stage16Step = 4 /\ task_status = "RUNNING" /\ active_attempt = "a1"
       /\ worker_active = {[attempt |-> "a1", proc |-> "p1"]}
       /\ WorkerBeginShutdown /\ worker_draining' /\ stage16Step' = 5
    \/ /\ stage16Step = 5 /\ ~graceful_pause_pending
       /\ ControllerRequestGracefulPause /\ UNCHANGED stage16Step
    \/ /\ stage16Step = 5 /\ WorkerHandlePauseTask("a1", "p1") /\ stage16Step' = 6
    \/ /\ stage16Step = 6 /\ TaskHandlePauseCheckpoint("a1", "p1")
       /\ PauseCheckpointAckPkt("a1", "p1") \in rpc_inflight'
       /\ active_attempt' = "a1" /\ Cardinality(worker_active') = 1 /\ stage16Step' = 7
    \/ /\ stage16Step = 7 /\ WorkerCompletePauseHandoff("a1", "p1") /\ stage16Step' = 8
    \/ /\ stage16Step = 8 /\ TaskPauseAfterHandoff("a1")
       /\ pending_releases' = {"a1"} /\ task_status' = "PAUSING" /\ stage16Step' = 9
    \/ /\ stage16Step = 9 /\ TaskConfirmRelease("a1") /\ stage16Step' = 10
Stage16WitnessNext == Next /\ Stage16WitnessStep
Stage16WitnessSpec == Stage16WitnessInit /\ [][Stage16WitnessNext]_<<vars, stage16Step>>
`

func testTaskWorkerDrainWitness(t *testing.T, root, model string) {
	t.Helper()
	const witness = "Stage16BusyDrainReleased"
	end := strings.LastIndex(model, "====")
	if end < 0 {
		t.Fatal("missing TaskWorkerCluster module terminator")
	}
	module := injectTaskWorkerInvariant(t, model[:end]+taskWorkerDrainWitnessSchedule+model[end:], witness, `
        /\ stage16Step = 10
        /\ worker_draining
        /\ task_status = "PAUSED"
        /\ active_attempt = NONE
        /\ bound_process = NONE
        /\ pending_releases = {}
        /\ Cardinality(worker_active) = 0`)
	cfg := []byte("SPECIFICATION Stage16WitnessSpec\nINVARIANTS\n  TypeOK\n  " + witness + "\nCHECK_DEADLOCK FALSE\n")
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", module, cfg)
	trace := taskWorkerDrainTrace(t, result.ExitCode, result.Stdout+result.Stderr, witness)
	taskWorkerDrainTraceOrder(t, trace,
		`(?m)stage16Step = 5$`, `(?m)stage16Step = 7$`, `(?m)stage16Step = 9$`, `(?m)stage16Step = 10$`)
}

func testTaskWorkerDrainMutant(t *testing.T, root, model string, cfg []byte) {
	t.Helper()
	const invariant = "ClusterInv_NoNewReserveWhileDraining"
	invariants, _, _ := strings.Cut(string(cfg), "PROPERTIES")
	if !regexp.MustCompile(`(?m)^[ \t]*` + invariant + `[ \t]*$`).MatchString(invariants) {
		t.Fatalf("production cfg does not check %s:\n%s", invariant, cfg)
	}
	mutant := taskWorkerRemoveDrainGuard(t, model)
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", mutant, cfg)
	trace := taskWorkerDrainTrace(t, result.ExitCode, result.Stdout+result.Stderr, invariant)
	actions := regexp.MustCompile(`(?m)^State [0-9]+:[ \t]*<?([[:alnum:]_]+)`).FindAllStringSubmatchIndex(trace, -1)
	if len(actions) < 3 {
		t.Fatalf("expected the dispatch, drain and reserve states:\n%s", trace)
	}
	previous, last := actions[len(actions)-2], actions[len(actions)-1]
	if action := trace[last[2]:last[3]]; action != "WorkerAcceptStartTask" {
		t.Fatalf("violating action = %s, want WorkerAcceptStartTask:\n%s", action, trace)
	}
	before, after := trace[previous[1]:last[0]], trace[last[1]:]
	taskWorkerDrainTraceOrder(t, trace[:last[0]],
		`(?m)^State [0-9]+: <?TaskBindAndDispatch`, `(?m)^State [0-9]+: <?WorkerBeginShutdown`)
	taskWorkerDrainTraceOrder(t, before, `(?m)worker_draining = TRUE$`)
	if !regexp.MustCompile(`(?ms)rpc_inflight = \{[^}]*"StartTask"`).MatchString(before) {
		t.Fatalf("the last transition did not consume a StartTask packet sent before reserve:\n%s", trace)
	}
	taskWorkerDrainTraceOrder(t, after, `(?m)worker_active = \{[^}]+\}$`)
}

func taskWorkerRemoveDrainGuard(t *testing.T, model string) []byte {
	t.Helper()
	const action = "WorkerAcceptStartTask(a, p) =="
	start := strings.Index(model, action)
	if start < 0 {
		t.Fatalf("missing %s", action)
	}
	next := strings.Index(model[start:], "\n\n")
	if next < 0 {
		t.Fatalf("missing end of %s", action)
	}
	end := start + next
	block := model[start:end]
	guard := regexp.MustCompile(`(?m)^([ \t]*/\\[ \t]*)(~worker_draining|worker_draining[ \t]*=[ \t]*FALSE)[ \t]*$`)
	if hits := guard.FindAllString(block, -1); len(hits) != 1 {
		t.Fatalf("want exactly one draining admission guard in %s:\n%s", action, block)
	}
	return []byte(model[:start] + guard.ReplaceAllString(block, `${1}TRUE`) + model[end:])
}

func taskWorkerDrainTrace(t *testing.T, exitCode int, out, invariant string) string {
	t.Helper()
	_, trace, found := strings.Cut(out, "Invariant "+invariant+" is violated.")
	if exitCode == 0 || !found {
		t.Fatalf("expected TLC violation %s (exit=%d):\n%s", invariant, exitCode, out)
	}
	return trace
}

func taskWorkerDrainTraceOrder(t *testing.T, trace string, patterns ...string) {
	t.Helper()
	rest := trace
	for _, pattern := range patterns {
		at := regexp.MustCompile(pattern).FindStringIndex(rest)
		if at == nil {
			t.Fatalf("missing ordered trace match %q:\n%s", pattern, trace)
		}
		rest = rest[at[1]:]
	}
}
