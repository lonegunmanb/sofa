package specgen_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	taskWorkerFixtureDir = "task_worker"
	taskWorkerCompose    = "task_worker_compose.go"
)

var (
	taskWorkerVariables = []string{
		"task_status", "active_attempt", "next_attempt", "bound_process",
		"pending_releases", "post_release", "graceful_pause_pending",
		"terminal_status", "worker_process", "worker_active", "worker_fenced",
		"worker_completed", "exec_count", "failed_pause_settled", "dispatched",
		"dup_sent", "start_exec_emitted", "ckpt_emitted", "rpc_inflight",
		"abortTarget", "harnessAlive", "containerAlive", "containerCleanupBlocked",
		"estopIssued", "cancelCommitted", "worker_draining", "drain_entry_reservation",
	}
	taskWorkerActions = []string{
		"TaskBindAndDispatch",
		"NetworkDuplicateStartTask",
		"WorkerAcceptStartTask",
		"WorkerDedupeStartTask",
		"WorkerRejectStaleStartTask",
		"WorkerEmitStartExecution",
		"WorkerEmitCheckpoint",
		"WorkerEmitComplete",
		"WorkerEmitWaitHuman",
		"WorkerSelfFenceRotate",
		"TaskOnWorkerDead",
		"ControllerRequestGracefulPause",
		"WorkerHandlePauseTask",
		"TaskHandlePauseCheckpoint",
		"WorkerCompletePauseHandoff",
		"TaskPauseAfterHandoff",
		"TaskPauseHandoffFailed",
		"TaskRequestPauseImmediate",
		"WorkerHandleAbort",
		"WorkerEmergencyStop",
		"TaskHandleStartExecution",
		"TaskHandleCheckpoint",
		"TaskHandleComplete",
		"TaskHandleWaitHuman",
		"TaskSubmitDecision",
		"TaskResume",
		"CancelStart",
		"CancelBindCommit",
		"SendWorkerAbort",
		"TaskConfirmRelease",
		"WorkerFinishCleanup",
		"WorkerBeginShutdown",
	}
	taskWorkerForbiddenFairness = []string{
		"CancelStart",
		"WorkerEmergencyStop",
		"WorkerSelfFenceRotate",
		"TaskOnWorkerDead",
		"NetworkDuplicateStartTask",
		"ControllerRequestGracefulPause",
		"TaskRequestPauseImmediate",
	}
	taskWorkerFairActions = []string{
		"TaskConfirmRelease",
		"TaskHandleStartExecution",
		"TaskHandleCheckpoint",
		"TaskHandleComplete",
		"TaskHandleWaitHuman",
		"WorkerHandlePauseTask",
		"TaskHandlePauseCheckpoint",
		"WorkerCompletePauseHandoff",
		"TaskPauseAfterHandoff",
		"TaskPauseHandoffFailed",
		"WorkerHandleAbort",
		"WorkerAcceptStartTask",
		"WorkerDedupeStartTask",
		"WorkerRejectStaleStartTask",
		"CancelBindCommit",
		"SendWorkerAbort",
	}
)

func renderTaskWorkerModule(t *testing.T) string {
	t.Helper()
	unit := parseFixtureCompose(t, taskWorkerFixtureDir, taskWorkerCompose)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	return string(tla)
}

// taskWorkerComposeError parses (which runs contract validation) and, if the
// declaration still parses, generates the module, returning the first error.
func taskWorkerComposeError(t *testing.T, path string) error {
	t.Helper()
	unit, err := specgen.ParseComposeFile(path)
	if err != nil {
		return err
	}
	if _, _, err = specgen.GenerateCompose(unit); err == nil {
		t.Fatal("ParseComposeFile/GenerateCompose accepted a drifted task_worker declaration")
	}
	return err
}

// TestGenerateCompose_TaskWorkerClusterRendersAllActionsAndObligations covers
// the happy path: all 32 actions, 27 lanes, and 12 cfg obligations render and
// stay byte-stable across runs.
func TestGenerateCompose_TaskWorkerClusterRendersAllActionsAndObligations(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskWorkerFixtureDir, taskWorkerCompose)
	if unit.Pattern != "task_worker" {
		t.Fatalf("Pattern = %q, want task_worker", unit.Pattern)
	}
	if unit.Clock != nil {
		t.Fatalf("Clock = %+v, want nil for the deterministic cluster", unit.Clock)
	}
	if len(unit.Participants) != 2 ||
		unit.Participants[0].Actor != "TaskActor" ||
		unit.Participants[1].Actor != "TaskWorkerActor" {
		t.Fatalf("Participants = %+v, want [TaskActor, TaskWorkerActor]", unit.Participants)
	}

	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	module := string(tla)
	variables := varsOf(t, module)
	if len(variables) != len(taskWorkerVariables) {
		t.Fatalf("vars = %d, want %d", len(variables), len(taskWorkerVariables))
	}
	for _, variable := range taskWorkerVariables {
		if !variables[variable] {
			t.Fatalf("module is missing lane %s", variable)
		}
	}
	actions := nextActionNames(t, module)
	if len(actions) != len(taskWorkerActions) {
		t.Fatalf("Next actions = %d, want %d: %v", len(actions), len(taskWorkerActions), actions)
	}
	for _, action := range taskWorkerActions {
		if !contains(actions, action) {
			t.Fatalf("Next is missing action %s", action)
		}
		_ = actionBody(t, module, action)
	}
	for _, want := range []string{
		"---- MODULE TaskWorkerCluster ----",
		"ClusterInv_AtMostOneLiveAttempt ==",
		"ClusterInv_TerminalImmutable ==",
		"ClusterInv_WaitingAndPausedProtected ==",
		"ClusterInv_ReleaseObligationPreserved ==",
		"ClusterInv_CanceledTaskNeverLeaksUnabortedWorker ==",
		"ClusterInv_CanceledTerminalNeverOverwritten ==",
		"ClusterInv_EStopHarnessFirst ==",
		"ClusterInv_EStopCleanupAfterHarness ==",
		"ClusterInv_NoNewReserveWhileDraining ==",
		"ClusterLive_PauseAndTerminalConverge ==",
		"ClusterLive_CanceledWorkerEventuallyAborted ==",
	} {
		if !strings.Contains(module, want) {
			t.Fatalf("task_worker module is missing %q", want)
		}
	}
	if strings.Contains(module, "%") {
		t.Fatal("task_worker module still contains an unsubstituted %PLACEHOLDER%")
	}
	wantConfig := "SPECIFICATION Spec\nINVARIANTS\n" +
		"  TypeOK\n" +
		"  ClusterInv_AtMostOneLiveAttempt\n" +
		"  ClusterInv_TerminalImmutable\n" +
		"  ClusterInv_WaitingAndPausedProtected\n" +
		"  ClusterInv_ReleaseObligationPreserved\n" +
		"  ClusterInv_CanceledTaskNeverLeaksUnabortedWorker\n" +
		"  ClusterInv_CanceledTerminalNeverOverwritten\n" +
		"  ClusterInv_EStopHarnessFirst\n" +
		"  ClusterInv_EStopCleanupAfterHarness\n" +
		"  ClusterInv_NoNewReserveWhileDraining\n" +
		"PROPERTIES\n" +
		"  ClusterLive_PauseAndTerminalConverge\n" +
		"  ClusterLive_CanceledWorkerEventuallyAborted\n"
	if string(cfg) != wantConfig {
		t.Fatalf("task_worker cfg =\n%s\nwant\n%s", cfg, wantConfig)
	}
	assertTaskWorkerCanonicalChannelPolicy(t, module)
	assertByteStable(t, unit, tla, cfg)
}

