package specgen

// taskWorkerModuleTemplate is the frozen TaskActor x TaskWorkerActor cluster
// pattern. It models dispatch retries and rotation fencing, the real two-phase
// graceful pause handshake contrasted with immediate pause/abort/cancel, human
// decision waiting, and irreversible terminal convergence with zero leaked
// release obligations. Graceful pause is worker-first from both bound LAUNCHING
// and RUNNING: an active worker reservation checkpoints (promoting LAUNCHING to
// RUNNING), a bound lease with no active handle acknowledges Found=false so the
// TaskActor pauses directly, and a retained failed handoff replays failure
// without releasing the lease. A failed graceful-pause settlement retains
// exec_count execution history and records failed_pause_settled, authorizing
// exactly one same-lease replay.
const taskWorkerModuleTemplate = `---- MODULE %MODULE% ----
EXTENDS Naturals, FiniteSets

%DIRECTIVES%

\* Declared reply domains: %REPLY_DOMAINS%

VARIABLES task_status, active_attempt, next_attempt, bound_process,
          pending_releases, post_release, graceful_pause_pending,
          terminal_status, worker_process, worker_active, worker_fenced,
          worker_completed, exec_count, failed_pause_settled, dispatched,
          dup_sent, start_exec_emitted, ckpt_emitted, rpc_inflight,
          abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
          estopIssued, cancelCommitted, worker_draining,
          drain_entry_reservation

vars == <<task_status, active_attempt, next_attempt, bound_process,
          pending_releases, post_release, graceful_pause_pending,
          terminal_status, worker_process, worker_active, worker_fenced,
          worker_completed, exec_count, failed_pause_settled, dispatched,
          dup_sent, start_exec_emitted, ckpt_emitted, rpc_inflight,
          abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
          estopIssued, cancelCommitted, worker_draining,
          drain_entry_reservation>>

NONE == "none"
IDLE == "idle"
Ops == %OPS%
ReplyValues == %REPLY_VALUES%

TaskStatuses == {
    "QUEUED", "LAUNCHING", "RUNNING", "PAUSING", "PAUSED",
    "WAITING_HUMAN", "DECISION_ANSWERED", "SUCCEEDED", "CANCELED"
}
PostReleaseTargets == {"none", "requeue", "pause", "wait_human"}
TerminalStatuses == {"none", "SUCCEEDED", "CANCELED"}
WorkerRec == [attempt : Attempts, proc : Processes]
IdleAbort == [attempt |-> IDLE, proc |-> IDLE]

\* CancelStart snapshots the current binding into abortTarget. The positive
\* CancelBindCommit path unconditionally captures the live binding; the
\* mutation controls use cancelSnapshotAttempt/cancelSnapshotProcess or a
\* cleared binding to prove stale-target safety. These read-only observers
\* expose the snapshot captured by CancelStart to those controls.
cancelSnapshotAttempt == abortTarget.attempt
cancelSnapshotProcess == abortTarget.proc

NextAttempt(a) == IF a = "a1" THEN "a2" ELSE "done"
ClampExec(n) == IF n >= 2 THEN 2 ELSE n

Packet(op, a, p) == [op |-> op, attempt |-> a, proc |-> p]
StartTaskPkt(a, p)          == Packet("StartTask", a, p)
PauseTaskPkt(a, p)          == Packet("PauseTask", a, p)
AbortTaskPkt(a, p)          == Packet("AbortTask", a, p)
StartExecutionPkt(a)        == Packet("StartExecution", a, NONE)
CheckpointPkt(a)            == Packet("Checkpoint", a, NONE)
CompleteTaskPkt(a)          == Packet("CompleteTask", a, NONE)
WaitForHumanPkt(a)          == Packet("WaitForHuman", a, NONE)
PauseCheckpointPkt(a, p)    == Packet("PauseCheckpoint", a, p)
PauseCheckpointAckPkt(a, p) == Packet("PauseCheckpointAck", a, p)
PauseHandoffDonePkt(a)      == Packet("PauseHandoffDone", a, NONE)
PauseHandoffFailedPkt(a)    == Packet("PauseHandoffFailed", a, NONE)

\* Pause handshake bound: each attempt's causal pause chain keeps at most one
\* pause packet in rpc_inflight. TaskBindAndDispatch and
\* ControllerRequestGracefulPause require an empty channel or only the matching
\* StartTask packet, so a stale pause packet never survives into a new binding;
\* TaskPauseHandoffFailed still clears graceful_pause_pending only when
\* active_attempt matches the packet attempt.

PacketSet ==
    { StartTaskPkt(a, p)          : a \in Attempts, p \in Processes }
    \cup { PauseTaskPkt(a, p)     : a \in Attempts, p \in Processes }
    \cup { AbortTaskPkt(a, p)     : a \in Attempts, p \in Processes }
    \cup { StartExecutionPkt(a)   : a \in Attempts }
    \cup { CheckpointPkt(a)       : a \in Attempts }
    \cup { CompleteTaskPkt(a)     : a \in Attempts }
    \cup { WaitForHumanPkt(a)     : a \in Attempts }
    \cup { PauseCheckpointPkt(a, p)    : a \in Attempts, p \in Processes }
    \cup { PauseCheckpointAckPkt(a, p) : a \in Attempts, p \in Processes }
    \cup { PauseHandoffDonePkt(a)      : a \in Attempts }
    \cup { PauseHandoffFailedPkt(a)    : a \in Attempts }

TypeOK ==
    /\ task_status \in TaskStatuses
    /\ active_attempt \in Attempts \cup {NONE}
    /\ next_attempt \in Attempts \cup {"done"}
    /\ bound_process \in Processes \cup {NONE}
    /\ pending_releases \in SUBSET Attempts
    /\ post_release \in PostReleaseTargets
    /\ graceful_pause_pending \in BOOLEAN
    /\ terminal_status \in TerminalStatuses
    /\ worker_process \in Processes
    /\ worker_active \in SUBSET WorkerRec
    /\ worker_fenced \in SUBSET WorkerRec
    /\ worker_completed \in SUBSET WorkerRec
    /\ failed_pause_settled \in SUBSET WorkerRec
    /\ exec_count \in [Attempts -> 0..2]
    /\ dispatched \in SUBSET WorkerRec
    /\ dup_sent \in SUBSET Attempts
    /\ abortTarget \in [attempt : Attempts \cup {NONE, IDLE}, proc : Processes \cup {NONE, IDLE}]
    /\ harnessAlive \in BOOLEAN
    /\ containerAlive \in BOOLEAN
    /\ containerCleanupBlocked \in BOOLEAN
    /\ estopIssued \in BOOLEAN
    /\ cancelCommitted \in BOOLEAN
    /\ worker_draining \in BOOLEAN
    /\ drain_entry_reservation \in WorkerRec \cup {IdleAbort}
    /\ start_exec_emitted \in SUBSET Attempts
    /\ ckpt_emitted \in SUBSET Attempts
    /\ rpc_inflight \in SUBSET PacketSet

Init ==
    /\ task_status = "QUEUED"
    /\ active_attempt = NONE
    /\ next_attempt = "a1"
    /\ bound_process = NONE
    /\ pending_releases = {}
    /\ post_release = "none"
    /\ graceful_pause_pending = FALSE
    /\ terminal_status = "none"
    /\ worker_process = "p1"
    /\ worker_active = {}
    /\ worker_fenced = {}
    /\ worker_completed = {}
    /\ failed_pause_settled = {}
    /\ exec_count = [a \in Attempts |-> 0]
    /\ dispatched = {}
    /\ dup_sent = {}
    /\ start_exec_emitted = {}
    /\ ckpt_emitted = {}
    /\ rpc_inflight = {}
    /\ abortTarget = IdleAbort
    /\ harnessAlive = FALSE
    /\ containerAlive = TRUE
    /\ containerCleanupBlocked = TRUE
    /\ estopIssued = FALSE
    /\ cancelCommitted = FALSE
    /\ worker_draining = FALSE
    /\ drain_entry_reservation = IdleAbort

CancelLivePending == terminal_status = "none" /\ abortTarget # IdleAbort /\ abortTarget.attempt # NONE
CancelAnyPending == terminal_status = "none" /\ abortTarget # IdleAbort
NotLiveCancelPending == ~CancelLivePending
NotAnyCancelPending == ~CancelAnyPending

TaskBindAndDispatch(p) ==
    /\ NotLiveCancelPending
    /\ task_status = "QUEUED"
    /\ next_attempt \in Attempts
    /\ (next_attempt # "a2" \/ (worker_active = {} /\ failed_pause_settled = {}))
    /\ pending_releases = {}
    /\ rpc_inflight = {}
    /\ estopIssued = FALSE
    /\ ~worker_draining
    /\ p = worker_process
    /\ task_status' = "LAUNCHING"
    /\ active_attempt' = next_attempt
    /\ next_attempt' = NextAttempt(next_attempt)
    /\ bound_process' = p
    /\ dispatched' = dispatched \cup {[attempt |-> next_attempt, proc |-> p]}
    /\ rpc_inflight' = rpc_inflight \cup {StartTaskPkt(next_attempt, p)}
    /\ UNCHANGED <<failed_pause_settled, post_release, graceful_pause_pending, terminal_status,
                   worker_process, worker_active, worker_fenced, worker_completed,
                   exec_count, dup_sent, start_exec_emitted, ckpt_emitted,
                   pending_releases, abortTarget, harnessAlive, containerAlive,
                   containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

NetworkDuplicateStartTask(a, p) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ [attempt |-> a, proc |-> p] \in dispatched
    /\ a \notin dup_sent
    /\ worker_active = {}
    /\ task_status \in {"LAUNCHING", "RUNNING", "SUCCEEDED"}
    /\ StartTaskPkt(a, p) \notin rpc_inflight
    /\ rpc_inflight = {}
    /\ abortTarget = IdleAbort
    /\ ~worker_draining
    /\ dup_sent' = dup_sent \cup {a}
    /\ rpc_inflight' = rpc_inflight \cup {StartTaskPkt(a, p)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, start_exec_emitted,
                   ckpt_emitted, abortTarget, harnessAlive, containerAlive,
                   containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerAcceptStartTask(a, p) ==
    /\ NotLiveCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ p = worker_process
    /\ [attempt |-> a, proc |-> p] \notin worker_active
    /\ [attempt |-> a, proc |-> p] \notin worker_completed
    /\ ~worker_draining
    /\ estopIssued = FALSE
    /\ Cardinality(worker_active) = 0
    /\ (([attempt |-> a, proc |-> p] \in failed_pause_settled) => (exec_count[a] = 1))
    /\ rpc_inflight' = rpc_inflight \ {StartTaskPkt(a, p)}
    /\ worker_active' = worker_active \cup {[attempt |-> a, proc |-> p]}
    /\ exec_count' = [exec_count EXCEPT ![a] = ClampExec(@ + 1)]
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_fenced,
                   worker_completed, dispatched, dup_sent, start_exec_emitted,
                   ckpt_emitted, abortTarget, harnessAlive, containerAlive,
                   containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerDedupeStartTask(a, p) ==
    /\ NotAnyCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ p = worker_process
    /\ ([attempt |-> a, proc |-> p] \in worker_active \/ [attempt |-> a, proc |-> p] \in worker_completed)
    /\ rpc_inflight' = rpc_inflight \ {StartTaskPkt(a, p)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, abortTarget, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerRejectStaleStartTask(a, p) ==
    /\ NotAnyCancelPending
    /\ StartTaskPkt(a, p) \in rpc_inflight
    /\ (p # worker_process \/ estopIssued = TRUE)
    /\ rpc_inflight' = rpc_inflight \ {StartTaskPkt(a, p)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, abortTarget, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerEmitStartExecution(a, p) ==
    /\ NotLiveCancelPending
    /\ estopIssued = FALSE
    /\ \A pkt \in rpc_inflight : (pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)
    /\ (([attempt |-> a, proc |-> p] \in worker_active /\ a \notin start_exec_emitted)
        \/ [attempt |-> a, proc |-> p] \in worker_fenced)
    /\ rpc_inflight' = rpc_inflight \cup {StartExecutionPkt(a)}
    /\ start_exec_emitted' = IF [attempt |-> a, proc |-> p] \in worker_active
        THEN start_exec_emitted \cup {a}
        ELSE start_exec_emitted
    /\ worker_fenced' = IF [attempt |-> a, proc |-> p] \in worker_fenced
        THEN worker_fenced \ {[attempt |-> a, proc |-> p]}
        ELSE worker_fenced
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_completed,
                   exec_count, dispatched, dup_sent, ckpt_emitted, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, abortTarget, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerEmitCheckpoint(a, p) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ \A pkt \in rpc_inflight : (pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)
    /\ (([attempt |-> a, proc |-> p] \in worker_active /\ a \notin ckpt_emitted)
        \/ [attempt |-> a, proc |-> p] \in worker_fenced)
    /\ abortTarget = IdleAbort
    /\ rpc_inflight' = rpc_inflight \cup {CheckpointPkt(a)}
    /\ ckpt_emitted' = IF [attempt |-> a, proc |-> p] \in worker_active
        THEN ckpt_emitted \cup {a}
        ELSE ckpt_emitted
    /\ worker_fenced' = IF [attempt |-> a, proc |-> p] \in worker_fenced
        THEN worker_fenced \ {[attempt |-> a, proc |-> p]}
        ELSE worker_fenced
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_completed,
                   exec_count, dispatched, dup_sent, start_exec_emitted,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

\* Completion is sent on an execution-independent RPC context, so an active
\* worker execution may emit CompleteTask while a same-attempt graceful-pause
\* handshake packet or AbortTask is still in flight. This preserves the
\* completion-vs-graceful-pause race required by design §3.4; the channel remains
\* bounded to an empty channel, matching AbortTask only, or one same-attempt
\* pause packet while the execution is still active (state-budget bound).
WorkerEmitComplete(a, p) ==
    /\ NotAnyCancelPending
    /\ (rpc_inflight = {}
        \/ (\A pkt \in rpc_inflight :
            pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)
        \/ (graceful_pause_pending /\ [attempt |-> a, proc |-> p] \in worker_active
            /\ Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :
            pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                        "PauseHandoffDone", "PauseHandoffFailed"}
            /\ pkt.attempt = a))
    /\ ([attempt |-> a, proc |-> p] \in worker_active \/ [attempt |-> a, proc |-> p] \in worker_fenced)
    /\ rpc_inflight' = rpc_inflight \cup {CompleteTaskPkt(a)}
    /\ worker_active' = worker_active \ {[attempt |-> a, proc |-> p]}
    /\ worker_completed' = IF [attempt |-> a, proc |-> p] \in worker_active
        THEN worker_completed \cup {[attempt |-> a, proc |-> p]}
        ELSE worker_completed
    /\ worker_fenced' = IF [attempt |-> a, proc |-> p] \in worker_fenced
        THEN worker_fenced \ {[attempt |-> a, proc |-> p]}
        ELSE worker_fenced
    /\ harnessAlive' = IF ([attempt |-> a, proc |-> p] \in worker_active)
        THEN FALSE
        ELSE harnessAlive
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted, abortTarget,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerEmitWaitHuman(a, p) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ \A pkt \in rpc_inflight : (pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)
    /\ ([attempt |-> a, proc |-> p] \in worker_active \/ [attempt |-> a, proc |-> p] \in worker_fenced)
    /\ rpc_inflight' = rpc_inflight \cup {WaitForHumanPkt(a)}
    /\ worker_active' = worker_active \ {[attempt |-> a, proc |-> p]}
    /\ worker_completed' = IF [attempt |-> a, proc |-> p] \in worker_active
        THEN worker_completed \cup {[attempt |-> a, proc |-> p]}
        ELSE worker_completed
    /\ worker_fenced' = IF [attempt |-> a, proc |-> p] \in worker_fenced
        THEN worker_fenced \ {[attempt |-> a, proc |-> p]}
        ELSE worker_fenced
    /\ harnessAlive' = IF ([attempt |-> a, proc |-> p] \in worker_active)
        THEN FALSE
        ELSE harnessAlive
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted, abortTarget,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerSelfFenceRotate ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ ~worker_draining
    /\ worker_process = "p1"
    /\ task_status \in {"LAUNCHING", "RUNNING", "PAUSING"}
    /\ worker_active # {}
    /\ worker_process' = "p2"
    /\ worker_fenced' = worker_fenced \cup worker_active
    /\ worker_active' = {}
    /\ worker_completed' = {}
    /\ harnessAlive' = IF worker_active # {} THEN FALSE ELSE harnessAlive
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, rpc_inflight,
                   abortTarget, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskOnWorkerDead ==
    /\ NotAnyCancelPending
    /\ task_status \in {"LAUNCHING", "RUNNING"}
    /\ active_attempt # NONE
    /\ task_status' = "PAUSING"
    /\ pending_releases' = pending_releases \cup {active_attempt}
    /\ estopIssued = FALSE
    /\ post_release' = "requeue"
    /\ active_attempt' = NONE
    /\ bound_process' = NONE
    /\ graceful_pause_pending' = FALSE
    /\ UNCHANGED <<failed_pause_settled, next_attempt, terminal_status, worker_process,
                   worker_active, worker_fenced, worker_completed, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted, rpc_inflight,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

ControllerRequestGracefulPause ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ task_status \in {"LAUNCHING", "RUNNING"}
    /\ ~graceful_pause_pending
    /\ active_attempt # NONE
    /\ bound_process # NONE
    /\ (rpc_inflight = {} \/
        (Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :
            pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process))
    /\ UNCHANGED <<worker_draining>>
    /\ graceful_pause_pending' = TRUE
    /\ rpc_inflight' = rpc_inflight \cup {PauseTaskPkt(active_attempt, bound_process)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, terminal_status, worker_process,
                   worker_active, worker_fenced, worker_completed, exec_count,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted>>
    /\ UNCHANGED <<drain_entry_reservation>>

\* Worker-first pause handling: an active reservation hands off through a
\* checkpoint; a bound lease with no active handle (including LAUNCHING before
\* StartTask reservation) returns Found=false with Accepted=true, which the
\* controller treats as handoff done and pauses the TaskActor directly; a
\* retained failed handoff or wrong process replays failure and keeps the lease.
WorkerHandlePauseTask(a, p) ==
    /\ NotAnyCancelPending
    /\ PauseTaskPkt(a, p) \in rpc_inflight
    /\ rpc_inflight' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseCheckpointPkt(a, p)}
        ELSE IF (p = worker_process /\ [attempt |-> a, proc |-> p] \notin failed_pause_settled)
            THEN (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffDonePkt(a)}
            ELSE (rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, abortTarget, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

\* Failure settles the failed execution without completion dedupe, keeps
\* exec_count as retained execution history, and records the settled handle in
\* failed_pause_settled. That record authorizes exactly one same-lease StartTask
\* replay with fresh emission caps; a plain PauseTask retry sees no active
\* record and replays failure without a fresh checkpoint or release obligation.
TaskHandlePauseCheckpoint(a, p) ==
    /\ NotAnyCancelPending
    /\ PauseCheckpointPkt(a, p) \in rpc_inflight
    /\ \/ /\ (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
          /\ rpc_inflight' = (rpc_inflight \ {PauseCheckpointPkt(a, p)}) \cup {PauseCheckpointAckPkt(a, p)}
          /\ task_status' = "RUNNING"
          /\ worker_active' = worker_active
          /\ worker_completed' = worker_completed
          /\ failed_pause_settled' = failed_pause_settled
          /\ exec_count' = exec_count
          /\ start_exec_emitted' = start_exec_emitted
          /\ ckpt_emitted' = ckpt_emitted
          /\ harnessAlive' = harnessAlive
       \/ /\ (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
          /\ rpc_inflight' = (rpc_inflight \ {PauseCheckpointPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}
          /\ task_status' = task_status
          /\ worker_active' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
              THEN worker_active \ {[attempt |-> a, proc |-> p]}
              ELSE worker_active
          /\ worker_completed' = worker_completed
          /\ failed_pause_settled' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
              THEN failed_pause_settled \cup {[attempt |-> a, proc |-> p]}
              ELSE failed_pause_settled
          /\ exec_count' = exec_count
          /\ start_exec_emitted' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
              THEN start_exec_emitted \ {a}
              ELSE start_exec_emitted
          /\ ckpt_emitted' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
              THEN ckpt_emitted \ {a}
              ELSE ckpt_emitted
          /\ harnessAlive' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
              THEN FALSE
              ELSE harnessAlive
       \/ /\ ~(task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
          /\ rpc_inflight' = (rpc_inflight \ {PauseCheckpointPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}
          /\ task_status' = task_status
          /\ worker_active' = worker_active
          /\ worker_completed' = worker_completed
          /\ failed_pause_settled' = failed_pause_settled
          /\ exec_count' = exec_count
          /\ start_exec_emitted' = start_exec_emitted
          /\ ckpt_emitted' = ckpt_emitted
          /\ harnessAlive' = harnessAlive
    /\ UNCHANGED <<active_attempt, next_attempt, bound_process, pending_releases,
                   post_release, graceful_pause_pending, terminal_status,
                   worker_process, worker_fenced, dispatched, dup_sent,
                   abortTarget, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerCompletePauseHandoff(a, p) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ PauseCheckpointAckPkt(a, p) \in rpc_inflight
    /\ rpc_inflight' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN (rpc_inflight \ {PauseCheckpointAckPkt(a, p)}) \cup {PauseHandoffDonePkt(a)}
        ELSE (rpc_inflight \ {PauseCheckpointAckPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}
    /\ worker_active' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN worker_active \ {[attempt |-> a, proc |-> p]}
        ELSE worker_active
    /\ worker_completed' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN worker_completed \cup {[attempt |-> a, proc |-> p]}
        ELSE worker_completed
    /\ harnessAlive' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN FALSE
        ELSE harnessAlive
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_fenced, exec_count,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskPauseAfterHandoff(a) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ PauseHandoffDonePkt(a) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {PauseHandoffDonePkt(a)}
    /\ task_status' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a)
        THEN "PAUSING"
        ELSE task_status
    /\ pending_releases' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a)
        THEN pending_releases \cup {a}
        ELSE pending_releases
    /\ post_release' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a)
        THEN "pause"
        ELSE post_release
    /\ active_attempt' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a)
        THEN NONE
        ELSE active_attempt
    /\ bound_process' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a)
        THEN NONE
        ELSE bound_process
    /\ graceful_pause_pending' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a)
        THEN FALSE
        ELSE graceful_pause_pending
    /\ UNCHANGED <<failed_pause_settled, next_attempt, terminal_status, worker_process, worker_active,
                   worker_fenced, worker_completed, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, harnessAlive, containerAlive,
                   containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskPauseHandoffFailed(a) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ PauseHandoffFailedPkt(a) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {PauseHandoffFailedPkt(a)}
    /\ graceful_pause_pending' = IF (graceful_pause_pending /\ active_attempt = a)
        THEN FALSE
        ELSE graceful_pause_pending
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, terminal_status, worker_process,
                   worker_active, worker_fenced, worker_completed, exec_count,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskRequestPauseImmediate ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ (task_status \in {"QUEUED", "WAITING_HUMAN", "LAUNCHING", "RUNNING"}
        \/ (task_status = "PAUSING" /\ post_release # "pause"))
    /\ (task_status \notin {"LAUNCHING", "RUNNING"} \/
        (rpc_inflight = {} \/
         (\A pkt \in rpc_inflight :
             (pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process)
             \/ (pkt.op \in {"StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"}
                 /\ pkt.attempt = active_attempt))
         \/ ((\A pkt \in rpc_inflight :
                 ((pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                               "PauseHandoffDone", "PauseHandoffFailed"}
                   /\ pkt.attempt = active_attempt)
                  \/ (pkt.op = "CompleteTask" /\ pkt.attempt = active_attempt)))
             /\ (Cardinality(rpc_inflight) = 1
                 \/ (Cardinality(rpc_inflight) = 2
                     /\ Cardinality({ pkt \in rpc_inflight : pkt.op = "CompleteTask" }) = 1)))
         \/ (Cardinality(rpc_inflight) = 2
             /\ Cardinality({ pkt \in rpc_inflight :
                    pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process }) = 1
             /\ Cardinality({ pkt \in rpc_inflight :
                    pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                                "PauseHandoffDone", "PauseHandoffFailed"}
                    /\ pkt.attempt = active_attempt }) = 1)))
    /\ task_status' = IF task_status \in {"LAUNCHING", "RUNNING"}
        THEN "PAUSING"
        ELSE IF task_status \in {"QUEUED", "WAITING_HUMAN"}
            THEN "PAUSED"
            ELSE task_status
    /\ active_attempt' = IF task_status \in {"LAUNCHING", "RUNNING"}
        THEN NONE
        ELSE active_attempt
    /\ bound_process' = IF task_status \in {"LAUNCHING", "RUNNING"}
        THEN NONE
        ELSE bound_process
    /\ pending_releases' = IF task_status \in {"LAUNCHING", "RUNNING"}
        THEN pending_releases \cup {active_attempt}
        ELSE pending_releases
    /\ post_release' = IF task_status \in {"LAUNCHING", "RUNNING"}
        THEN "pause"
        ELSE IF task_status = "PAUSING"
            THEN "pause"
            ELSE post_release
    /\ graceful_pause_pending' = IF task_status \in {"LAUNCHING", "RUNNING", "QUEUED", "WAITING_HUMAN"}
        THEN FALSE
        ELSE graceful_pause_pending
    /\ rpc_inflight' = IF task_status \in {"LAUNCHING", "RUNNING"}
        THEN rpc_inflight \cup {AbortTaskPkt(active_attempt, bound_process)}
        ELSE rpc_inflight
    /\ UNCHANGED <<failed_pause_settled, next_attempt, terminal_status, worker_process, worker_active,
                   worker_fenced, worker_completed, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted, abortTarget,
                   harnessAlive, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerHandleAbort(a, p) ==
    /\ AbortTaskPkt(a, p) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {AbortTaskPkt(a, p)}
    /\ estopIssued = FALSE
    /\ worker_active' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN worker_active \ {[attempt |-> a, proc |-> p]}
        ELSE worker_active
    /\ worker_completed' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN worker_completed \cup {[attempt |-> a, proc |-> p]}
        ELSE worker_completed
    /\ harnessAlive' = IF ([attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process)
        THEN FALSE
        ELSE harnessAlive
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_fenced, exec_count, worker_draining,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerEmergencyStop ==
    /\ estopIssued = FALSE
    /\ harnessAlive = TRUE
    /\ estopIssued' = TRUE
    /\ harnessAlive' = FALSE
    /\ containerAlive' = IF containerCleanupBlocked THEN containerAlive ELSE FALSE
    /\ graceful_pause_pending' = FALSE
    /\ rpc_inflight' = {}
    /\ worker_active' = {}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, terminal_status, worker_process,
                   worker_fenced, worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, abortTarget, containerCleanupBlocked,
                   cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerFinishCleanup ==
    /\ estopIssued = TRUE
    /\ harnessAlive = FALSE
    /\ containerAlive = TRUE
    /\ containerAlive' = FALSE
    /\ containerCleanupBlocked' = FALSE
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, rpc_inflight, abortTarget,
                   harnessAlive, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

WorkerBeginShutdown ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ ~worker_draining
    /\ terminal_status = "none"
    /\ task_status \in {"LAUNCHING", "RUNNING"}
    /\ active_attempt # NONE
    /\ bound_process # NONE
    /\ ~graceful_pause_pending
    /\ worker_completed = {}
    /\ ckpt_emitted = {}
    /\ dispatched = {[attempt |-> active_attempt, proc |-> bound_process]}
    /\ (\/ (task_status = "LAUNCHING"
            /\ start_exec_emitted = {}
            /\ worker_active = {}
            /\ worker_fenced = {}
            /\ failed_pause_settled = {}
            /\ dup_sent = {}
            /\ exec_count[active_attempt] = 0
            /\ rpc_inflight = {StartTaskPkt(active_attempt, bound_process)}
            /\ abortTarget = IdleAbort
            /\ harnessAlive = FALSE)
        \/ (task_status = "LAUNCHING"
            /\ start_exec_emitted = {}
            /\ worker_active = {[attempt |-> active_attempt, proc |-> bound_process]}
            /\ worker_fenced = {}
            /\ failed_pause_settled = {}
            /\ dup_sent = {}
            /\ exec_count[active_attempt] = 1
            /\ rpc_inflight = {}
            /\ abortTarget = IdleAbort
            /\ harnessAlive = FALSE)
        \/ (task_status = "RUNNING"
            /\ active_attempt \in start_exec_emitted
            /\ worker_active = {[attempt |-> active_attempt, proc |-> bound_process]}
            /\ exec_count[active_attempt] = 1
            /\ rpc_inflight = {}
            /\ abortTarget = IdleAbort
            /\ harnessAlive = TRUE))
    /\ worker_draining' = TRUE
    /\ drain_entry_reservation' =
        IF task_status = "LAUNCHING" /\ worker_active # {}
        THEN [attempt |-> active_attempt, proc |-> bound_process]
        ELSE IdleAbort
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, rpc_inflight, abortTarget,
                   harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, cancelCommitted>>

TaskHandleStartExecution(a) ==
    /\ NotLiveCancelPending
    /\ estopIssued = FALSE
    /\ StartExecutionPkt(a) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {StartExecutionPkt(a)}
    /\ task_status' = IF (task_status = "LAUNCHING" /\ active_attempt = a
                          /\ \E p \in Processes : [attempt |-> a, proc |-> p] \in worker_active)
        THEN "RUNNING"
        ELSE task_status
    /\ worker_active' = IF (task_status = "LAUNCHING" /\ active_attempt = a)
        THEN worker_active
        ELSE { r \in worker_active : r.attempt # a }
    /\ worker_completed' = IF (task_status = "LAUNCHING" /\ active_attempt = a)
        THEN worker_completed
        ELSE worker_completed \cup { r \in worker_active : r.attempt = a }
    /\ harnessAlive' = IF (task_status = "LAUNCHING" /\ active_attempt = a
                           /\ \E p \in Processes : [attempt |-> a, proc |-> p] \in worker_active)
        THEN TRUE
        ELSE IF (\E r \in worker_active : r.attempt = a) THEN FALSE ELSE harnessAlive
    /\ UNCHANGED <<failed_pause_settled, active_attempt, next_attempt, bound_process, pending_releases,
                   post_release, graceful_pause_pending, terminal_status,
                   worker_process, worker_fenced,
                   exec_count, dispatched, dup_sent, start_exec_emitted,
                   ckpt_emitted, abortTarget, containerAlive,
                   containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskHandleCheckpoint(a) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ CheckpointPkt(a) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {CheckpointPkt(a)}
    /\ task_status' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "RUNNING"
        ELSE task_status
    /\ UNCHANGED <<failed_pause_settled, active_attempt, next_attempt, bound_process, pending_releases,
                   post_release, graceful_pause_pending, terminal_status,
                   worker_process, worker_active, worker_fenced, worker_completed,
                   exec_count, dispatched, dup_sent, start_exec_emitted,
                   ckpt_emitted, abortTarget, harnessAlive, containerAlive,
                   containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskHandleComplete(a) ==
    /\ NotAnyCancelPending
    /\ CompleteTaskPkt(a) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {CompleteTaskPkt(a)}
    /\ task_status' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "SUCCEEDED"
        ELSE task_status
    /\ estopIssued = FALSE
    /\ terminal_status' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "SUCCEEDED"
        ELSE terminal_status
    /\ pending_releases' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN pending_releases \cup {a}
        ELSE pending_releases
    /\ active_attempt' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN NONE
        ELSE active_attempt
    /\ bound_process' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN NONE
        ELSE bound_process
    /\ graceful_pause_pending' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN FALSE
        ELSE graceful_pause_pending
    /\ UNCHANGED <<failed_pause_settled, next_attempt, post_release, worker_process, worker_active,
                   worker_fenced, worker_completed, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted, abortTarget,
                   harnessAlive, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskHandleWaitHuman(a) ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ WaitForHumanPkt(a) \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {WaitForHumanPkt(a)}
    /\ task_status' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "PAUSING"
        ELSE task_status
    /\ pending_releases' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN pending_releases \cup {a}
        ELSE pending_releases
    /\ post_release' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN "wait_human"
        ELSE post_release
    /\ active_attempt' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN NONE
        ELSE active_attempt
    /\ bound_process' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN NONE
        ELSE bound_process
    /\ graceful_pause_pending' = IF (terminal_status = "none" /\ task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)
        THEN FALSE
        ELSE graceful_pause_pending
    /\ UNCHANGED <<failed_pause_settled, next_attempt, terminal_status, worker_process, worker_active,
                   worker_fenced, worker_completed, exec_count, dispatched,
                   dup_sent, start_exec_emitted, ckpt_emitted, abortTarget,
                   harnessAlive, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskSubmitDecision ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ task_status = "WAITING_HUMAN"
    /\ task_status' = "DECISION_ANSWERED"
    /\ UNCHANGED <<failed_pause_settled, active_attempt, next_attempt, bound_process, pending_releases,
                   post_release, graceful_pause_pending, terminal_status,
                   worker_process, worker_active, worker_fenced, worker_completed,
                   exec_count, dispatched, dup_sent, start_exec_emitted,
                   ckpt_emitted, rpc_inflight, abortTarget, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskResume ==
    /\ NotAnyCancelPending
    /\ estopIssued = FALSE
    /\ ~worker_draining
    /\ task_status \in {"PAUSED", "DECISION_ANSWERED"}
    /\ pending_releases = {}
    /\ task_status' = "QUEUED"
    /\ UNCHANGED <<failed_pause_settled, active_attempt, next_attempt, bound_process, pending_releases,
                   post_release, graceful_pause_pending, terminal_status,
                   worker_process, worker_active, worker_fenced, worker_completed,
                   exec_count, dispatched, dup_sent, start_exec_emitted,
                   ckpt_emitted, rpc_inflight, abortTarget, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

CancelActiveChannelOK ==
    /\ (rpc_inflight = {}
        \/ (Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight :
            (pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process)
            \/ (pkt.op \in {"StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"}
                /\ pkt.attempt = active_attempt)
            \/ (pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                           "PauseHandoffDone", "PauseHandoffFailed"}
                /\ pkt.attempt = active_attempt))
        \/ (Cardinality(rpc_inflight) = 2
            /\ (\/ (Cardinality({ pkt \in rpc_inflight :
                       pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process }) = 1
                    /\ Cardinality({ pkt \in rpc_inflight :
                       pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                                   "PauseHandoffDone", "PauseHandoffFailed"}
                       /\ pkt.attempt = active_attempt }) = 1)
                \/ (Cardinality({ pkt \in rpc_inflight : pkt.op = "CompleteTask" }) = 1
                    /\ Cardinality({ pkt \in rpc_inflight :
                       pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                                   "PauseHandoffDone", "PauseHandoffFailed"}
                       /\ pkt.attempt = active_attempt }) = 1))))

CancelIdleChannelOK ==
    /\ (rpc_inflight = {}
        \/ (Cardinality(rpc_inflight) = 1)
        \/ (Cardinality(rpc_inflight) = 2
            /\ \E a \in Attempts, p \in Processes :
                Cardinality({ pkt \in rpc_inflight :
                    pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                                "PauseHandoffDone", "PauseHandoffFailed"}
                    /\ pkt.attempt = a }) = 1
                /\ (StartTaskPkt(a, p) \in rpc_inflight
                    \/ CompleteTaskPkt(a) \in rpc_inflight))
        \/ (Cardinality(rpc_inflight) = 2
            /\ \E a \in Attempts, p \in Processes :
                AbortTaskPkt(a, p) \in rpc_inflight
                /\ CheckpointPkt(a) \in rpc_inflight)
        \/ (Cardinality(rpc_inflight) = 3
            /\ \E a \in Attempts, p \in Processes :
                AbortTaskPkt(a, p) \in rpc_inflight
                /\ Cardinality({ pkt \in rpc_inflight :
                    pkt.op \in {"PauseTask", "PauseCheckpoint", "PauseCheckpointAck",
                                "PauseHandoffDone", "PauseHandoffFailed"}
                    /\ pkt.attempt = a }) = 1
                /\ (StartTaskPkt(a, p) \in rpc_inflight
                    \/ CompleteTaskPkt(a) \in rpc_inflight)))

CancelWorkerCovered ==
    /\ (worker_active = {}
        \/ harnessAlive = FALSE
        \/ (active_attempt # NONE /\ [attempt |-> active_attempt, proc |-> bound_process] \in worker_active)
        \/ (\A r \in worker_active :
               AbortTaskPkt(r.attempt, r.proc) \in rpc_inflight
               \/ (active_attempt # NONE /\ r.attempt = active_attempt /\ r.proc = bound_process)))

CancelStart ==
    /\ terminal_status = "none"
    /\ abortTarget = IdleAbort
    /\ estopIssued = FALSE
    /\ CancelWorkerCovered
    /\ (\/ (task_status = "QUEUED" /\ active_attempt = NONE /\ bound_process = NONE /\ rpc_inflight = {})
        \/ (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt # NONE /\ bound_process # NONE
            /\ CancelActiveChannelOK)
        \/ (task_status = "PAUSING" /\ active_attempt = NONE /\ bound_process = NONE
            /\ CancelIdleChannelOK)
        \/ (task_status \in {"PAUSED", "WAITING_HUMAN", "DECISION_ANSWERED"}
            /\ active_attempt = NONE /\ bound_process = NONE /\ rpc_inflight = {}))
    /\ abortTarget' = [attempt |-> active_attempt, proc |-> bound_process]
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, rpc_inflight,
                   harnessAlive, containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

CancelBindCommit ==
    /\ estopIssued = FALSE
    /\ terminal_status = "none"
    /\ abortTarget # IdleAbort
    /\ CancelWorkerCovered
    /\ (\/ (active_attempt = NONE /\ CancelIdleChannelOK)
        \/ (active_attempt # NONE /\ CancelActiveChannelOK))
    /\ abortTarget' = [attempt |-> active_attempt, proc |-> bound_process]
    /\ task_status' = "CANCELED"
    /\ terminal_status' = "CANCELED"
    /\ graceful_pause_pending' = FALSE
    /\ post_release' = "none"
    /\ pending_releases' = IF active_attempt # NONE
        THEN pending_releases \cup {active_attempt}
        ELSE pending_releases
    /\ active_attempt' = IF active_attempt # NONE
        THEN NONE
        ELSE active_attempt
    /\ bound_process' = IF active_attempt # NONE
        THEN NONE
        ELSE bound_process
    /\ cancelCommitted' = TRUE
    /\ UNCHANGED <<failed_pause_settled, next_attempt, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, rpc_inflight, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

SendWorkerAbort ==
    /\ estopIssued = FALSE
    /\ terminal_status = "CANCELED"
    /\ abortTarget.attempt \in Attempts
    /\ abortTarget.proc \in Processes
    /\ AbortTaskPkt(abortTarget.attempt, abortTarget.proc) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {AbortTaskPkt(abortTarget.attempt, abortTarget.proc)}
    /\ UNCHANGED <<failed_pause_settled, task_status, active_attempt, next_attempt, bound_process,
                   pending_releases, post_release, graceful_pause_pending,
                   terminal_status, worker_process, worker_active, worker_fenced,
                   worker_completed, exec_count, dispatched, dup_sent,
                   start_exec_emitted, ckpt_emitted, abortTarget, harnessAlive,
                   containerAlive, containerCleanupBlocked, estopIssued, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

TaskConfirmRelease(a) ==
    /\ a \in pending_releases
    /\ pending_releases' = pending_releases \ {a}
    /\ task_status' = IF (task_status = "PAUSING" /\ (pending_releases \ {a}) = {})
        THEN IF post_release = "requeue" THEN "QUEUED"
             ELSE IF post_release = "pause" THEN "PAUSED"
             ELSE IF post_release = "wait_human" THEN "WAITING_HUMAN"
             ELSE task_status
        ELSE task_status
    /\ post_release' = IF (task_status = "PAUSING" /\ (pending_releases \ {a}) = {})
        THEN "none"
        ELSE post_release
    /\ UNCHANGED <<failed_pause_settled, active_attempt, next_attempt, bound_process,
                   graceful_pause_pending, terminal_status, worker_process,
                   worker_active, worker_fenced, worker_completed, exec_count,
                   dispatched, dup_sent, start_exec_emitted, ckpt_emitted,
                   abortTarget, harnessAlive, containerAlive, containerCleanupBlocked,
                   estopIssued, rpc_inflight, cancelCommitted, worker_draining>>
    /\ UNCHANGED <<drain_entry_reservation>>

Next ==
    \/ \E p \in Processes : TaskBindAndDispatch(p)
    \/ \E a \in Attempts, p \in Processes : NetworkDuplicateStartTask(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerAcceptStartTask(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerDedupeStartTask(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerRejectStaleStartTask(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerEmitStartExecution(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerEmitCheckpoint(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerEmitComplete(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerEmitWaitHuman(a, p)
    \/ WorkerSelfFenceRotate
    \/ TaskOnWorkerDead
    \/ ControllerRequestGracefulPause
    \/ \E a \in Attempts, p \in Processes : WorkerHandlePauseTask(a, p)
    \/ \E a \in Attempts, p \in Processes : TaskHandlePauseCheckpoint(a, p)
    \/ \E a \in Attempts, p \in Processes : WorkerCompletePauseHandoff(a, p)
    \/ \E a \in Attempts : TaskPauseAfterHandoff(a)
    \/ \E a \in Attempts : TaskPauseHandoffFailed(a)
    \/ TaskRequestPauseImmediate
    \/ \E a \in Attempts, p \in Processes : WorkerHandleAbort(a, p)
    \/ WorkerEmergencyStop
    \/ WorkerFinishCleanup
    \/ WorkerBeginShutdown
    \/ \E a \in Attempts : TaskHandleStartExecution(a)
    \/ \E a \in Attempts : TaskHandleCheckpoint(a)
    \/ \E a \in Attempts : TaskHandleComplete(a)
    \/ \E a \in Attempts : TaskHandleWaitHuman(a)
    \/ TaskSubmitDecision
    \/ TaskResume
    \/ CancelStart
    \/ CancelBindCommit
    \/ SendWorkerAbort
    \/ \E a \in Attempts : TaskConfirmRelease(a)

Spec == Init
    /\ [][Next]_vars
    /\ WF_vars(\E a \in Attempts : TaskConfirmRelease(a))
    /\ WF_vars(\E a \in Attempts : TaskHandleStartExecution(a))
    /\ WF_vars(\E a \in Attempts : TaskHandleCheckpoint(a))
    /\ WF_vars(\E a \in Attempts : TaskHandleComplete(a))
    /\ WF_vars(\E a \in Attempts : TaskHandleWaitHuman(a))
    /\ WF_vars(\E a \in Attempts, p \in Processes : WorkerHandlePauseTask(a, p))
    /\ WF_vars(\E a \in Attempts, p \in Processes : TaskHandlePauseCheckpoint(a, p))
    /\ WF_vars(\E a \in Attempts, p \in Processes : WorkerCompletePauseHandoff(a, p))
    /\ WF_vars(\E a \in Attempts : TaskPauseAfterHandoff(a))
    /\ WF_vars(\E a \in Attempts : TaskPauseHandoffFailed(a))
    /\ WF_vars(\E a \in Attempts, p \in Processes : WorkerHandleAbort(a, p))
    /\ WF_vars(\E a \in Attempts, p \in Processes : WorkerAcceptStartTask(a, p))
    /\ WF_vars(\E a \in Attempts, p \in Processes : WorkerDedupeStartTask(a, p))
    /\ WF_vars(\E a \in Attempts, p \in Processes : WorkerRejectStaleStartTask(a, p))
    /\ WF_vars(SendWorkerAbort)
    /\ WF_vars(CancelBindCommit)

\* 1. At most one non-fenced active attempt executes on the worker. Normal
\*    dispatch duplicates are absorbed by active/completed dedupe; a failed
\*    graceful-pause settlement retires the execution without completion
\*    dedupe, retains exec_count as execution history, and records the retired
\*    handle in failed_pause_settled to authorize exactly one same-lease replay.
\*    Any unauthorized duplicate reaching exec_count = 2 without that retained
\*    failed-pause settlement record violates this invariant.
ClusterInv_AtMostOneLiveAttempt ==
    /\ Cardinality(worker_active) <= 1
    /\ \A r \in worker_active : r.proc = worker_process
    /\ worker_active \cap worker_completed = {}
    /\ \A a \in Attempts : exec_count[a] <= 2
    /\ \A a \in Attempts : (exec_count[a] = 2) =>
        (\E p \in Processes : [attempt |-> a, proc |-> p] \in failed_pause_settled)

\* 2. Terminal state is irreversible: terminal_status always agrees with
\*    task_status, holds zero active bindings/graceful pause, and never regresses.
ClusterInv_TerminalImmutable ==
    /\ (terminal_status = "SUCCEEDED") =>
        (task_status = "SUCCEEDED" /\ active_attempt = NONE /\ bound_process = NONE /\ ~graceful_pause_pending)
    /\ (terminal_status = "CANCELED") =>
        (task_status = "CANCELED" /\ active_attempt = NONE /\ bound_process = NONE /\ ~graceful_pause_pending)
    /\ (task_status \in {"SUCCEEDED", "CANCELED"}) => (terminal_status = task_status)

\* 3. Waiting/paused states hold zero active leases/graceful pause, and
\*    graceful_pause_pending is strictly confined to a bound LAUNCHING or
\*    RUNNING attempt while its worker-first handshake resolves.
ClusterInv_WaitingAndPausedProtected ==
    /\ (task_status \in {"WAITING_HUMAN", "DECISION_ANSWERED", "PAUSED"}) =>
        (active_attempt = NONE /\ bound_process = NONE /\ pending_releases = {} /\ ~graceful_pause_pending)
    /\ graceful_pause_pending =>
        (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt # NONE /\ bound_process # NONE)

\* 4. PAUSING always retains at least one pending release obligation and a
\*    non-empty post_release target; pending_releases only exists in PAUSING/terminal.
ClusterInv_ReleaseObligationPreserved ==
    /\ (task_status = "PAUSING") => (pending_releases # {} /\ active_attempt = NONE)
    /\ (task_status = "PAUSING") <=> (post_release # "none")
    /\ (pending_releases # {}) => (task_status \in {"PAUSING", "SUCCEEDED", "CANCELED"})

\* 5. A cancelled task never leaves a live executing harness without an abort
\*    obligation: while harnessAlive is TRUE, the live worker record equals the
\*    captured abort target or has its AbortTask packet in flight. A late
\*    StartTask reservation without an authorized StartExecution never sets
\*    harnessAlive and is retired by the rejected StartExecution transition.
ClusterInv_CanceledTaskNeverLeaksUnabortedWorker ==
    (terminal_status = "CANCELED" /\ harnessAlive) =>
        (worker_active # {}
         /\ \A r \in worker_active :
                r = abortTarget \/ AbortTaskPkt(r.attempt, r.proc) \in rpc_inflight)

\* 6. A cancelled terminal can never be overwritten by a late completion, and a
\*    committed cancellation witness keeps CANCELED irreversible across
\*    coordinated status rewrites.
ClusterInv_CanceledTerminalNeverOverwritten ==
    /\ (terminal_status = "CANCELED") => (task_status = "CANCELED")
    /\ (cancelCommitted) => (terminal_status = "CANCELED" /\ task_status = "CANCELED")

\* 7. E-Stop always terminates the harness first, even while container cleanup
\*    is blocked.
ClusterInv_EStopHarnessFirst ==
    (estopIssued) => (harnessAlive = FALSE)

\* 8. Container cleanup may remain blocked or finish, but it can never overtake
\*    the harness kill.
ClusterInv_EStopCleanupAfterHarness ==
    (containerCleanupBlocked = FALSE \/ containerAlive = FALSE) => (harnessAlive = FALSE)

\* 10. Draining safety: while worker_draining is TRUE, every active
\*     reservation must either already have emitted StartExecution or be the
\*     reservation recorded at drain entry (drain_entry_reservation). Fresh
\*     admission after drain entry is excluded. This invariant is a safety
\*     check; the scheduled migration trace separately witnesses reachability
\*     of drain entry with an accepted reservation and its settlement to zero.
ClusterInv_NoNewReserveWhileDraining ==
    worker_draining => (\A r \in worker_active :
        r.attempt \in start_exec_emitted \/ r = drain_entry_reservation)

\* 8. Cross-actor liveness: every graceful pause handshake eventually resolves
\*    (never wedged), and every PAUSING or terminal task drains all releases.
ClusterLive_PauseAndTerminalConverge ==
    /\ (graceful_pause_pending) ~> (~graceful_pause_pending)
    /\ (task_status = "PAUSING") ~> (task_status \in {"QUEUED", "PAUSED", "WAITING_HUMAN", "CANCELED"} /\ pending_releases = {})
    /\ (terminal_status # "none") ~> (pending_releases = {})

\* 9. A canceled live harness eventually terminates. Weak fairness applies to
\*    the internal abort commit, forwarding, and delivery consumption
\*    (CancelBindCommit, SendWorkerAbort, WorkerHandleAbort); client CancelStart
\*    and E-Stop requests remain unfair.
ClusterLive_CanceledWorkerEventuallyAborted ==
    (((CancelLivePending \/ terminal_status = "CANCELED") /\ harnessAlive)
    ~> (harnessAlive = FALSE))

====
`
