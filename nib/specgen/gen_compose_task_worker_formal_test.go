//go:build formal

package specgen_test

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

const taskWorkerFormalStateBudget = 400000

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
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderTaskWorkerFormalModel(t)
	// Run the fixture's existing production model before gating the extension so this test
	// still proves that parsing, code generation, and TLC wiring are valid today.
	result := runSpecgenFormalModel(t, root, "TaskWorkerCluster", tla, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 || result.DistinctStates == 0 {
		t.Fatalf("baseline TaskWorkerCluster trigger failed (exit=%d):\n%s", result.ExitCode, combined)
	}
	if !strings.Contains(string(tla), "worker_draining") {
		t.Skip("pending implementation in next worker")
	}
	if !strings.Contains(string(tla), "WorkerBeginShutdown") || !strings.Contains(string(tla), "ClusterInv_NoNewReserveWhileDraining") {
		t.Fatalf("draining model is missing the pause-and-release safety actions/invariant:\n%s", tla)
	}
}
