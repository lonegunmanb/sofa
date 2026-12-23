//go:build formal

package tla

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	issue156MaxDistinctStates = 400000
	issue156NoWorkerLeak      = "ClusterInv_CanceledTaskNeverLeaksUnabortedWorker"
	issue156CanceledTerminal  = "ClusterInv_CanceledTerminalNeverOverwritten"
	issue156HarnessFirst      = "ClusterInv_EStopHarnessFirst"
	issue156CleanupAfterKill  = "ClusterInv_EStopCleanupAfterHarness"
	issue156EventuallyAborted = "ClusterLive_CanceledWorkerEventuallyAborted"

	issue156LiveTarget = `[attempt |-> active_attempt, proc |-> bound_process]`
)

func renderIssue156TaskWorkerCluster(t *testing.T) (string, string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	if name != "TaskWorkerCluster" {
		t.Fatalf("compose module name = %q, want TaskWorkerCluster", name)
	}
	return root, name, tla, cfg
}

func TestFormal_Issue156TaskWorkerCancelAbortPositiveAndStateBudget(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	for ext, generated := range map[string][]byte{".tla": tla, ".cfg": cfg} {
		path := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir), name+ext)
		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !bytes.Equal(bytes.ReplaceAll(committed, []byte("\r\n"), []byte("\n")),
			bytes.ReplaceAll(generated, []byte("\r\n"), []byte("\n"))) {
			t.Fatalf("committed %s drifted from generator output; regenerate with sofa-spec-gen", path)
		}
	}

	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath))
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("LoadLock(%s): %v", lockPath, err)
	}
	models := []tlcrunner.ModelArtifact{{Name: name, TLA: tla, CFG: cfg}}
	if err := tlcrunner.CheckModelDrift(models, lock, lockPath); err != nil {
		t.Fatal(err)
	}
	states := lock.Models[name].DistinctStates
	if states <= 0 || states > issue156MaxDistinctStates {
		t.Fatalf("lock distinct_states = %d, want 0 < states <= %d", states, issue156MaxDistinctStates)
	}
	t.Logf("%s: generated artifacts match %s, distinct_states=%d", name, tlcrunner.LockRelPath, states)

	t.Run("TLC", func(t *testing.T) {
		if _, ok := stageProofMatchesLock(root, name, tla, cfg); ok {
			t.Log("matched pinned TLC proof; set SOFA_TLA_FORCE=1 to rerun")
			return
		}
		requireStage13Prereqs(t)
		result := runStage13TLC(t, root, name, tla, cfg)
		if result.ExitCode != 0 {
			t.Fatalf("positive model failed with exit %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
		}
		if result.DistinctStates != states {
			t.Fatalf("TLC distinct_states = %d, want %d from %s", result.DistinctStates, states, lockPath)
		}
	})
}

// Enable each control when the model defines its obligation. A missing CFG
// entry after that point would leave the positive model unprotected.
func requireIssue156Obligation(t *testing.T, tla, cfg []byte, obligation string) {
	t.Helper()
	if !bytes.Contains(tla, []byte("\n"+obligation+" ==")) {
		t.Fatalf("generated TaskWorkerCluster.tla is missing obligation %s", obligation)
	}
	if !strings.Contains("\n"+string(cfg), "\n  "+obligation+"\n") {
		t.Fatalf("generated TaskWorkerCluster.cfg does not check %s", obligation)
	}
}

func assertIssue156SafetyCounterexample(t *testing.T, root, name string, mutant []byte, invariant string) string {
	t.Helper()
	cfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\n  " + invariant + "\n")
	result := runStage13TLC(t, root, name, mutant, cfg)
	return assertStage13Violated(t, result, "Invariant "+invariant+" is violated")
}

// mutateIssue156Action scopes each edit to one generated action. Generated
// action blocks start at column one and are separated by a blank line.
func mutateIssue156Action(t *testing.T, tla []byte, signature string, mutate func([]byte) []byte) []byte {
	t.Helper()
	header := "\n" + signature + " ==\n"
	text := string(tla)
	if count := strings.Count(text, header); count != 1 {
		t.Fatalf("expected one %s action, found %d", signature, count)
	}
	before, rest, _ := strings.Cut(text, header)
	body, after, ok := strings.Cut(rest, "\n\n")
	if !ok {
		t.Fatalf("missing action terminator after %s", signature)
	}
	return []byte(before + header + string(mutate([]byte(body+"\n"))) + "\n" + after)
}