func assertTaskWorkerCanonicalChannelPolicy(t *testing.T, module string) {
	t.Helper()
	for _, want := range []string{
		"TaskBindAndDispatch(p) ==\n    /\\ NotLiveCancelPending\n    /\\ task_status = \"QUEUED\"",
		"NetworkDuplicateStartTask(a, p) ==\n    /\\ NotAnyCancelPending\n    /\\ estopIssued = FALSE\n    /\\ [attempt |-> a, proc |-> p] \\in dispatched",
		`pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process`,
		`Cardinality(rpc_inflight) = 1`,
		`"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",`,
		`"PauseHandoffDone", "PauseHandoffFailed"}`,
		`pkt.op \in {"StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"}`,
	} {
		if !strings.Contains(module, want) {
			t.Fatalf("task_worker module is missing canonical channel guard %q", want)
		}
	}
	if strings.Count(module, `\A pkt \in rpc_inflight : (pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)`) != 3 {
		t.Fatal("WorkerEmitStartExecution/Checkpoint/WaitHuman must carry the matching same-attempt AbortTask channel guard")
	}
	complete := actionBody(t, module, "WorkerEmitComplete")
	if strings.Count(complete, `pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)`) != 1 ||
		!strings.Contains(complete, `graceful_pause_pending /\ [attempt |-> a, proc |-> p] \in worker_active`) ||
		!strings.Contains(complete, `/\ Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :`) {
		t.Fatalf("WorkerEmitComplete must admit matching AbortTask or one same-attempt pause packet for an active execution while pending:\n%s", complete)
	}
	immediate := actionBody(t, module, "TaskRequestPauseImmediate")
	if strings.Count(immediate, `\A pkt \in rpc_inflight :`) != 2 ||
		strings.Count(immediate, `pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process`) != 2 ||
		strings.Count(immediate, `pkt.op \in {"StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"}`) != 1 ||
		strings.Count(immediate, `"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",`) != 2 ||
		strings.Count(immediate, `Cardinality(rpc_inflight) = 2`) != 2 ||
		strings.Count(immediate, `Cardinality({ pkt \in rpc_inflight : pkt.op = "CompleteTask" }) = 1`) != 1 ||
		strings.Count(immediate, `Cardinality({ pkt \in rpc_inflight :`) != 3 ||
		strings.Count(immediate, `pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process }) = 1`) != 1 ||
		strings.Count(immediate, `Cardinality(rpc_inflight) = 1`) != 1 ||
		strings.Contains(immediate, `Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :`) {
		t.Fatalf("TaskRequestPauseImmediate must admit matching StartTask/callbacks, the bounded pause+CompleteTask mixture, and the bounded StartTask+pause pair:\n%s", immediate)
	}
	cancel := actionBody(t, module, "CancelBindCommit")
	if !strings.Contains(cancel, `/\ CancelWorkerCovered`) ||
		!strings.Contains(cancel, `\/ (active_attempt = NONE /\ CancelIdleChannelOK)`) ||
		!strings.Contains(cancel, `\/ (active_attempt # NONE /\ CancelActiveChannelOK)`) {
		t.Fatalf("CancelBindCommit must delegate worker coverage and channel bounds to its named predicates:\n%s", cancel)
	}
	cancelActive := actionBody(t, module, "CancelActiveChannelOK")
	if strings.Count(cancelActive, `\A pkt \in rpc_inflight :`) != 1 ||
		strings.Count(cancelActive, `pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process`) != 2 ||
		strings.Count(cancelActive, `pkt.op \in {"StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"}`) != 1 ||
		strings.Count(cancelActive, `"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",`) != 3 ||
		strings.Count(cancelActive, `Cardinality(rpc_inflight) = 2`) != 1 ||
		strings.Count(cancelActive, `Cardinality({ pkt \in rpc_inflight : pkt.op = "CompleteTask" }) = 1`) != 1 ||
		strings.Count(cancelActive, `Cardinality({ pkt \in rpc_inflight :`) != 4 ||
		strings.Count(cancelActive, `pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process }) = 1`) != 1 ||
		strings.Count(cancelActive, `Cardinality(rpc_inflight) = 1`) != 1 {
		t.Fatalf("CancelActiveChannelOK must admit matching StartTask/callbacks, the bounded pause+CompleteTask mixture, and the bounded StartTask+pause pair:\n%s", cancelActive)
	}
	cancelIdle := actionBody(t, module, "CancelIdleChannelOK")
	if !strings.Contains(cancelIdle, `Cardinality(rpc_inflight) = 3`) ||
		!strings.Contains(cancelIdle, `AbortTaskPkt(a, p) \in rpc_inflight`) ||
		strings.Count(cancelIdle, `"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",`) != 2 {
		t.Fatalf("CancelIdleChannelOK must admit an idle abort plus deferred pause/start/completion mixture:\n%s", cancelIdle)
	}
	rotation := actionBody(t, module, "WorkerSelfFenceRotate")
	if !strings.Contains(rotation, `/\ task_status \in {"LAUNCHING", "RUNNING", "PAUSING"}`) ||
		!strings.Contains(rotation, `/\ worker_active # {}`) {
		t.Fatalf("WorkerSelfFenceRotate must stay bounded to active task statuses with active work to fence:\n%s", rotation)
	}
	bind := actionBody(t, module, "TaskBindAndDispatch")
	dup := actionBody(t, module, "NetworkDuplicateStartTask")
	if !strings.Contains(bind, "/\\ rpc_inflight = {}") || !strings.Contains(dup, "/\\ rpc_inflight = {}") {
		t.Fatal("TaskBindAndDispatch and NetworkDuplicateStartTask must require an empty rpc_inflight channel")
	}
}

// TestGenerateCompose_TaskWorkerClusterEveryActionConstrainsEveryLane reuses
// the repository's unconstrained-variable contract over all 32 actions and
// enforces the three Next/assignment formatting invariants.
func TestGenerateCompose_TaskWorkerClusterEveryActionConstrainsEveryLane(t *testing.T) {
	t.Parallel()

	module := renderTaskWorkerModule(t)
	variables := varsOf(t, module)
	actions := nextActionNames(t, module)
	if len(actions) != len(taskWorkerActions) {
		t.Fatalf("Next actions = %d, want %d", len(actions), len(taskWorkerActions))
	}
	for _, action := range actions {
		body := actionBody(t, module, action)
		constrained := map[string]bool{}
		for _, match := range laneAssignments.FindAllStringSubmatch(body, -1) {
			constrained[match[1]] = true
		}
		for _, match := range laneUnchanged.FindAllStringSubmatch(body, -1) {
			for _, name := range strings.Split(match[1], ",") {
				if name = strings.TrimSpace(name); name != "" {
					constrained[name] = true
				}
			}
		}
		for variable := range variables {
			if !constrained[variable] {
				t.Fatalf("action %s leaves lane %s unconstrained", action, variable)
			}
		}
	}

	start := strings.Index(module, "\nNext ==\n")
	if start < 0 {
		t.Fatal("module has no Next ==")
	}
	nextBlock := module[start+len("\nNext ==\n"):]
	if end := strings.Index(nextBlock, "\n\n"); end >= 0 {
		nextBlock = nextBlock[:end]
	}
	nextLines := strings.Split(nextBlock, "\n")
	if len(nextLines) != len(taskWorkerActions) {
		t.Fatalf("Next == has %d lines before the definition separator, want %d (internal blank line?)", len(nextLines), len(taskWorkerActions))
	}
	for _, line := range nextLines {
		if !strings.HasPrefix(strings.TrimSpace(line), `\/`) {
			t.Fatalf("Next branch is not a single \\/ line: %q", line)
		}
	}
	for _, line := range strings.Split(module, "\n") {
		if strings.Contains(line, "' =") && !laneAssignments.MatchString(line) {
			t.Fatalf("primed assignment is not line-start: %q", line)
		}
	}
}

// TestGenerateCompose_TaskWorkerClusterCrossDirectorySpecPathResolution proves
// the compose declaration resolves cross-directory specs= paths cleanly.
func TestGenerateCompose_TaskWorkerClusterCrossDirectorySpecPathResolution(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile(filepath.Join("testdata", taskWorkerFixtureDir, taskWorkerCompose))
	if err != nil {
		t.Fatalf("read fixture compose: %v", err)
	}
	mutated := strings.Replace(string(src),
		"specs=task_spec.go,worker_spec.go",
		"specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go", 1)
	if mutated == string(src) {
		t.Fatal("fixture compose no longer declares the expected specs=")
	}
	root := t.TempDir()
	actorDir := filepath.Join(root, "contracts", "actors")
	workerStateDir := filepath.Join(root, "nib", "contracts", "workerstate")
	if err := os.MkdirAll(actorDir, 0o755); err != nil {
		t.Fatalf("mkdir actors: %v", err)
	}
	if err := os.MkdirAll(workerStateDir, 0o755); err != nil {
		t.Fatalf("mkdir workerstate: %v", err)
	}
	readFixture := func(name string) []byte {
		t.Helper()
		body, readErr := os.ReadFile(filepath.Join("testdata", taskWorkerFixtureDir, name))
		if readErr != nil {
			t.Fatalf("read fixture %s: %v", name, readErr)
		}
		return body
	}
	if err := os.WriteFile(filepath.Join(actorDir, "task_spec.go"), readFixture("task_spec.go"), 0o644); err != nil {
		t.Fatalf("write task_spec.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workerStateDir, "worker_state_spec.go"), readFixture("worker_spec.go"), 0o644); err != nil {
		t.Fatalf("write worker_state_spec.go: %v", err)
	}
	composePath := filepath.Join(actorDir, taskWorkerCompose)
	if err := os.WriteFile(composePath, []byte(mutated), 0o644); err != nil {
		t.Fatalf("write compose: %v", err)
	}

	unit, err := specgen.ParseComposeFile(composePath)
	if err != nil {
		t.Fatalf("ParseComposeFile: %v", err)
	}
	if len(unit.Participants) != 2 {
		t.Fatalf("Participants = %d, want 2", len(unit.Participants))
	}
	if unit.Participants[0].Actor != "TaskActor" || unit.Participants[1].Actor != "TaskWorkerActor" {
		t.Fatalf("Participants = %+v, want [TaskActor, TaskWorkerActor]", unit.Participants)
	}
	wantSpec := filepath.Join(workerStateDir, "worker_state_spec.go")
	if unit.Participants[1].Spec != wantSpec {
		t.Fatalf("worker participant spec = %q, want %q", unit.Participants[1].Spec, wantSpec)
	}
	for _, participant := range unit.Participants {
		if filepath.Clean(participant.Spec) != participant.Spec {
			t.Fatalf("participant spec %q is not clean", participant.Spec)
		}
		for _, segment := range strings.Split(participant.Spec, string(filepath.Separator)) {
			if segment == ".." {
				t.Fatalf("participant spec %q retains a .. segment", participant.Spec)
			}
		}
	}
	if _, _, err := specgen.GenerateCompose(unit); err != nil {
		t.Fatalf("GenerateCompose on cross-directory unit: %v", err)
	}
}

// TestGenerateCompose_TaskWorkerRejectsMissingRequiredWire covers each of the
// seven required RPC edges.
func TestGenerateCompose_TaskWorkerRejectsMissingRequiredWire(t *testing.T) {
	t.Parallel()

	cases := []struct {
		op   string
		line string
	}{
		{"StartTask", "\tactorspec.WireRPC(c, task.StartTask, worker.OnStartTask)"},
		{"PauseTask", "\tactorspec.WireRPC(c, task.PauseTask, worker.OnPauseTask)"},
		{"AbortTask", "\tactorspec.WireRPC(c, task.AbortTask, worker.OnAbortTask)"},
		{"StartExecution", "\tactorspec.WireRPC(c, worker.StartExecution, task.OnStartExecution)"},
		{"Checkpoint", "\tactorspec.WireRPC(c, worker.Checkpoint, task.OnCheckpoint)"},
		{"CompleteTask", "\tactorspec.WireRPC(c, worker.CompleteTask, task.OnCompleteTask)"},
		{"WaitForHuman", "\tactorspec.WireRPC(c, worker.WaitForHuman, task.OnWaitForHuman)"},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, tc.line, "")
			err := taskWorkerComposeError(t, path)
			want := "missing the " + tc.op + " edge"
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want it to mention %q", err, want)
			}
		})
	}
}

