//go:build formal

package tla

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	stage15TaskWorkerCompose    = "nib/contracts/taskworker/task_worker_compose.go"
	stage15TaskWorkerMaxStates  = 400000
	stage15GracefulPauseOnlyCfg = `SPECIFICATION Spec
INVARIANTS
  TypeOK
  ClusterInv_WaitingAndPausedProtected
`
)

func TestFormal_Stage15TaskWorkerCluster_PositiveAndStateBudget(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	if name != "TaskWorkerCluster" {
		t.Fatalf("compose module name = %q, want TaskWorkerCluster", name)
	}
	if states, ok := stageProofMatchesLock(root, name, tla, cfg); ok {
		if states <= 0 || states > stage15TaskWorkerMaxStates {
			t.Fatalf("distinct states = %d, want 0 < states <= %d", states, stage15TaskWorkerMaxStates)
		}
		t.Logf("%s: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", name, tlcrunner.LockRelPath, states)
		return
	}
	result := runStage13TLC(t, root, name, tla, cfg)
	if result.ExitCode != 0 {
		t.Fatalf("positive model failed with exit %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates <= 0 || result.DistinctStates > stage15TaskWorkerMaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", result.DistinctStates, stage15TaskWorkerMaxStates)
	}
	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath))
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("LoadLock(%s): %v", lockPath, err)
	}
	recorded, ok := lock.Models[name]
	if !ok {
		t.Fatalf("%s is missing from %s", name, lockPath)
	}
	if recorded.DistinctStates != result.DistinctStates {
		t.Fatalf("lock distinct_states = %d, want %d", recorded.DistinctStates, result.DistinctStates)
	}
	if want := tlcrunner.ComputeModelArtifactSHA256(tla, cfg); recorded.ArtifactSHA256 != want {
		t.Fatalf("lock artifact_sha256 = %s, want %s", recorded.ArtifactSHA256, want)
	}
}

func TestFormal_Stage15TaskWorkerCluster_NegativeControl_DropCompletedDedup(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	const before = `WorkerAcceptStartTask(a, p) ==
    /\ NotLiveCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ p = worker_process
    /\ [attempt |-> a, proc |-> p] \notin worker_active
    /\ [attempt |-> a, proc |-> p] \notin worker_completed
`
	const after = `WorkerAcceptStartTask(a, p) ==
    /\ NotLiveCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ p = worker_process
    /\ [attempt |-> a, proc |-> p] \notin worker_active
`
	mutant := replaceStage13Once(t, tla, before, after)
	result := runStage13TLC(t, root, name, mutant, cfg)
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_AtMostOneLiveAttempt is violated")
	assertStage13TraceContains(t, combined, "NetworkDuplicateStartTask", "WorkerAcceptStartTask")
}

func TestFormal_Stage15TaskWorkerCluster_NegativeControl_DropStaleProcessFence(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	const before = `WorkerAcceptStartTask(a, p) ==
    /\ NotLiveCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ p = worker_process
    /\ [attempt |-> a, proc |-> p] \notin worker_active
`
	const after = `WorkerAcceptStartTask(a, p) ==
    /\ NotLiveCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ [attempt |-> a, proc |-> p] \notin worker_active
`
	mutant := replaceStage13Once(t, tla, before, after)
	result := runStage13TLC(t, root, name, mutant, cfg)
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_AtMostOneLiveAttempt is violated")
	assertStage13TraceContains(t, combined, "WorkerSelfFenceRotate", "WorkerAcceptStartTask")
}

func TestFormal_Stage15TaskWorkerCluster_NegativeControl_StaleCompleteOverwritesTerminal(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	const before = `    /\ task_status' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "SUCCEEDED"
        ELSE task_status`
	const after = `    /\ task_status' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a) \/ task_status = "CANCELED" THEN "SUCCEEDED" ELSE task_status`
	mutant := replaceStage13Once(t, tla, before, after)
	result := runStage13TLC(t, root, name, mutant, cfg)
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_TerminalImmutable is violated")
	assertStage13TraceContains(t, combined, "CancelBindCommit", "TaskHandleComplete")
}

func TestFormal_Stage15TaskWorkerCluster_NegativeControl_PrematurePausingOnGracefulPause(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, _ := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	const before = `    /\ graceful_pause_pending' = TRUE
    /\ rpc_inflight' = rpc_inflight \cup {PauseTaskPkt(active_attempt, bound_process)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, terminal_status, worker_process,
                   worker_active, worker_fenced, worker_completed, exec_count,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted>>`
	const after = `    /\ graceful_pause_pending' = TRUE
    /\ task_status' = "PAUSING"
    /\ rpc_inflight' = rpc_inflight \cup {PauseTaskPkt(active_attempt, bound_process)}
    /\ UNCHANGED <<failed_pause_settled, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, terminal_status, worker_process,
                   worker_active, worker_fenced, worker_completed, exec_count,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted>>`
	mutant := replaceStage13Once(t, tla, before, after)
	result := runStage13TLC(t, root, name, mutant, []byte(stage15GracefulPauseOnlyCfg))
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_WaitingAndPausedProtected is violated")
	assertStage13TraceContains(t, combined, "ControllerRequestGracefulPause")
}

func TestFormal_Stage15TaskWorkerCluster_NegativeControl_DropPendingReleaseOnWorkerDead(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	const before = `TaskOnWorkerDead ==
    /\ NotAnyCancelPending
    /\ task_status \in {"LAUNCHING", "RUNNING"}
    /\ active_attempt # NONE
    /\ task_status' = "PAUSING"
    /\ pending_releases' = pending_releases \cup {active_attempt}`
	const after = `TaskOnWorkerDead ==
    /\ NotAnyCancelPending
    /\ task_status \in {"LAUNCHING", "RUNNING"}
    /\ active_attempt # NONE
    /\ task_status' = "PAUSING"
    /\ pending_releases' = pending_releases`
	mutant := replaceStage13Once(t, tla, before, after)
	result := runStage13TLC(t, root, name, mutant, cfg)
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_ReleaseObligationPreserved is violated")
	assertStage13TraceContains(t, combined, "TaskOnWorkerDead")
}

func TestFormal_Stage15TaskWorkerCluster_NegativeControl_WedgedGracefulPauseHandoff(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskWorkerCompose)
	const before = `            ELSE (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}`
	const after = `            ELSE rpc_inflight \ {PauseTaskPkt(a, p)}`
	mutant := replaceStage13Once(t, tla, before, after)
	result := runStage13TLC(t, root, name, mutant, cfg)
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined,
		"ControllerRequestGracefulPause",
		"WorkerSelfFenceRotate",
		"WorkerHandlePauseTask",
	)
}