func assertIssue156TraceOrder(t *testing.T, trace string, actions ...string) {
	t.Helper()
	remain := actions
	for _, line := range strings.Split(trace, "\n") {
		if len(remain) == 0 {
			return
		}
		if !strings.HasPrefix(line, "State ") && !strings.HasPrefix(line, "Back to state ") {
			continue
		}
		_, label, ok := strings.Cut(line, ": <")
		if ok && (strings.HasPrefix(label, remain[0]+" ") || strings.HasPrefix(label, remain[0]+"(")) {
			remain = remain[1:]
		}
	}
	if len(remain) != 0 {
		t.Fatalf("counterexample must traverse %v in order, missing %v:\n%s", actions, remain, trace)
	}
}

func mutateIssue156CancelTarget(t *testing.T, tla []byte, snapshotGuard, target string) []byte {
	t.Helper()
	return mutateIssue156Action(t, tla, "CancelBindCommit", func(body []byte) []byte {
		// Change the dispatch intent without touching any cancellation witness.
		const capture = "    /\\ abortTarget' = "
		body = replaceStage13Once(t, body, capture+issue156LiveTarget+"\n", capture+target+"\n")
		guards := "    /\\ " + snapshotGuard + "\n    /\\ " + issue156LiveTarget + " \\in worker_active\n"
		return append([]byte(guards), body...)
	})
}

// F1 (s263 QC-004): commit the cancellation and clear its lease as usual,
// but save the cleared binding as the abort target for an already bound task.
func TestFormal_Issue156CancelAbortClearsLeaseBeforeCaptureNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156NoWorkerLeak)
	mutant := mutateIssue156CancelTarget(t, tla, `cancelSnapshotAttempt # NONE`, `[attempt |-> NONE, proc |-> NONE]`)
	requireStage13Prereqs(t)
	trace := assertIssue156SafetyCounterexample(t, root, name, mutant, issue156NoWorkerLeak)
	assertIssue156TraceOrder(t, trace, "TaskBindAndDispatch", "CancelStart", "CancelBindCommit")
	assertIssue156TraceOrder(t, trace, "TaskBindAndDispatch", "WorkerAcceptStartTask", "CancelBindCommit")
}

// F2 (s263 QC-010): capture an empty snapshot, admit and start an attempt,
// then commit Cancel using only that snapshot to choose the abort target.
func TestFormal_Issue156CancelAbortUsesStaleSnapshotNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156NoWorkerLeak)
	mutant := mutateIssue156CancelTarget(t, tla, `cancelSnapshotAttempt = NONE /\ cancelSnapshotProcess = NONE`,
		`[attempt |-> cancelSnapshotAttempt, proc |-> cancelSnapshotProcess]`)
	mutant = mutateIssue156Action(t, mutant, "CancelStart", func(body []byte) []byte {
		return append([]byte("    /\\ next_attempt = \"a1\"\n"), body...)
	})
	requireStage13Prereqs(t)
	trace := assertIssue156SafetyCounterexample(t, root, name, mutant, issue156NoWorkerLeak)
	assertIssue156TraceOrder(t, trace, "CancelStart", "TaskBindAndDispatch", "WorkerAcceptStartTask",
		"WorkerEmitStartExecution", "TaskHandleStartExecution", "CancelBindCommit")
}

// F3: consume a CompleteTask callback emitted before cancellation and let
// it change the published status while retaining the cancellation witness.
func TestFormal_Issue156CancelAbortLateCompleteOverwritesCanceledNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156CanceledTerminal)
	const completeStatus = `    /\ task_status' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "SUCCEEDED"
        ELSE task_status
`
	mutant := mutateIssue156Action(t, tla, "WorkerEmitComplete(a, p)", func(body []byte) []byte {
		return append([]byte("    /\\ terminal_status = \"none\"\n"), body...)
	})
	mutant = mutateIssue156Action(t, mutant, "TaskHandleComplete(a)", func(body []byte) []byte {
		return replaceStage13Once(t, body, completeStatus, `    /\ task_status' = IF terminal_status = "CANCELED"
        THEN "SUCCEEDED"
        ELSE IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
            THEN "SUCCEEDED"
            ELSE task_status
`)
	})
	requireStage13Prereqs(t)
	trace := assertIssue156SafetyCounterexample(t, root, name, mutant, issue156CanceledTerminal)
	assertIssue156TraceOrder(t, trace, "WorkerEmitComplete", "CancelBindCommit", "TaskHandleComplete")
	assertStage13TraceContains(t, trace, `task_status = "SUCCEEDED"`, `terminal_status = "CANCELED"`)
}