// TestGenerateCompose_TaskWorkerRejectsReversedEdgeDirection proves a reversed
// RPC edge fails closed against the declared participant direction.
func TestGenerateCompose_TaskWorkerRejectsReversedEdgeDirection(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{
			name: "StartTask reversed",
			old:  "\tactorspec.WireRPC(c, task.StartTask, worker.OnStartTask)",
			new:  "\tactorspec.WireRPC(c, worker.OnStartTask, task.StartTask)",
			want: "must run TaskActor -> TaskWorkerActor, got TaskWorkerActor -> TaskActor",
		},
		{
			name: "CompleteTask reversed",
			old:  "\tactorspec.WireRPC(c, worker.CompleteTask, task.OnCompleteTask)",
			new:  "\tactorspec.WireRPC(c, task.OnCompleteTask, worker.CompleteTask)",
			want: "must run TaskWorkerActor -> TaskActor, got TaskActor -> TaskWorkerActor",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, tc.old, tc.new)
			err := taskWorkerComposeError(t, path)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateCompose_TaskWorkerRejectsMissingStartTaskReplyDomain proves the
// StartTask reply domain must declare all three outcomes.
func TestGenerateCompose_TaskWorkerRejectsMissingStartTaskReplyDomain(t *testing.T) {
	t.Parallel()

	const replyLine = "//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}"
	cases := []struct {
		name string
		line string
		want string
	}{
		{"missing Duplicate", "//tla:wire_reply StartTask = {Accepted, Stale}", "does not declare"},
		{"missing Stale", "//tla:wire_reply StartTask = {Accepted, Duplicate}", "does not declare"},
		{"missing directive", "", "missing the StartTask reply domain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, replyLine, tc.line)
			err := taskWorkerComposeError(t, path)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateCompose_TaskWorkerRejectsClockAndOutboxAndUnmodelledEdge covers
// the three topology drift classes the pattern forbids.
func TestGenerateCompose_TaskWorkerRejectsClockAndOutboxAndUnmodelledEdge(t *testing.T) {
	t.Parallel()

	const (
		replyLine = "//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}"
		waitLine  = "\tactorspec.WireRPC(c, worker.WaitForHuman, task.OnWaitForHuman)"
	)
	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{
			name: "logical clock forbidden",
			old:  replyLine,
			new:  "//tla:logical_clock name=Now max=MaxTime\n" + replyLine,
			want: "does not model a logical clock",
		},
		{
			name: "consuming outbox forbidden",
			old:  waitLine,
			new:  waitLine + "\n\tactorspec.WireOutbox(c, \"TaskActor\", \"TASK_TO_WORKER\", \"TaskWorkerActor\", \"OnTaskComplete\")",
			want: "has no consuming outbox",
		},
		{
			name: "unmodelled edge rejected",
			old:  waitLine,
			new:  waitLine + "\n\tactorspec.WireRPC(c, task.ReportSuspect, worker.OnReportSuspect)",
			want: "does not describe",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, tc.old, tc.new)
			err := taskWorkerComposeError(t, path)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateCompose_TaskWorkerNoVacuousExternalFairness scans every fairness
// clause line, including parameterized \E forms, and forbids external/fault
// actions from gaining vacuous fairness.
func TestGenerateCompose_TaskWorkerNoVacuousExternalFairness(t *testing.T) {
	t.Parallel()

	module := renderTaskWorkerModule(t)
	spec := actionBody(t, module, "Spec")
	fairnessLines := 0
	seen := make(map[string]bool, len(taskWorkerFairActions))
	for _, line := range strings.Split(spec, "\n") {
		if !strings.Contains(line, "WF_vars(") && !strings.Contains(line, "SF_vars(") {
			continue
		}
		fairnessLines++
		for _, forbidden := range taskWorkerForbiddenFairness {
			if strings.Contains(line, forbidden) {
				t.Fatalf("Spec fairness clause %q names forbidden external action %s", strings.TrimSpace(line), forbidden)
			}
		}
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "SF_vars(") || !strings.Contains(trimmed, "WF_vars(") {
			t.Fatalf("internal fairness clause %q must use WF_vars only", trimmed)
		}
		matched := ""
		for _, action := range taskWorkerFairActions {
			if !strings.Contains(trimmed, action+"(") && !strings.Contains(trimmed, action+")") {
				continue
			}
			if matched != "" {
				t.Fatalf("fairness clause %q names multiple internal actions %s and %s", trimmed, matched, action)
			}
			matched = action
		}
		if matched == "" {
			t.Fatalf("fairness clause %q names no required internal action", trimmed)
		}
		if seen[matched] {
			t.Fatalf("duplicate fairness clause for %s: %q", matched, trimmed)
		}
		seen[matched] = true
	}
	if fairnessLines != len(taskWorkerFairActions) {
		t.Fatalf("fairness clauses = %d, want %d:\n%s", fairnessLines, len(taskWorkerFairActions), spec)
	}
	for _, action := range taskWorkerFairActions {
		if !seen[action] {
			t.Fatalf("Spec is missing its own WF_vars clause for %s:\n%s", action, spec)
		}
	}
}

// TestGenerateCompose_TaskWorkerTwoPhaseGracefulPausePreservesRunningForCheckpoint
// proves the graceful pause handshake is a genuine 4-step causal chain from
// both bound LAUNCHING and RUNNING, with checkpoint success promoting LAUNCHING
// to RUNNING and no-active Found=false pausing the TaskActor directly.
func TestGenerateCompose_TaskWorkerTwoPhaseGracefulPausePreservesRunningForCheckpoint(t *testing.T) {
	t.Parallel()

	module := renderTaskWorkerModule(t)
	controller := actionBody(t, module, "ControllerRequestGracefulPause")
	if strings.Contains(controller, "task_status' =") {
		t.Fatalf("ControllerRequestGracefulPause must preserve task_status:\n%s", controller)
	}
	for _, want := range []string{
		`task_status \in {"LAUNCHING", "RUNNING"}`,
		"graceful_pause_pending' = TRUE",
		"PauseTaskPkt(active_attempt, bound_process)",
	} {
		if !strings.Contains(controller, want) {
			t.Fatalf("ControllerRequestGracefulPause is missing %q:\n%s", want, controller)
		}
	}

	workerPause := actionBody(t, module, "WorkerHandlePauseTask")
	if !strings.Contains(workerPause, "PauseCheckpointPkt(a, p)") {
		t.Fatalf("WorkerHandlePauseTask must emit PauseCheckpointPkt:\n%s", workerPause)
	}
	if !strings.Contains(workerPause, "THEN (rpc_inflight \\ {PauseTaskPkt(a, p)}) \\cup {PauseCheckpointPkt(a, p)}") {
		t.Fatalf("WorkerHandlePauseTask must checkpoint an active reservation before handoff:\n%s", workerPause)
	}
	taskCheckpoint := actionBody(t, module, "TaskHandlePauseCheckpoint")
	t.Run("launching_pause_worker_first_paths", func(t *testing.T) {
		pendingInv := actionBody(t, module, "ClusterInv_WaitingAndPausedProtected")
		if !strings.Contains(pendingInv, `task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt # NONE /\ bound_process # NONE`) {
			t.Fatalf("pending-pause invariant must allow a bound LAUNCHING attempt:\n%s", pendingInv)
		}
		if strings.Contains(pendingInv, `task_status = "RUNNING" /\ active_attempt # NONE`) {
			t.Fatalf("pending-pause invariant must not be RUNNING-only:\n%s", pendingInv)
		}
		if !strings.Contains(workerPause, `ELSE IF (p = worker_process /\ [attempt |-> a, proc |-> p] \notin failed_pause_settled)`) ||
			!strings.Contains(workerPause, `THEN (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffDonePkt(a)}`) {
			t.Fatalf("WorkerHandlePauseTask must acknowledge no-active Found=false with done:\n%s", workerPause)
		}
		if !strings.Contains(workerPause, `ELSE (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}`) {
			t.Fatalf("WorkerHandlePauseTask must replay retained failed handoff without checkpoint:\n%s", workerPause)
		}
		if !strings.Contains(taskCheckpoint, `task_status' = "RUNNING"`) {
			t.Fatalf("TaskHandlePauseCheckpoint success must promote LAUNCHING to RUNNING:\n%s", taskCheckpoint)
		}
		after := actionBody(t, module, "TaskPauseAfterHandoff")
		if got := strings.Count(after, `task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a`); got != 6 {
			t.Fatalf("TaskPauseAfterHandoff LAUNCHING/RUNNING pending branches = %d, want 6:\n%s", got, after)
		}
		if strings.Contains(after, `task_status = "RUNNING" /\ graceful_pause_pending`) {
			t.Fatalf("TaskPauseAfterHandoff must allow direct pause from LAUNCHING Found=false:\n%s", after)
		}
	})

	for _, want := range []string{`"RUNNING"`, "PauseCheckpointAckPkt(a, p)"} {
		if !strings.Contains(taskCheckpoint, want) {
			t.Fatalf("TaskHandlePauseCheckpoint is missing %q:\n%s", want, taskCheckpoint)
		}
	}

	failed := actionBody(t, module, "TaskPauseHandoffFailed")
	if !strings.Contains(failed, `graceful_pause_pending /\ active_attempt = a`) {
		t.Fatalf("TaskPauseHandoffFailed must scope the clear to active_attempt = a:\n%s", failed)
	}
	if !strings.Contains(failed, "PauseHandoffFailedPkt(a)") {
		t.Fatalf("TaskPauseHandoffFailed must consume PauseHandoffFailedPkt(a):\n%s", failed)
	}
	t.Run("current_attempt_checkpoint_failure_preserves_lease", func(t *testing.T) {
		currentGuard := `(task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`
		if got := strings.Count(taskCheckpoint, `\/ /\ `+currentGuard); got != 2 {
			t.Fatalf("TaskHandlePauseCheckpoint current-attempt branches = %d, want success and failure outcomes:\n%s", got, taskCheckpoint)
		}
		failureOutcome := `(rpc_inflight \ {PauseCheckpointPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}`
		if got := strings.Count(taskCheckpoint, failureOutcome); got != 2 {
			t.Fatalf("TaskHandlePauseCheckpoint failure outcomes = %d, want current-attempt and stale outcomes:\n%s", got, taskCheckpoint)
		}
		if !strings.Contains(taskCheckpoint, "task_status' = task_status") {
			t.Fatalf("TaskHandlePauseCheckpoint failure must preserve task_status:\n%s", taskCheckpoint)
		}
		for _, lane := range []string{"active_attempt", "bound_process", "pending_releases", "post_release", "graceful_pause_pending"} {
			if strings.Contains(taskCheckpoint, lane+"' =") {
				t.Fatalf("TaskHandlePauseCheckpoint failure must not mutate lease lane %s:\n%s", lane, taskCheckpoint)
			}
		}
		for _, lane := range []string{"active_attempt", "bound_process", "pending_releases", "post_release", "task_status"} {
			if strings.Contains(failed, lane+"' =") {
				t.Fatalf("TaskPauseHandoffFailed must not create a release or clear a newer attempt via %s:\n%s", lane, failed)
			}
		}
	})
	t.Run("failed_checkpoint_settles_and_replays_without_fresh_checkpoint", func(t *testing.T) {
		if got := strings.Count(taskCheckpoint, "worker_active' = IF"); got != 1 {
			t.Fatalf("TaskHandlePauseCheckpoint failure settlement branches = %d, want 1:\n%s", got, taskCheckpoint)
		}
		for _, want := range []string{
			`worker_active' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)`,
			`THEN worker_active \ {[attempt |-> a, proc |-> p]}`,
			`worker_completed' = worker_completed`,
			`failed_pause_settled' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)`,
			`THEN failed_pause_settled \cup {[attempt |-> a, proc |-> p]}`,
			`exec_count' = exec_count`,
			`THEN start_exec_emitted \ {a}`,
			`THEN ckpt_emitted \ {a}`,
		} {
			if !strings.Contains(taskCheckpoint, want) {
				t.Fatalf("TaskHandlePauseCheckpoint failure settlement is missing %q:\n%s", want, taskCheckpoint)
			}
		}
		if strings.Contains(taskCheckpoint, `worker_completed \cup`) {
			t.Fatalf("TaskHandlePauseCheckpoint must not record failed pause settlement as completed:\n%s", taskCheckpoint)
		}
		if got := strings.Count(taskCheckpoint, "worker_completed' = worker_completed"); got != 3 {
			t.Fatalf("TaskHandlePauseCheckpoint completed-preserving branches = %d, want 3:\n%s", got, taskCheckpoint)
		}
		if strings.Contains(taskCheckpoint, `[exec_count EXCEPT ![a] = 0]`) {
			t.Fatalf("TaskHandlePauseCheckpoint must retain exec_count execution history:\n%s", taskCheckpoint)
		}
		if got := strings.Count(taskCheckpoint, "exec_count' = exec_count"); got != 3 {
			t.Fatalf("TaskHandlePauseCheckpoint exec_count-preserving branches = %d, want 3:\n%s", got, taskCheckpoint)
		}
		handoff := actionBody(t, module, "WorkerCompletePauseHandoff")
		for _, want := range []string{
			"PauseHandoffDonePkt(a)",
			`worker_active' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)`,
			`THEN worker_active \ {[attempt |-> a, proc |-> p]}`,
			`THEN worker_completed \cup {[attempt |-> a, proc |-> p]}`,
		} {
			if !strings.Contains(handoff, want) {
				t.Fatalf("WorkerCompletePauseHandoff success path is missing %q:\n%s", want, handoff)
			}
		}
		if !strings.Contains(workerPause, `IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)`) ||
			!strings.Contains(workerPause, `THEN (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseCheckpointPkt(a, p)}`) ||
			!strings.Contains(workerPause, `ELSE IF (p = worker_process /\ [attempt |-> a, proc |-> p] \notin failed_pause_settled)`) ||
			!strings.Contains(workerPause, `THEN (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffDonePkt(a)}`) ||
			!strings.Contains(workerPause, `ELSE (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}`) {
			t.Fatalf("WorkerHandlePauseTask must emit a fresh checkpoint while active, done for no-active Found=false, and replay failure after settlement:\n%s", workerPause)
		}
		accept := actionBody(t, module, "WorkerAcceptStartTask")
		for _, want := range []string{
			`[attempt |-> a, proc |-> p] \notin worker_active`,
			`[attempt |-> a, proc |-> p] \notin worker_completed`,
			`(([attempt |-> a, proc |-> p] \in failed_pause_settled) => (exec_count[a] = 1))`,
			`worker_active' = worker_active \cup {[attempt |-> a, proc |-> p]}`,
			`[exec_count EXCEPT ![a] = ClampExec(@ + 1)]`,
		} {
			if !strings.Contains(accept, want) {
				t.Fatalf("WorkerAcceptStartTask is missing %q:\n%s", want, accept)
			}
		}
	})
	inv := actionBody(t, module, "ClusterInv_AtMostOneLiveAttempt")
	for _, want := range []string{
		`worker_active \cap worker_completed = {}`,
		`exec_count[a] <= 2`,
		`(exec_count[a] = 2) =>`,
		`(\E p \in Processes : [attempt |-> a, proc |-> p] \in failed_pause_settled)`,
	} {
		if !strings.Contains(inv, want) {
			t.Fatalf("ClusterInv_AtMostOneLiveAttempt is missing %q:\n%s", want, inv)
		}
	}
	if strings.Contains(inv, `exec_count[a] <= 1`) {
		t.Fatalf("ClusterInv_AtMostOneLiveAttempt must allow only the recorded failed-pause replay:\n%s", inv)
	}
	if !strings.Contains(module, `/\ failed_pause_settled \in SUBSET WorkerRec`) ||
		!strings.Contains(module, `/\ failed_pause_settled = {}`) {
		t.Fatalf("module must declare and initialize failed_pause_settled")
	}
	t.Run("failed_pause_settlement_separates_start_replay_from_pause_retry", func(t *testing.T) {
		handoff := actionBody(t, module, "WorkerCompletePauseHandoff")
		dedupe := actionBody(t, module, "WorkerDedupeStartTask")
		emitStart := actionBody(t, module, "WorkerEmitStartExecution")
		emitCheckpoint := actionBody(t, module, "WorkerEmitCheckpoint")
		if strings.Contains(taskCheckpoint, `worker_completed \cup`) {
			t.Fatalf("failed pause settlement must stay outside worker_completed dedupe:\n%s", taskCheckpoint)
		}
		if !strings.Contains(dedupe, `[attempt |-> a, proc |-> p] \in worker_active \/ [attempt |-> a, proc |-> p] \in worker_completed`) {
			t.Fatalf("WorkerDedupeStartTask must only dedupe active/completed executions:\n%s", dedupe)
		}
		if strings.Contains(dedupe, `[attempt |-> a, proc |-> p] \in worker_fenced`) {
			t.Fatalf("WorkerDedupeStartTask must not treat a settled failure as a fenced ghost:\n%s", dedupe)
		}
		for _, forbidden := range []string{"exec_count' =", "failed_pause_settled' ="} {
			if strings.Contains(dedupe, forbidden) {
				t.Fatalf("WorkerDedupeStartTask must not bypass replay authorization via %s:\n%s", forbidden, dedupe)
			}
		}
		if !strings.Contains(taskCheckpoint, `THEN failed_pause_settled \cup {[attempt |-> a, proc |-> p]}`) ||
			strings.Contains(taskCheckpoint, `[exec_count EXCEPT ![a] = 0]`) {
			t.Fatalf("failed pause settlement must record replay authorization and retain exec_count:\n%s", taskCheckpoint)
		}
		accept := actionBody(t, module, "WorkerAcceptStartTask")
		if !strings.Contains(accept, `(([attempt |-> a, proc |-> p] \in failed_pause_settled) => (exec_count[a] = 1))`) {
			t.Fatalf("WorkerAcceptStartTask must bound only the retained failed-pause replay by exec_count=1:\n%s", accept)
		}
		if strings.Contains(accept, `\notin failed_pause_settled /\ exec_count[a] = 0`) ||
			strings.Contains(accept, `\in failed_pause_settled /\ exec_count[a] = 1`) {
			t.Fatalf("WorkerAcceptStartTask must not mask the DropCompletedDedup control with an unconditional history gate:\n%s", accept)
		}
		if !strings.Contains(emitStart, `a \notin start_exec_emitted`) ||
			!strings.Contains(emitCheckpoint, `a \notin ckpt_emitted`) {
			t.Fatalf("replayed StartTask must be able to emit fresh start/checkpoint callbacks after settlement:\n%s\n%s", emitStart, emitCheckpoint)
		}
		failed := actionBody(t, module, "TaskPauseHandoffFailed")
		if !strings.Contains(failed, `graceful_pause_pending' = IF (graceful_pause_pending /\ active_attempt = a)`) {
			t.Fatalf("TaskPauseHandoffFailed must stay attempt-fenced:\n%s", failed)
		}
		for _, forbidden := range []string{"pending_releases' =", "post_release' =", "active_attempt' =", "bound_process' ="} {
			if strings.Contains(failed, forbidden) {
				t.Fatalf("pause failure replay must not create a release or move the lease via %s:\n%s", forbidden, failed)
			}
		}
		after := actionBody(t, module, "TaskPauseAfterHandoff")
		if !strings.Contains(after, `task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a`) {
			t.Fatalf("TaskPauseAfterHandoff must require the matching pending handshake from LAUNCHING or RUNNING:\n%s", after)
		}
		if !strings.Contains(handoff, `THEN worker_completed \cup {[attempt |-> a, proc |-> p]}`) ||
			!strings.Contains(handoff, "PauseHandoffDonePkt(a)") {
			t.Fatalf("successful pause handoff must settle completion and emit done:\n%s", handoff)
		}
	})
	t.Run("cancel_and_immediate_pause_during_inflight_graceful_checkpoint", func(t *testing.T) {
		immediate := actionBody(t, module, "TaskRequestPauseImmediate")
		cancel := actionBody(t, module, "CancelBindCommit") + "\n" + actionBody(t, module, "CancelActiveChannelOK")
		release := actionBody(t, module, "TaskConfirmRelease")
		for _, body := range []string{immediate} {
			if strings.Count(body, `\A pkt \in rpc_inflight :`) != 2 ||
				!strings.Contains(body, `rpc_inflight = {}`) ||
				!strings.Contains(body, `Cardinality(rpc_inflight) = 2`) ||
				!strings.Contains(body, `pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process }) = 1`) ||
				strings.Contains(body, `Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :`) {
				t.Fatalf("action must evaluate the canonical active-callback, bounded pause+CompleteTask, and StartTask+pause channel guards:\n%s", body)
			}
		}
		if !strings.Contains(immediate, `task_status \in {"QUEUED", "WAITING_HUMAN", "LAUNCHING", "RUNNING"}`) {
			t.Fatalf("TaskRequestPauseImmediate must admit a bound RUNNING task during pause handshake:\n%s", immediate)
		}
		if !strings.Contains(immediate, `THEN "PAUSING"`) {
			t.Fatalf("TaskRequestPauseImmediate must win the control-first race against in-flight completion:\n%s", immediate)
		}
		if !strings.Contains(cancel, `/\ terminal_status = "none"`) ||
			!strings.Contains(cancel, `/\ CancelWorkerCovered`) ||
			!strings.Contains(cancel, `\/ (active_attempt = NONE /\ CancelIdleChannelOK)`) ||
			!strings.Contains(cancel, `\/ (active_attempt # NONE /\ CancelActiveChannelOK)`) ||
			!strings.Contains(cancel, `/\ task_status' = "CANCELED"`) ||
			!strings.Contains(cancel, `/\ terminal_status' = "CANCELED"`) {
			t.Fatalf("CancelBindCommit must win the control-first race and accept a fresh terminal transition for a bound task:\n%s", cancel)
		}
		completion := actionBody(t, module, "TaskHandleComplete")
		if strings.Count(completion, `(terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`) != 6 {
			t.Fatalf("late completion after a control-first cancel/immediate pause must keep all terminal and lease lanes fenced:\n%s", completion)
		}
		for _, op := range []string{"PauseTask", "PauseCheckpoint", "PauseCheckpointAck", "PauseHandoffDone", "PauseHandoffFailed"} {
			state := taskWorkerPauseOverlapState{
				taskStatus:      "RUNNING",
				activeAttempt:   "a1",
				boundProcess:    "p1",
				postRelease:     "none",
				terminalStatus:  "none",
				inFlight:        []taskWorkerOverlapPacket{{op: op, attempt: "a1", proc: "p1"}},
				pendingReleases: map[string]bool{},
			}
			if !taskWorkerPauseChannelAllows(t, immediate, state) ||
				!taskWorkerPauseChannelAllows(t, cancel, state) {
				t.Fatalf("RUNNING + graceful pause packet %s must remain cancellable and immediately pausable", op)
			}
			mixed := taskWorkerPauseOverlapState{
				taskStatus:     "RUNNING",
				activeAttempt:  "a1",
				boundProcess:   "p1",
				postRelease:    "none",
				terminalStatus: "none",
				inFlight: []taskWorkerOverlapPacket{
					{op: op, attempt: "a1", proc: "p1"},
					{op: "CompleteTask", attempt: "a1", proc: "none"},
				},
				pendingReleases: map[string]bool{},
			}
			if !taskWorkerPauseChannelAllows(t, immediate, mixed) ||
				!taskWorkerPauseChannelAllows(t, cancel, mixed) {
				t.Fatalf("RUNNING + pause packet %s + in-flight CompleteTask must keep both controls enabled", op)
			}
			startAndPause := taskWorkerPauseOverlapState{
				taskStatus:     "LAUNCHING",
				activeAttempt:  "a1",
				boundProcess:   "p1",
				postRelease:    "none",
				terminalStatus: "none",
				inFlight: []taskWorkerOverlapPacket{
					{op: "StartTask", attempt: "a1", proc: "p1"},
					{op: op, attempt: "a1", proc: "p1"},
				},
				pendingReleases: map[string]bool{},
			}
			if !taskWorkerPauseChannelAllows(t, immediate, startAndPause) ||
				!taskWorkerPauseChannelAllows(t, cancel, startAndPause) {
				t.Fatalf("LAUNCHING + StartTask + pause packet %s must keep both controls enabled", op)
			}
			if taskWorkerPauseChannelAllows(t, cancel, taskWorkerPauseOverlapState{
				taskStatus: "LAUNCHING", activeAttempt: "a1", boundProcess: "p1",
				inFlight: []taskWorkerOverlapPacket{
					{op: "StartTask", attempt: "a1", proc: "p1"},
					{op: op, attempt: "a1", proc: "p1"},
					{op: "CompleteTask", attempt: "a1", proc: "none"},
				},
			}) {
				t.Fatalf("CancelBindCommit must reject cardinality-3 StartTask+pause+Complete mixture for %s", op)
			}
			if taskWorkerPauseChannelAllows(t, cancel, taskWorkerPauseOverlapState{
				taskStatus: "LAUNCHING", activeAttempt: "a1", boundProcess: "p1",
				inFlight: []taskWorkerOverlapPacket{
					{op: "StartTask", attempt: "a1", proc: "p2"},
					{op: op, attempt: "a1", proc: "p1"},
				},
			}) {
				t.Fatalf("CancelBindCommit must reject mismatched StartTask process paired with pause packet %s", op)
			}
			if taskWorkerPauseChannelAllows(t, cancel, taskWorkerPauseOverlapState{
				taskStatus: "RUNNING", activeAttempt: "a2", boundProcess: "p1",
				inFlight: []taskWorkerOverlapPacket{{op: op, attempt: "a1", proc: "p1"}},
			}) {
				t.Fatalf("CancelBindCommit must reject cross-attempt pause packet %s", op)
			}
			if taskWorkerPauseChannelAllows(t, cancel, taskWorkerPauseOverlapState{
				taskStatus: "RUNNING", activeAttempt: "a1", boundProcess: "p1",
				inFlight: []taskWorkerOverlapPacket{
					{op: op, attempt: "a1", proc: "p1"},
					{op: "CompleteTask", attempt: "a2", proc: "none"},
				},
			}) {
				t.Fatalf("CancelBindCommit must reject cross-attempt CompleteTask mixed with pause packet %s", op)
			}
		}
		cancelStart := actionBody(t, module, "CancelStart")
		abortSend := actionBody(t, module, "SendWorkerAbort")
		if !strings.Contains(cancelStart, `abortTarget' = [attempt |-> active_attempt, proc |-> bound_process]`) ||
			!strings.Contains(cancel, `THEN pending_releases \cup {active_attempt}`) ||
			!strings.Contains(abortSend, `rpc_inflight' = rpc_inflight \cup {AbortTaskPkt(abortTarget.attempt, abortTarget.proc)}`) {
			t.Fatalf("CancelStart must snapshot the binding, CancelBindCommit must register release, and SendWorkerAbort must emit AbortTask even with a pause packet in flight:\n%s\n%s\n%s", cancelStart, cancel, abortSend)
		}
		if !strings.Contains(immediate, `THEN pending_releases \cup {active_attempt}`) ||
			!strings.Contains(immediate, `THEN rpc_inflight \cup {AbortTaskPkt(active_attempt, bound_process)}`) {
			t.Fatalf("TaskRequestPauseImmediate must register release and emit AbortTask even with a pause packet in flight:\n%s", immediate)
		}
		if !strings.Contains(taskCheckpoint, `\/ /\ ~(task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`) {
			t.Fatalf("TaskHandlePauseCheckpoint must model the stale branch after cancel/immediate pause:\n%s", taskCheckpoint)
		}
		if !strings.Contains(taskCheckpoint, `UNCHANGED <<active_attempt, next_attempt, bound_process, pending_releases,`) {
			t.Fatalf("stale pause checkpoint must preserve lease/release/terminal lanes:\n%s", taskCheckpoint)
		}
		if !strings.Contains(release, `/\ a \in pending_releases`) ||
			!strings.Contains(release, `/\ pending_releases' = pending_releases \ {a}`) ||
			!strings.Contains(release, "rpc_inflight, cancelCommitted, worker_draining>>") {
			t.Fatalf("TaskConfirmRelease must drain pending_releases without waiting for stale pause packets:\n%s", release)
		}
	})

	clusterLive := actionBody(t, module, "ClusterLive_PauseAndTerminalConverge")
	if !strings.Contains(clusterLive, "(graceful_pause_pending) ~> (~graceful_pause_pending)") {
		t.Fatalf("ClusterLive property is missing the handshake convergence conjunct:\n%s", clusterLive)
	}
}

// TestGenerateCompose_TaskWorkerCompletionDuringGracefulPauseRace covers the
// Stage 15 design §3.4 completion-vs-graceful-pause race. CompleteTask is sent
// on an execution-independent RPC context, so same-attempt completion may settle
// the task and register lease release while a graceful pause packet is still in
// flight; the late pause handoff then drains without mutating terminal or lease
// lanes.
func TestGenerateCompose_TaskWorkerCompletionDuringGracefulPauseRace(t *testing.T) {
	t.Parallel()

	module := renderTaskWorkerModule(t)
	emit := actionBody(t, module, "WorkerEmitComplete")
	pauseOps := []string{"PauseTask", "PauseCheckpoint", "PauseCheckpointAck", "PauseHandoffDone", "PauseHandoffFailed"}
	for _, op := range pauseOps {
		packet := []taskWorkerOverlapPacket{{op: op, attempt: "a1", proc: "p1"}}
		if !taskWorkerEmitCompleteChannelAllows(t, emit, true, packet) {
			t.Fatalf("WorkerEmitComplete must admit same-attempt %s while graceful pause is pending:\n%s", op, emit)
		}
		if taskWorkerEmitCompleteChannelAllows(t, emit, false, packet) {
			t.Fatalf("WorkerEmitComplete must require graceful_pause_pending for %s:\n%s", op, emit)
		}
		if taskWorkerEmitCompleteChannelAllows(t, emit, true, []taskWorkerOverlapPacket{{op: op, attempt: "a2", proc: "p1"}}) {
			t.Fatalf("WorkerEmitComplete must reject cross-attempt pause packet %s:\n%s", op, emit)
		}
	}
	if !taskWorkerEmitCompleteChannelAllows(t, emit, false, nil) {
		t.Fatalf("WorkerEmitComplete must still admit an empty channel:\n%s", emit)
	}
	if !taskWorkerEmitCompleteChannelAllows(t, emit, false, []taskWorkerOverlapPacket{{op: "AbortTask", attempt: "a1", proc: "p1"}}) {
		t.Fatalf("WorkerEmitComplete must still admit a matching AbortTask:\n%s", emit)
	}
	if taskWorkerEmitCompleteChannelAllows(t, emit, true, []taskWorkerOverlapPacket{
		{op: "PauseTask", attempt: "a1", proc: "p1"},
		{op: "PauseHandoffDone", attempt: "a1", proc: "p1"},
	}) {
		t.Fatalf("WorkerEmitComplete must bound in-flight pause packets to one canonical packet:\n%s", emit)
	}

	handle := actionBody(t, module, "TaskHandleComplete")
	completionGuard := `(terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`
	if got := strings.Count(handle, completionGuard); got != 6 {
		t.Fatalf("TaskHandleComplete must fence all six terminal/lease transitions, got %d:\n%s", got, handle)
	}
	for _, want := range []string{
		`rpc_inflight' = rpc_inflight \ {CompleteTaskPkt(a)}`,
		`THEN "SUCCEEDED"`,
		`THEN pending_releases \cup {a}`,
		`THEN NONE`,
		`THEN FALSE`,
	} {
		if !strings.Contains(handle, want) {
			t.Fatalf("TaskHandleComplete must settle terminal and lease lanes during graceful pause, missing %q:\n%s", want, handle)
		}
	}
	if strings.Contains(handle, `rpc_inflight' = {}`) {
		t.Fatalf("TaskHandleComplete must drain only CompleteTask and leave the outstanding pause packet:\n%s", handle)
	}

	after := actionBody(t, module, "TaskPauseAfterHandoff")
	if got := strings.Count(after, `task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a`); got != 6 {
		t.Fatalf("TaskPauseAfterHandoff must guard every lease transition on an active pending task, got %d:\n%s", got, after)
	}
	if got := strings.Count(after, `THEN "PAUSING"`); got != 1 {
		t.Fatalf("late PauseHandoffDone after completion must keep PAUSING behind its active-task guard, got %d:\n%s", got, after)
	}
	checkpoint := actionBody(t, module, "TaskHandlePauseCheckpoint")
	if !strings.Contains(checkpoint, `\/ /\ ~(task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`) ||
		!strings.Contains(checkpoint, `UNCHANGED <<active_attempt, next_attempt, bound_process, pending_releases,`) {
		t.Fatalf("late PauseCheckpoint after completion must take the stale branch and preserve terminal/lease lanes:\n%s", checkpoint)
	}
	failed := actionBody(t, module, "TaskPauseHandoffFailed")
	if !strings.Contains(failed, `pending_releases, post_release, terminal_status`) ||
		strings.Contains(failed, `pending_releases' =`) {
		t.Fatalf("late PauseHandoffFailed must preserve terminal and release lanes:\n%s", failed)
	}
	release := actionBody(t, module, "TaskConfirmRelease")
	if !strings.Contains(release, `/\ a \in pending_releases`) ||
		!strings.Contains(release, `/\ pending_releases' = pending_releases \ {a}`) ||
		!strings.Contains(release, "rpc_inflight, cancelCommitted, worker_draining>>") {
		t.Fatalf("TaskConfirmRelease must drain the completion release while a pause packet remains:\n%s", release)
	}
	workerPause := actionBody(t, module, "WorkerHandlePauseTask")
	if !strings.Contains(workerPause, `ELSE IF (p = worker_process /\ [attempt |-> a, proc |-> p] \notin failed_pause_settled)`) ||
		!strings.Contains(workerPause, `THEN (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffDonePkt(a)}`) {
		t.Fatalf("WorkerHandlePauseTask must ack late PauseTask after completion with done:\n%s", workerPause)
	}
}

// taskWorkerEmitCompleteChannelAllows evaluates the rendered WorkerEmitComplete
// channel guard for representative packet sets after asserting every canonical
// disjunct is present in the generated module.
func taskWorkerEmitCompleteChannelAllows(t *testing.T, body string, pausePending bool, packets []taskWorkerOverlapPacket) bool {
	t.Helper()
	for _, want := range []string{
		`rpc_inflight = {}`,
		`pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p`,
		`graceful_pause_pending /\ [attempt |-> a, proc |-> p] \in worker_active`,
		`Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :`,
		`pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",`,
		`"PauseHandoffDone", "PauseHandoffFailed"}`,
		`pkt.attempt = a))`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("WorkerEmitComplete is missing canonical completion-channel guard %q:\n%s", want, body)
		}
	}
	if len(packets) == 0 {
		return true
	}
	allAbort := true
	for _, pkt := range packets {
		if pkt.op != "AbortTask" || pkt.attempt != "a1" || pkt.proc != "p1" {
			allAbort = false
		}
	}
	if allAbort {
		return true
	}
	if !pausePending || len(packets) != 1 || packets[0].attempt != "a1" {
		return false
	}
	switch packets[0].op {
	case "PauseTask", "PauseCheckpoint", "PauseCheckpointAck", "PauseHandoffDone", "PauseHandoffFailed":
		return true
	default:
		return false
	}
}

type taskWorkerOverlapPacket struct {
	op      string
	attempt string
	proc    string
}

type taskWorkerPauseOverlapState struct {
	taskStatus      string
	activeAttempt   string
	boundProcess    string
	postRelease     string
	terminalStatus  string
	inFlight        []taskWorkerOverlapPacket
	pendingReleases map[string]bool
}

// taskWorkerPauseChannelAllows evaluates the generated canonical channel guard
// for a representative TaskActor state. It parses the allowed callback/pause
// operation set from the rendered action body instead of duplicating it.
func taskWorkerPauseChannelAllows(t *testing.T, body string, state taskWorkerPauseOverlapState) bool {
	t.Helper()
	guard := strings.Index(body, `rpc_inflight = {}`)
	if guard < 0 {
		t.Fatalf("action body has no empty-channel or matching-packet guard:\n%s", body)
	}
	allowlists := parseTaskWorkerOpAllowlists(t, body[guard:])
	if len(allowlists) != 3 && len(allowlists) != 4 {
		t.Fatalf("action body has %d operation allowlists, want 3 or 4:\n%s", len(allowlists), body)
	}
	if len(allowlists[2]) != len(allowlists[1]) {
		t.Fatalf("StartTask+pause allowlist must match the pause packet allowlist:\n%s", body)
	}
	for op := range allowlists[1] {
		if !allowlists[2][op] {
			t.Fatalf("StartTask+pause allowlist is missing %q", op)
		}
	}
	if len(state.inFlight) == 0 {
		return true
	}
	callbacks := allowlists[0]
	allCallbacks := true
	for _, pkt := range state.inFlight {
		if pkt.op == "StartTask" {
			if pkt.attempt == state.activeAttempt && pkt.proc == state.boundProcess {
				continue
			}
			allCallbacks = false
			continue
		}
		if !callbacks[pkt.op] || pkt.attempt != state.activeAttempt {
			allCallbacks = false
		}
	}
	if allCallbacks {
		return true
	}
	if len(state.inFlight) > 2 {
		return false
	}
	pausePackets := 0
	completePackets := 0
	startPackets := 0
	for _, pkt := range state.inFlight {
		if pkt.attempt != state.activeAttempt {
			return false
		}
		switch {
		case pkt.op == "StartTask":
			if pkt.proc != state.boundProcess {
				return false
			}
			startPackets++
		case pkt.op == "CompleteTask":
			completePackets++
		case allowlists[1][pkt.op]:
			pausePackets++
		default:
			return false
		}
	}
	if len(state.inFlight) == 1 {
		return pausePackets == 1 || completePackets == 1
	}
	return (pausePackets == 1 && completePackets == 1) ||
		(startPackets == 1 && pausePackets == 1)
}

func parseTaskWorkerOpAllowlists(t *testing.T, body string) []map[string]bool {
	t.Helper()
	var allowlists []map[string]bool
	rest := body
	for {
		start := strings.Index(rest, `pkt.op \in {`)
		if start < 0 {
			return allowlists
		}
		rest = rest[start+len(`pkt.op \in {`):]
		end := strings.Index(rest, "}")
		if end < 0 {
			t.Fatalf("action body has an unterminated operation allowlist:\n%s", body)
		}
		allowed := map[string]bool{}
		for _, raw := range strings.Split(rest[:end], ",") {
			op := strings.Trim(strings.TrimSpace(raw), `"`)
			if op != "" {
				allowed[op] = true
			}
		}
		allowlists = append(allowlists, allowed)
		rest = rest[end+1:]
	}
}

// TestGenerateCompose_TaskWorkerDropCompletedDedupMutationIsReachable proves
// the ordinary admission guard does not mask the Slice 261 F2 single-guard
// mutation: removing only worker_completed from WorkerAcceptStartTask admits an
// ordinary post-completion replay and violates ClusterInv_AtMostOneLiveAttempt,
// while the authorized failed-pause replay remains one-shot.
func TestGenerateCompose_TaskWorkerDropCompletedDedupMutationIsReachable(t *testing.T) {
	t.Parallel()

	module := renderTaskWorkerModule(t)
	accept := actionBody(t, module, "WorkerAcceptStartTask")
	completedGuard := `/\ [attempt |-> a, proc |-> p] \notin worker_completed`
	if strings.Count(accept, completedGuard) != 1 {
		t.Fatalf("WorkerAcceptStartTask must contain exactly one worker_completed guard:\n%s", accept)
	}
	mutated := strings.Replace(accept, completedGuard, "", 1)
	if mutated == accept {
		t.Fatalf("DropCompletedDedup mutation did not change WorkerAcceptStartTask")
	}
	state := taskWorkerAdmissionState{
		startInflight: true,
		procMatches:   true,
		cardinality0:  true,
		completed:     true,
		execCount:     1,
	}
	if taskWorkerAdmissionAllows(t, accept, state) {
		t.Fatalf("original WorkerAcceptStartTask must absorb an ordinary post-completion replay:\n%s", accept)
	}
	if !taskWorkerAdmissionAllows(t, mutated, state) {
		t.Fatalf("DropCompletedDedup mutation must admit an ordinary post-completion replay:\n%s", mutated)
	}
	afterReplayActive := true
	afterReplayCompleted := state.completed
	afterReplayExec := state.execCount + 1
	inv := actionBody(t, module, "ClusterInv_AtMostOneLiveAttempt")
	if !strings.Contains(inv, `worker_active \cap worker_completed = {}`) ||
		!strings.Contains(inv, `(exec_count[a] = 2) =>`) {
		t.Fatalf("ClusterInv_AtMostOneLiveAttempt must reject both disjointness and missing replay evidence:\n%s", inv)
	}
	if !afterReplayActive || !afterReplayCompleted {
		t.Fatalf("mutated ordinary replay must leave the attempt both active and completed")
	}
	if afterReplayExec != 2 || state.settled {
		t.Fatalf("mutated ordinary replay must yield exec_count=2 without failed_pause_settled evidence: exec=%d settled=%v", afterReplayExec, state.settled)
	}
	authorized := taskWorkerAdmissionState{
		startInflight: true,
		procMatches:   true,
		cardinality0:  true,
		settled:       true,
		execCount:     1,
	}
	if !taskWorkerAdmissionAllows(t, accept, authorized) {
		t.Fatalf("WorkerAcceptStartTask must admit the recorded failed-pause replay once:\n%s", accept)
	}
	authorized.execCount = 2
	if taskWorkerAdmissionAllows(t, accept, authorized) {
		t.Fatalf("WorkerAcceptStartTask must reject a second failed-pause replay at exec_count=2:\n%s", accept)
	}
	fresh := taskWorkerAdmissionState{startInflight: true, procMatches: true, cardinality0: true}
	pendingCancel := fresh
	pendingCancel.pendingLiveCancel = true
	if taskWorkerAdmissionAllows(t, accept, pendingCancel) {
		t.Fatalf("WorkerAcceptStartTask must reject a start while a live cancel snapshot is pending:\n%s", accept)
	}
	lateAfterCancel := fresh
	if !taskWorkerAdmissionAllows(t, accept, lateAfterCancel) {
		t.Fatalf("WorkerAcceptStartTask must locally reserve a delayed StartTask after a committed cancellation:\n%s", accept)
	}
	stopped := fresh
	stopped.estopped = true
	if taskWorkerAdmissionAllows(t, accept, stopped) {
		t.Fatalf("WorkerAcceptStartTask must reject a start after E-Stop:\n%s", accept)
	}
}

type taskWorkerAdmissionState struct {
	startInflight     bool
	procMatches       bool
	active            bool
	completed         bool
	cardinality0      bool
	settled           bool
	execCount         int
	pendingLiveCancel bool
	estopped          bool
	draining          bool
}

func taskWorkerAdmissionAllows(t *testing.T, body string, state taskWorkerAdmissionState) bool {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "rpc_inflight'") {
			break
		}
		if !strings.HasPrefix(trimmed, "/\\ ") {
			continue
		}
		clause := strings.TrimSpace(strings.TrimPrefix(trimmed, "/\\ "))
		if strings.HasPrefix(clause, "WorkerAcceptStartTask") {
			continue
		}
		ok := false
		switch clause {
		case `StartTaskPkt(a, p) \in rpc_inflight`:
			ok = state.startInflight
		case `p = worker_process`:
			ok = state.procMatches
		case `[attempt |-> a, proc |-> p] \notin worker_active`:
			ok = !state.active
		case `[attempt |-> a, proc |-> p] \notin worker_completed`:
			ok = !state.completed
		case `Cardinality(worker_active) = 0`:
			ok = state.cardinality0
		case `NotLiveCancelPending`:
			ok = !state.pendingLiveCancel
		case `estopIssued = FALSE`:
			ok = !state.estopped
		case `~worker_draining`:
			ok = !state.draining
		case `(([attempt |-> a, proc |-> p] \in failed_pause_settled) => (exec_count[a] = 1))`:
			ok = !state.settled || state.execCount == 1
		default:
			t.Fatalf("unexpected WorkerAcceptStartTask guard clause %q:\n%s", clause, body)
		}
		if !ok {
			return false
		}
	}
	return true
}

// TestGenerateCompose_TaskWorkerRejectsNoncanonicalTopologySets proves the
// frozen task_worker pattern requires exact {a1,a2} and {p1,p2} finite sets,
// order-insensitively, while rejecting missing, renamed, extra, or duplicate
// elements instead of emitting an invalid TLA+/cfg pair.
func TestGenerateCompose_TaskWorkerRejectsNoncanonicalTopologySets(t *testing.T) {
	t.Parallel()

	const attemptsLine = "//tla:model_set Attempts = {a1, a2}"
	const processesLine = "//tla:model_set Processes = {p1, p2}"
	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{
			name: "missing attempt element",
			old:  attemptsLine,
			new:  "//tla:model_set Attempts = {a1}",
			want: "Attempts for pattern task_worker must declare exactly {a1, a2}, got {a1}",
		},
		{
			name: "missing process element",
			old:  processesLine,
			new:  "//tla:model_set Processes = {p2}",
			want: "Processes for pattern task_worker must declare exactly {p1, p2}, got {p2}",
		},
		{
			name: "renamed attempt element",
			old:  attemptsLine,
			new:  "//tla:model_set Attempts = {a1, a9}",
			want: "Attempts for pattern task_worker must declare exactly {a1, a2}, got {a1, a9}",
		},
		{
			name: "renamed process element",
			old:  processesLine,
			new:  "//tla:model_set Processes = {p3, p2}",
			want: "Processes for pattern task_worker must declare exactly {p1, p2}, got {p3, p2}",
		},
		{
			name: "extra attempt element",
			old:  attemptsLine,
			new:  "//tla:model_set Attempts = {a1, a2, a3}",
			want: "Attempts for pattern task_worker must declare exactly {a1, a2}, got {a1, a2, a3}",
		},
		{
			name: "duplicate attempt element",
			old:  attemptsLine,
			new:  "//tla:model_set Attempts = {a1, a1}",
			want: "Attempts for pattern task_worker must declare exactly {a1, a2}, got {a1, a1}",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, tc.old, tc.new)
			err := taskWorkerComposeError(t, path)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		old  string
		new  string
	}{
		{name: "reversed attempt declaration", old: attemptsLine, new: "//tla:model_set Attempts = {a2, a1}"},
		{name: "reversed process declaration", old: processesLine, new: "//tla:model_set Processes = {p2, p1}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, tc.old, tc.new)
			unit, err := specgen.ParseComposeFile(path)
			if err != nil {
				t.Fatalf("ParseComposeFile(%s): %v", tc.name, err)
			}
			if _, _, err := specgen.GenerateCompose(unit); err != nil {
				t.Fatalf("GenerateCompose(%s): %v", tc.name, err)
			}
		})
	}
}