// F4: E-Stop fences the worker but leaves a live harness running when
// container cleanup is blocked.
func TestFormal_Issue156CancelAbortEStopWaitsForContainerCleanupNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156HarnessFirst)
	mutant := mutateIssue156Action(t, tla, "WorkerEmergencyStop", func(body []byte) []byte {
		return replaceStage13Once(t, body, "    /\\ harnessAlive' = FALSE\n",
			"    /\\ harnessAlive' = IF containerCleanupBlocked THEN harnessAlive ELSE FALSE\n")
	})
	requireStage13Prereqs(t)
	trace := assertIssue156SafetyCounterexample(t, root, name, mutant, issue156HarnessFirst)
	assertStage13TraceContains(t, trace, "WorkerEmergencyStop", "containerCleanupBlocked = TRUE", "harnessAlive = TRUE")
}

func issue156UnchangedExceptNetwork(t *testing.T, tla []byte) string {
	t.Helper()
	_, rest, ok := strings.Cut(string(tla), "\nvars == <<")
	if !ok {
		t.Fatal("generated TaskWorkerCluster.tla has no vars tuple")
	}
	tuple, _, ok := strings.Cut(rest, ">>")
	if !ok {
		t.Fatal("generated TaskWorkerCluster.tla has an unterminated vars tuple")
	}
	var keep []string
	found := 0
	for _, field := range strings.Split(tuple, ",") {
		name := strings.TrimSpace(field)
		if name == "rpc_inflight" {
			found++
			continue
		}
		keep = append(keep, name)
	}
	if found != 1 {
		t.Fatalf("expected one rpc_inflight in vars tuple, found %d", found)
	}
	return "UNCHANGED <<" + strings.Join(keep, ", ") + ">>"
}

func mutateIssue156DropAbort(t *testing.T, tla []byte) []byte {
	t.Helper()
	const consume = `    /\ AbortTaskPkt(a, p) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {AbortTaskPkt(a, p)}
`
	unchanged := issue156UnchangedExceptNetwork(t, tla)
	return mutateIssue156Action(t, tla, "WorkerHandleAbort(a, p)", func(body []byte) []byte {
		effects, ok := strings.CutPrefix(string(body), consume)
		if !ok {
			t.Fatal("WorkerHandleAbort must start by consuming exactly one AbortTaskPkt(a, p)")
		}
		// The enabled receive consumes the packet on both paths. A drop
		// after cancellation freezes every variable except rpc_inflight.
		indented := "           " + strings.ReplaceAll(strings.TrimSuffix(effects, "\n"), "\n", "\n           ")
		return []byte(consume + `    /\ IF terminal_status = "CANCELED"` + "\n" +
			"       THEN " + unchanged + "\n       ELSE\n" + indented + "\n")
	})
}

// F5: the wire consumes a canceled attempt's AbortTask packet without
// applying it. The delivery action still takes a step under Spec's fairness.
func TestFormal_Issue156CancelAbortDroppedDeliveryNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156EventuallyAborted)
	mutant := mutateIssue156DropAbort(t, tla)
	// Exclude the competing immediate-pause abort so the only AbortTask packet
	// is the Cancel handler's forwarded SendWorkerAbort packet.
	mutant = mutateIssue156Action(t, mutant, "TaskRequestPauseImmediate", func(body []byte) []byte {
		return append([]byte("    /\\ FALSE\n"), body...)
	})
	// TLC may report an unnamed temporal violation. Checking one property
	// isolates the liveness failure from the leak invariant.
	isolatedCfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\nPROPERTIES\n  " + issue156EventuallyAborted + "\n")
	requireStage13Prereqs(t)
	result := runStage13TLC(t, root, name, mutant, isolatedCfg)
	trace := assertStage13Violated(t, result, "Temporal properties were violated")
	assertIssue156TraceOrder(t, trace, "CancelBindCommit", "SendWorkerAbort", "WorkerHandleAbort")
	assertStage13TraceContains(t, trace, `terminal_status = "CANCELED"`, "harnessAlive = TRUE",
		"cancelCommitted = TRUE", `op |-> "AbortTask"`)
}

func injectIssue156Witness(t *testing.T, tla []byte, body string) []byte {
	t.Helper()
	module := string(tla)
	const terminator = "\n===="
	index := strings.LastIndex(module, terminator)
	if index < 0 {
		t.Fatal("generated TaskWorkerCluster.tla has no closing ==== marker")
	}
	witness := "\nWitness ==\n    ~(TRUE\n" + body + ")\n"
	return []byte(module[:index] + witness + module[index:])
}

// restrictIssue156CancelStartToQueued narrows CancelStart to the QUEUED branch
// so the ordered witness cannot take the Bind-first path. This only removes
// transitions; reachability under the restriction is reachability in the
// unmodified generated model.
func restrictIssue156CancelStartToQueued(t *testing.T, tla []byte) []byte {
	t.Helper()
	return mutateIssue156Action(t, tla, "CancelStart", func(body []byte) []byte {
		return append([]byte("    /\\ task_status = \"QUEUED\"\n"), body...)
	})
}

// restrictIssue156CheckpointToRunning forces the checkpoint callback to be
// emitted while RUNNING so immediate pause is witnessed with it in flight.
func restrictIssue156CheckpointToRunning(t *testing.T, tla []byte) []byte {
	t.Helper()
	return mutateIssue156Action(t, tla, "WorkerEmitCheckpoint(a, p)", func(body []byte) []byte {
		return append([]byte("    /\\ task_status = \"RUNNING\"\n"), body...)
	})
}

func assertIssue156WitnessReached(t *testing.T, root, name string, tla []byte, body string, actions ...string) string {
	t.Helper()
	witness := injectIssue156Witness(t, tla, body)
	cfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\n  Witness\n")
	result := runStage13TLC(t, root, name, witness, cfg)
	trace := assertStage13Violated(t, result, "Invariant Witness is violated")
	assertIssue156TraceOrder(t, trace, actions...)
	return trace
}

// QC-001: a committed cancellation with a captured live abort target must not
// satisfy the liveness obligation by silently skipping SendWorkerAbort.
func TestFormal_Issue156CancelAbortSuppressedForwardingNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156EventuallyAborted)
	mutant := mutateIssue156Action(t, tla, "SendWorkerAbort", func(body []byte) []byte {
		return append([]byte("    /\\ abortTarget = IdleAbort\n"), body...)
	})
	mutant = mutateIssue156Action(t, mutant, "CancelStart", func(body []byte) []byte {
		return append([]byte("    /\\ task_status = \"RUNNING\"\n"), body...)
	})
	isolatedCfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\nPROPERTIES\n  " + issue156EventuallyAborted + "\n")
	requireStage13Prereqs(t)
	result := runStage13TLC(t, root, name, mutant, isolatedCfg)
	trace := assertStage13Violated(t, result, "Temporal properties were violated")
	assertIssue156TraceOrder(t, trace, "WorkerAcceptStartTask", "TaskHandleStartExecution", "CancelStart", "CancelBindCommit")
	assertStage13TraceContains(t, trace, `task_status = "CANCELED"`, "harnessAlive = TRUE")
	if strings.Contains(trace, "SendWorkerAbort") {
		t.Fatalf("suppressed forwarding trace must not execute SendWorkerAbort:\n%s", trace)
	}
}