// TestGenerateCompose_TaskWorkerRejectsCustomTemporalAsInvariant proves custom
// cfg obligations cannot smuggle in a temporal formula or unknown operator.
func TestGenerateCompose_TaskWorkerRejectsCustomTemporalAsInvariant(t *testing.T) {
	t.Parallel()

	const replyLine = "//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}"
	cases := []struct {
		name string
		line string
		want string
	}{
		{
			name: "temporal formula as invariant",
			line: "//tla:invariant ClusterLive_PauseAndTerminalConverge\n" + replyLine,
			want: "temporal formula",
		},
		{
			name: "unknown operator as invariant",
			line: "//tla:invariant MissingOperator\n" + replyLine,
			want: "not defined by the emitted module",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, replyLine, tc.line)
			err := taskWorkerComposeError(t, path)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateCompose_TaskWorkerStaleProcessAndFencedCallbackIsolation proves
// stale-process rejection, terminal fencing, and cancel abort emission.
func TestGenerateCompose_TaskWorkerStaleProcessAndFencedCallbackIsolation(t *testing.T) {
	t.Parallel()

	module := renderTaskWorkerModule(t)
	accept := actionBody(t, module, "WorkerAcceptStartTask")
	if !strings.Contains(accept, "p = worker_process") {
		t.Fatalf("WorkerAcceptStartTask must require p = worker_process:\n%s", accept)
	}
	reject := actionBody(t, module, "WorkerRejectStaleStartTask")
	for _, forbidden := range []string{"exec_count'", "failed_pause_settled'", "worker_active'"} {
		if strings.Contains(reject, forbidden) {
			t.Fatalf("WorkerRejectStaleStartTask must not modify %s:\n%s", forbidden, reject)
		}
	}
	for _, name := range []string{"TaskHandleComplete", "TaskHandleCheckpoint", "TaskHandleWaitHuman"} {
		body := actionBody(t, module, name)
		if !strings.Contains(body, "active_attempt = a") {
			t.Fatalf("%s must require active_attempt = a:\n%s", name, body)
		}
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, `/\`) || !strings.Contains(trimmed, "' =") {
				continue
			}
			if strings.Contains(trimmed, "rpc_inflight' =") {
				continue
			}
			if !strings.Contains(trimmed, `IF (terminal_status = "none"`) {
				t.Fatalf("%s writes task state when terminal_status # none: %q", name, trimmed)
			}
		}
	}
	cancel := actionBody(t, module, "CancelBindCommit")
	for _, want := range []string{
		"active_attempt # NONE",
		"pending_releases' = IF active_attempt # NONE",
		`abortTarget' = [attempt |-> active_attempt, proc |-> bound_process]`,
	} {
		if !strings.Contains(cancel, want) {
			t.Fatalf("CancelBindCommit is missing %q:\n%s", want, cancel)
		}
	}
	abortSend := actionBody(t, module, "SendWorkerAbort")
	for _, want := range []string{
		`terminal_status = "CANCELED"`,
		`AbortTaskPkt(abortTarget.attempt, abortTarget.proc)`,
		`rpc_inflight' = rpc_inflight \cup {AbortTaskPkt(abortTarget.attempt, abortTarget.proc)}`,
	} {
		if !strings.Contains(abortSend, want) {
			t.Fatalf("SendWorkerAbort is missing %q:\n%s", want, abortSend)
		}
	}
	t.Run("stale_attempt_pause_failure_preserves_newer_pending", func(t *testing.T) {
		failed := actionBody(t, module, "TaskPauseHandoffFailed")
		if !strings.Contains(failed, `graceful_pause_pending' = IF (graceful_pause_pending /\ active_attempt = a)`) {
			t.Fatalf("TaskPauseHandoffFailed must scope pending cleanup to active_attempt = a:\n%s", failed)
		}
		for _, forbidden := range []string{"pending_releases' =", "post_release' =", "active_attempt' =", "bound_process' ="} {
			if strings.Contains(failed, forbidden) {
				t.Fatalf("stale pause failure must not mutate lease lane %s:\n%s", forbidden, failed)
			}
		}
		dead := actionBody(t, module, "TaskOnWorkerDead")
		if !strings.Contains(dead, `graceful_pause_pending' = FALSE`) {
			t.Fatalf("TaskOnWorkerDead must clear the dead attempt's pending handshake:\n%s", dead)
		}
		req := actionBody(t, module, "ControllerRequestGracefulPause")
		if !strings.Contains(req, "PauseTaskPkt(active_attempt, bound_process)") {
			t.Fatalf("ControllerRequestGracefulPause must bind its packet to the active attempt:\n%s", req)
		}
	})
}

// TestGenerateCompose_TaskWorkerSymbolCollisionAndIdentifierInjectionBlocked
// proves generated symbol collisions and malformed module identifiers fail
// closed.
func TestGenerateCompose_TaskWorkerSymbolCollisionAndIdentifierInjectionBlocked(t *testing.T) {
	t.Parallel()

	const replyLine = "//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}"
	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{
			name: "model set shadows Init",
			old:  replyLine,
			new:  "//tla:model_set Init = {x}\n" + replyLine,
			want: "collides with a generated module symbol",
		},
		{
			name: "invalid module identifier",
			old:  "name=TaskWorkerCluster",
			new:  "name=Bad-Name",
			want: "not a valid TLA+ module identifier",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskWorkerFixtureDir, taskWorkerCompose, tc.old, tc.new)
			err := taskWorkerComposeError(t, path)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateTLA_SingleFlightPinArgumentLimitCovers64And65Boundary locks in
// the explicit single-flight TLA argument-slot ceiling: 64 PinID bindings are
// representable, while 65 fails closed with the method name, actual pin count
// and supported limit instead of silently truncating generated slots.
func TestGenerateTLA_SingleFlightPinArgumentLimitCovers64And65Boundary(t *testing.T) {
	t.Parallel()

	buildSpec := func(pins int) string {
		var b strings.Builder
		b.WriteString("package pins\n\nimport \"github.com/lonegunmanb/sofa/nib/actorspec\"\n\n")
		b.WriteString("//sofa:actor name=PinsActor type=PinsActor package=pins domain_type=PinsDomain\n")
		b.WriteString("//tla:model_set Tickets = {t1, t2}\n")
		b.WriteString("//tla:bound MaxQueue = 2\n\n")
		b.WriteString("type PinRequest struct{}\n")
		b.WriteString("type PinResponse struct{ OK bool }\n")
		b.WriteString("type PinCtrl struct {\n")
		b.WriteString("\tQueue []string `tla:\"kind=Seq, elem=TicketID, desc=queue\" json:\"queue,omitempty\"`\n")
		b.WriteString("}\n")
		b.WriteString("type PinsDomain interface{ actorspec.Domain }\n")
		b.WriteString("type PinsEffects interface{ actorspec.Effects }\n\n")
		b.WriteString("//sofa:rpc method=PinAll req=PinRequest resp=PinResponse\n")
		b.WriteString("func OnPinAll(s *actorspec.Ctx, ctrl *PinCtrl, dom PinsDomain, fx PinsEffects, req PinRequest) PinResponse {\n")
		b.WriteString("\ts.SingleFlight()\n")
		b.WriteString("\ts.Require(len(ctrl.Queue) > 0)\n")
		for i := 0; i < pins; i++ {
			b.WriteString("\tp")
			b.WriteString(strconv.Itoa(i))
			b.WriteString(" := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))\n")
		}
		for i := 0; i < pins; i++ {
			b.WriteString("\t_ = p")
			b.WriteString(strconv.Itoa(i))
			b.WriteString("\n")
		}
		b.WriteString("\treturn PinResponse{OK: true}\n")
		b.WriteString("}\n")
		return b.String()
	}

	for _, tc := range []struct {
		name    string
		pins    int
		wantErr bool
	}{
		{name: "64 slots accepted", pins: 64},
		{name: "65 slots rejected", pins: 65, wantErr: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := newTempGoModule(t)
			if err := os.WriteFile(filepath.Join(dir, "spec.go"), []byte(buildSpec(tc.pins)), 0o600); err != nil {
				t.Fatalf("write spec: %v", err)
			}
			ir, issues, err := specgen.Check(dir)
			if err != nil {
				t.Fatalf("specgen.Check: %v", err)
			}
			if len(issues) != 0 {
				t.Fatalf("pin fixture must be finding-free, got %v", issues)
			}
			module, _, err := specgen.GenerateTLA(ir)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("GenerateTLA accepted %d pins; want explicit limit error", tc.pins)
				}
				for _, want := range []string{"PinAll", strconv.Itoa(tc.pins), "64"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q must mention %q", err.Error(), want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("GenerateTLA(%d pins): %v", tc.pins, err)
			}
			text := string(module)
			if !strings.Contains(text, "sf_pin_all_arg64") || strings.Contains(text, "sf_pin_all_arg65") {
				t.Fatalf("64-pin module must emit slots 1..64 and no slot 65")
			}
		})
	}
}