// QC-002: CancelStart must remain reachable after bind while StartTask or a
// graceful pause is in flight, and while a checkpoint callback is pending.
func TestFormal_Issue156CancelAbortCancelStartReachableDuringInFlightControl(t *testing.T) {
	t.Parallel()
	root, name, tla, _ := renderIssue156TaskWorkerCluster(t)
	requireStage13Prereqs(t)
	t.Run("cancel_after_bind_with_start_and_pause_in_flight", func(t *testing.T) {
		body := `        /\ terminal_status = "none"
        /\ task_status = "LAUNCHING"
        /\ active_attempt = "a1"
        /\ bound_process = "p1"
        /\ graceful_pause_pending = TRUE
        /\ StartTaskPkt("a1", "p1") \in rpc_inflight
        /\ PauseTaskPkt("a1", "p1") \in rpc_inflight
        /\ abortTarget = [attempt |-> "a1", proc |-> "p1"]`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"TaskBindAndDispatch", "ControllerRequestGracefulPause", "CancelStart")
	})
	t.Run("cancel_running_with_checkpoint_in_flight", func(t *testing.T) {
		body := `        /\ terminal_status = "none"
        /\ task_status = "RUNNING"
        /\ active_attempt = "a1"
        /\ bound_process = "p1"
        /\ CheckpointPkt("a1") \in rpc_inflight
        /\ harnessAlive = TRUE
        /\ abortTarget = [attempt |-> "a1", proc |-> "p1"]`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"TaskBindAndDispatch", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
			"TaskHandleStartExecution", "WorkerEmitCheckpoint", "CancelStart")
	})
	t.Run("queued_cancel_start_then_bind_reaches_authorized_start", func(t *testing.T) {
		body := `        /\ terminal_status = "none"
        /\ task_status = "RUNNING"
        /\ active_attempt = "a1"
        /\ bound_process = "p1"
        /\ harnessAlive = TRUE
        /\ worker_active = {[attempt |-> "a1", proc |-> "p1"]}
        /\ abortTarget = [attempt |-> "none", proc |-> "none"]
        /\ start_exec_emitted = {"a1"}
        /\ cancelCommitted = FALSE`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"CancelStart", "TaskBindAndDispatch", "WorkerAcceptStartTask",
			"WorkerEmitStartExecution", "TaskHandleStartExecution")
	})
	t.Run("queued_cancel_start_then_bind_then_start_execution_commit", func(t *testing.T) {
		narrowed := restrictIssue156CancelStartToQueued(t, tla)
		body := `        /\ terminal_status = "CANCELED"
        /\ task_status = "CANCELED"
        /\ active_attempt = "none"
        /\ bound_process = "none"
        /\ harnessAlive = TRUE
        /\ worker_active = {[attempt |-> "a1", proc |-> "p1"]}
        /\ abortTarget = [attempt |-> "a1", proc |-> "p1"]
        /\ "a1" \in pending_releases
        /\ cancelCommitted = TRUE`
		assertIssue156WitnessReached(t, root, name, narrowed, body,
			"CancelStart", "TaskBindAndDispatch", "WorkerAcceptStartTask",
			"WorkerEmitStartExecution", "TaskHandleStartExecution", "CancelBindCommit")
	})
	t.Run("running_checkpoint_then_immediate_pause_then_fresh_cancel_commit", func(t *testing.T) {
		narrowed := restrictIssue156CheckpointToRunning(t, tla)
		body := `        /\ terminal_status = "CANCELED"
        /\ task_status = "CANCELED"
        /\ active_attempt = "none"
        /\ bound_process = "none"
        /\ harnessAlive = TRUE
        /\ worker_active = {[attempt |-> "a1", proc |-> "p1"]}
        /\ rpc_inflight = {CheckpointPkt("a1"), AbortTaskPkt("a1", "p1")}
        /\ abortTarget = [attempt |-> "none", proc |-> "none"]
        /\ "a1" \in pending_releases
        /\ cancelCommitted = TRUE`
		assertIssue156WitnessReached(t, root, name, narrowed, body,
			"TaskBindAndDispatch", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
			"TaskHandleStartExecution", "WorkerEmitCheckpoint", "TaskRequestPauseImmediate",
			"CancelStart", "CancelBindCommit")
	})
}

// isolateIssue156AbortBeforeReservation adds a witness-only marker to
// WorkerHandleAbort so the reachability witness can force the abort packet to
// be consumed while no reservation exists, before the delayed StartTask.
func isolateIssue156AbortBeforeReservation(t *testing.T, tla []byte) []byte {
	t.Helper()
	return mutateIssue156Action(t, tla, "WorkerHandleAbort(a, p)", func(body []byte) []byte {
		const unchanged = "                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,\n"
		const marker = `    /\ abortTarget' = IF ([attempt |-> a, proc |-> p] \notin worker_active
                       /\ [attempt |-> a, proc |-> p] \notin worker_completed)
        THEN [attempt |-> a, proc |-> IDLE]
        ELSE abortTarget
`
		body = replaceStage13Once(t, body, unchanged,
			"                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,\n")
		body = replaceStage13Once(t, body, "                   abortTarget, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted>>",
			"                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted>>")
		return append([]byte(marker), body...)
	})
}

// QC-003: abort delivery before reservation must not strand the delayed
// StartTask; it is admitted, actor-denied, and retired without a harness.
func TestFormal_Issue156CancelAbortLateStartTaskAfterAbortBeforeReservationWitness(t *testing.T) {
	t.Parallel()
	root, name, tla, _ := renderIssue156TaskWorkerCluster(t)
	requireStage13Prereqs(t)
	isolated := restrictIssue156CancelStartToQueued(t, tla)
	isolated = isolateIssue156AbortBeforeReservation(t, isolated)
	body := `        /\ terminal_status = "CANCELED"
        /\ task_status = "CANCELED"
        /\ harnessAlive = FALSE
        /\ worker_active = {}
        /\ worker_completed = {[attempt |-> "a1", proc |-> "p1"]}
        /\ dup_sent = {}
        /\ start_exec_emitted = {"a1"}
        /\ rpc_inflight = {}
        /\ abortTarget = [attempt |-> "a1", proc |-> "idle"]`
	trace := assertIssue156WitnessReached(t, root, name, isolated, body,
		"CancelStart", "TaskBindAndDispatch", "CancelBindCommit", "SendWorkerAbort",
		"WorkerHandleAbort", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
		"TaskHandleStartExecution")
	assertStage13TraceContains(t, trace, `task_status = "CANCELED"`, "harnessAlive = FALSE")
}

// QC-003: admission that consults the actor's terminal status strands an
// already dispatched StartTask after cancellation.
func TestFormal_Issue156CancelAbortLateStartTaskStrandedWhenAdmissionConsultsTerminalNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, _ := renderIssue156TaskWorkerCluster(t)
	requireStage13Prereqs(t)
	const guard = "WorkerAcceptStartTask(a, p) ==\n    /\\ NotLiveCancelPending\n"
	mutant := replaceStage13Once(t, tla, guard,
		"WorkerAcceptStartTask(a, p) ==\n    /\\ terminal_status = \"none\"\n")
	const property = `StartTaskNotStranded ==
    (terminal_status = "CANCELED" /\ StartTaskPkt("a1", "p1") \in rpc_inflight)
    ~> (StartTaskPkt("a1", "p1") \notin rpc_inflight)`
	module := appendStage13Operator(t, mutant, property)
	cfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\nPROPERTIES\n  StartTaskNotStranded\n")
	result := runStage13TLC(t, root, name, module, cfg)
	trace := assertStage13Violated(t, result, "Temporal properties were violated")
	assertIssue156TraceOrder(t, trace, "CancelStart", "CancelBindCommit")
	assertStage13TraceContains(t, trace, "TaskBindAndDispatch", `terminal_status = "CANCELED"`, `op |-> "StartTask"`)
}

// QC-004: E-Stop must be reachable amid an in-flight checkpoint callback and
// must kill the harness before a separate cleanup action can complete.
func TestFormal_Issue156CancelAbortEStopAmidInFlightCallbackWitness(t *testing.T) {
	t.Parallel()
	root, name, tla, _ := renderIssue156TaskWorkerCluster(t)
	requireStage13Prereqs(t)
	t.Run("estop_after_inflight_checkpoint", func(t *testing.T) {
		body := `        /\ estopIssued = TRUE
        /\ harnessAlive = FALSE
        /\ rpc_inflight = {}
        /\ ckpt_emitted = {"a1"}
        /\ worker_active = {}`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"TaskBindAndDispatch", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
			"TaskHandleStartExecution", "WorkerEmitCheckpoint", "WorkerEmergencyStop")
	})
	t.Run("cleanup_finishes_after_estop_kill", func(t *testing.T) {
		body := `        /\ estopIssued = TRUE
        /\ harnessAlive = FALSE
        /\ containerAlive = FALSE
        /\ containerCleanupBlocked = FALSE
        /\ ckpt_emitted = {"a1"}`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"TaskBindAndDispatch", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
			"TaskHandleStartExecution", "WorkerEmitCheckpoint", "WorkerEmergencyStop",
			"WorkerFinishCleanup")
	})
}

// QC-004: cleanup must not overtake the harness kill.
func TestFormal_Issue156CancelAbortEStopCleanupOvertakesHarnessNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156CleanupAfterKill)
	mutant := mutateIssue156Action(t, tla, "WorkerEmergencyStop", func(body []byte) []byte {
		return replaceStage13Once(t, body, "    /\\ harnessAlive' = FALSE\n",
			"    /\\ harnessAlive' = harnessAlive\n")
	})
	mutant = mutateIssue156Action(t, mutant, "WorkerFinishCleanup", func(body []byte) []byte {
		return replaceStage13Once(t, body, "    /\\ harnessAlive = FALSE\n", "")
	})
	requireStage13Prereqs(t)
	trace := assertIssue156SafetyCounterexample(t, root, name, mutant, issue156CleanupAfterKill)
	assertIssue156TraceOrder(t, trace, "TaskHandleStartExecution", "WorkerEmergencyStop", "WorkerFinishCleanup")
	assertStage13TraceContains(t, trace, "harnessAlive = TRUE", "containerAlive = FALSE")
}

// QC-005: a coordinated late completion that rewrites both CANCELED status
// fields must violate cancellation immutability.
func TestFormal_Issue156CancelAbortCoordinatedOverwriteNegativeControl(t *testing.T) {
	t.Parallel()
	root, name, tla, cfg := renderIssue156TaskWorkerCluster(t)
	requireIssue156Obligation(t, tla, cfg, issue156CanceledTerminal)
	const condition = `(terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`
	const taskStatus = "    /\\ task_status' = IF " + condition + "\n"
	const terminalStatus = "    /\\ terminal_status' = IF " + condition + "\n"
	overwrite := `((terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a) \/ terminal_status = "CANCELED")`
	mutant := mutateIssue156Action(t, tla, "TaskHandleComplete(a)", func(body []byte) []byte {
		body = replaceStage13Once(t, body, taskStatus, "    /\\ task_status' = IF "+overwrite+"\n")
		return replaceStage13Once(t, body, terminalStatus, "    /\\ terminal_status' = IF "+overwrite+"\n")
	})
	requireStage13Prereqs(t)
	trace := assertIssue156SafetyCounterexample(t, root, name, mutant, issue156CanceledTerminal)
	assertIssue156TraceOrder(t, trace, "CancelBindCommit", "TaskHandleComplete")
	assertStage13TraceContains(t, trace, `task_status = "SUCCEEDED"`, `terminal_status = "SUCCEEDED"`)
}

// QC-006: the actor's WorkerDead lease notice must leave the physical harness
// live, and a real E-Stop must still retire it after that notice.
func TestFormal_Issue156CancelAbortActorWorkerDeadNoticeKeepsHarnessLiveWitness(t *testing.T) {
	t.Parallel()
	root, name, tla, _ := renderIssue156TaskWorkerCluster(t)
	requireStage13Prereqs(t)
	t.Run("actor_notice_does_not_clear_live_harness", func(t *testing.T) {
		body := `        /\ terminal_status = "none"
        /\ task_status = "PAUSING"
        /\ post_release = "requeue"
        /\ harnessAlive = TRUE
        /\ worker_active = {[attempt |-> "a1", proc |-> "p1"]}
        /\ active_attempt = "none"
        /\ bound_process = "none"
        /\ "a1" \in pending_releases`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"TaskBindAndDispatch", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
			"TaskHandleStartExecution", "TaskOnWorkerDead")
	})
	t.Run("estop_races_actor_notice_with_harness_live", func(t *testing.T) {
		body := `        /\ terminal_status = "none"
        /\ task_status = "PAUSING"
        /\ post_release = "requeue"
        /\ estopIssued = TRUE
        /\ harnessAlive = FALSE
        /\ worker_active = {}
        /\ active_attempt = "none"
        /\ bound_process = "none"`
		assertIssue156WitnessReached(t, root, name, tla, body,
			"TaskBindAndDispatch", "WorkerAcceptStartTask", "WorkerEmitStartExecution",
			"TaskHandleStartExecution", "TaskOnWorkerDead", "WorkerEmergencyStop")
	})
}
