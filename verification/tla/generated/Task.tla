---- MODULE Task ----
EXTENDS Naturals, Sequences, FiniteSets

DecisionIDs == {"none", "d1"}
Leases == {"l1", "l2"}

MaxOutbox == 3
MaxAttempt == 2
MaxCheckpointSeq == 2
MaxControlVersion == 2

ClampMaxAttempt(v) == IF v <= MaxAttempt THEN v ELSE MaxAttempt
ClampMaxCheckpointSeq(v) == IF v <= MaxCheckpointSeq THEN v ELSE MaxCheckpointSeq
ClampMaxControlVersion(v) == IF v <= MaxControlVersion THEN v ELSE MaxControlVersion

MessageSet == {}

ReminderSet == [name : {"task-pending-retry"}, epoch : 0..0]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [status : {"QUEUED", "WAITING_DEPS", "CLAIMING", "LAUNCHING", "RUNNING", "WAITING_HUMAN", "DECISION_ANSWERED", "PAUSING", "PAUSED", "SUCCEEDED", "FAILED", "CANCELED"}, deps_pending : BOOLEAN, attempt : 0..MaxAttempt, lease_held : BOOLEAN, claim_pending : BOOLEAN, checkpoint_seq : 0..MaxCheckpointSeq, control_version : 0..MaxControlVersion, decision_id : {"none", "d1"}, decision_present : BOOLEAN, decision_answered : BOOLEAN, terminal_status : {"none", "SUCCEEDED", "FAILED", "CANCELED"}, terminal_acked : BOOLEAN, artifact_pinned : BOOLEAN, pending_releases : SUBSET Leases, requeue_after_release : BOOLEAN, wait_for_human_after_release : BOOLEAN, requeue_on_worker_loss : BOOLEAN, attempt_started : BOOLEAN, ready : BOOLEAN]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [status |-> "QUEUED", deps_pending |-> FALSE, attempt |-> 0, lease_held |-> FALSE, claim_pending |-> FALSE, checkpoint_seq |-> 0, control_version |-> 0, decision_id |-> "none", decision_present |-> FALSE, decision_answered |-> FALSE, terminal_status |-> "none", terminal_acked |-> FALSE, artifact_pinned |-> FALSE, pending_releases |-> {}, requeue_after_release |-> FALSE, wait_for_human_after_release |-> FALSE, requeue_on_worker_loss |-> FALSE, attempt_started |-> FALSE, ready |-> FALSE]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

SubmitTask ==
  \/ /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = FALSE, !.attempt = ClampMaxAttempt(0), !.attempt_started = FALSE, !.checkpoint_seq = ClampMaxCheckpointSeq(0), !.claim_pending = FALSE, !.control_version = ClampMaxControlVersion(0), !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = FALSE, !.lease_held = FALSE, !.pending_releases = ((state.pending_releases \ {"l1"}) \ {"l2"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.requeue_on_worker_loss = TRUE, !.status = "QUEUED", !.terminal_acked = FALSE, !.terminal_status = "none", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = FALSE, !.attempt = ClampMaxAttempt(0), !.attempt_started = FALSE, !.checkpoint_seq = ClampMaxCheckpointSeq(0), !.claim_pending = FALSE, !.control_version = ClampMaxControlVersion(0), !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = FALSE, !.lease_held = FALSE, !.pending_releases = ((state.pending_releases \ {"l1"}) \ {"l2"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.requeue_on_worker_loss = FALSE, !.status = "QUEUED", !.terminal_acked = FALSE, !.terminal_status = "none", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = FALSE, !.attempt = ClampMaxAttempt(0), !.attempt_started = FALSE, !.checkpoint_seq = ClampMaxCheckpointSeq(0), !.claim_pending = FALSE, !.control_version = ClampMaxControlVersion(0), !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = TRUE, !.lease_held = FALSE, !.pending_releases = ((state.pending_releases \ {"l1"}) \ {"l2"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.requeue_on_worker_loss = TRUE, !.status = "WAITING_DEPS", !.terminal_acked = FALSE, !.terminal_status = "none", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = FALSE, !.attempt = ClampMaxAttempt(0), !.attempt_started = FALSE, !.checkpoint_seq = ClampMaxCheckpointSeq(0), !.claim_pending = FALSE, !.control_version = ClampMaxControlVersion(0), !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = TRUE, !.lease_held = FALSE, !.pending_releases = ((state.pending_releases \ {"l1"}) \ {"l2"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.requeue_on_worker_loss = FALSE, !.status = "WAITING_DEPS", !.terminal_acked = FALSE, !.terminal_status = "none", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Checkpoint ==
  \/ /\ (((((((state.terminal_status = "none") /\ state.lease_held) /\ (state.status # "PAUSING")) /\ (state.status # "PAUSED")) /\ (state.status # "WAITING_HUMAN")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "WAITING_DEPS"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = TRUE, !.checkpoint_seq = ClampMaxCheckpointSeq((state.checkpoint_seq + 1)), !.lease_held = TRUE, !.status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((((((((state.terminal_status = "none") /\ state.lease_held) /\ (state.status # "PAUSING")) /\ (state.status # "PAUSED")) /\ (state.status # "WAITING_HUMAN")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "WAITING_DEPS")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

StartExecution ==
  \/ /\ (((state.terminal_status = "none") /\ state.lease_held) /\ (((state.status = "LAUNCHING") \/ (state.status = "RUNNING"))))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = TRUE, !.lease_held = TRUE, !.status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((((state.terminal_status = "none") /\ state.lease_held) /\ (((state.status = "LAUNCHING") \/ (state.status = "RUNNING")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

BindLease ==
  \/ /\ ((state.terminal_status = "none") /\ (((state.status = "QUEUED") \/ (state.status = "LAUNCHING"))))
     /\ (state.attempt = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.attempt = ClampMaxAttempt(1), !.attempt_started = FALSE, !.claim_pending = FALSE, !.lease_held = TRUE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "LAUNCHING", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((state.terminal_status = "none") /\ (((state.status = "QUEUED") \/ (state.status = "LAUNCHING"))))
     /\ ~((state.attempt = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.lease_held = TRUE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "LAUNCHING", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((state.terminal_status = "none") /\ (((state.status = "QUEUED") \/ (state.status = "LAUNCHING")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RecordPendingClaim ==
  \/ /\ (((state.terminal_status = "none") /\ ~(state.lease_held)) /\ (((state.status = "QUEUED") \/ (state.status = "CLAIMING"))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_pending = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((((state.terminal_status = "none") /\ ~(state.lease_held)) /\ (((state.status = "QUEUED") \/ (state.status = "CLAIMING")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ClearPendingClaim ==
  \/ /\ (((state.terminal_status = "none") /\ ~(state.lease_held)) /\ (((state.status = "QUEUED") \/ (state.status = "CLAIMING"))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_pending = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((((state.terminal_status = "none") /\ ~(state.lease_held)) /\ (((state.status = "QUEUED") \/ (state.status = "CLAIMING")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnWorkerDead ==
  \/ /\ (((state.terminal_status = "none") /\ state.lease_held) /\ ((state.requeue_on_worker_loss \/ (state.status # "RUNNING"))))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt = ClampMaxAttempt((state.attempt + 1)), !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = TRUE, !.status = "PAUSING", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((((state.terminal_status = "none") /\ state.lease_held) /\ ((state.requeue_on_worker_loss \/ (state.status # "RUNNING")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((state.terminal_status = "none") /\ state.lease_held) /\ (state.status = "RUNNING")) /\ ~(state.requeue_on_worker_loss))
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = TRUE, !.attempt_started = FALSE, !.claim_pending = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "FAILED", !.terminal_acked = FALSE, !.terminal_status = "FAILED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((((state.terminal_status = "none") /\ state.lease_held) /\ (state.status = "RUNNING")) /\ ~(state.requeue_on_worker_loss)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReportReadiness ==
  \/ \E req_ready \in BOOLEAN :
     /\ (((state.status = "RUNNING") /\ state.lease_held) /\ (state.terminal_status = "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.ready = req_ready], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_ready \in BOOLEAN :
     /\ ~((((state.status = "RUNNING") /\ state.lease_held) /\ (state.terminal_status = "none")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_ready \in BOOLEAN :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_ready \in BOOLEAN :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

CompleteTask ==
  \/ /\ ((state.terminal_status = "none") /\ (state.status # "WAITING_DEPS"))
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = TRUE, !.attempt_started = FALSE, !.claim_pending = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "SUCCEEDED", !.terminal_acked = FALSE, !.terminal_status = "SUCCEEDED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((state.terminal_status = "none") /\ (state.status # "WAITING_DEPS")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

SubmitDecision ==
  \/ \E req_decision_id \in DecisionIDs :
     /\ ((state.terminal_status = "none") /\ (((state.status = "WAITING_HUMAN") \/ ((((state.status = "PAUSING") /\ state.wait_for_human_after_release) /\ ~(state.decision_answered))))))
     /\ (state.status = "WAITING_HUMAN")
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = TRUE, !.decision_id = req_decision_id, !.decision_present = TRUE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "DECISION_ANSWERED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ ((state.terminal_status = "none") /\ (((state.status = "WAITING_HUMAN") \/ ((((state.status = "PAUSING") /\ state.wait_for_human_after_release) /\ ~(state.decision_answered))))))
     /\ ~((state.status = "WAITING_HUMAN"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = TRUE, !.decision_id = req_decision_id, !.decision_present = TRUE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ ~(((state.terminal_status = "none") /\ (((state.status = "WAITING_HUMAN") \/ ((((state.status = "PAUSING") /\ state.wait_for_human_after_release) /\ ~(state.decision_answered)))))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ResumeTask ==
  \/ \E req_decision_id \in DecisionIDs :
     /\ (((state.terminal_status = "none") /\ (((((state.status = "DECISION_ANSWERED") \/ (state.status = "PAUSED")) \/ ((((state.status = "PAUSING") /\ state.decision_answered) /\ state.decision_present))) \/ ((((state.status = "PAUSING") /\ ~(state.wait_for_human_after_release)) /\ ~(state.decision_answered)))))) /\ ((~((((state.status = "DECISION_ANSWERED") \/ ((state.decision_present /\ state.decision_answered))))) \/ (req_decision_id = state.decision_id))))
     /\ (state.status = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.attempt = ClampMaxAttempt((state.attempt + 1)), !.attempt_started = FALSE, !.claim_pending = FALSE, !.control_version = ClampMaxControlVersion((state.control_version + 1)), !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = TRUE, !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ (((state.terminal_status = "none") /\ (((((state.status = "DECISION_ANSWERED") \/ (state.status = "PAUSED")) \/ ((((state.status = "PAUSING") /\ state.decision_answered) /\ state.decision_present))) \/ ((((state.status = "PAUSING") /\ ~(state.wait_for_human_after_release)) /\ ~(state.decision_answered)))))) /\ ((~((((state.status = "DECISION_ANSWERED") \/ ((state.decision_present /\ state.decision_answered))))) \/ (req_decision_id = state.decision_id))))
     /\ ~((state.status = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt = ClampMaxAttempt((state.attempt + 1)), !.attempt_started = FALSE, !.claim_pending = FALSE, !.control_version = ClampMaxControlVersion((state.control_version + 1)), !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "QUEUED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ ~((((state.terminal_status = "none") /\ (((((state.status = "DECISION_ANSWERED") \/ (state.status = "PAUSED")) \/ ((((state.status = "PAUSING") /\ state.decision_answered) /\ state.decision_present))) \/ ((((state.status = "PAUSING") /\ ~(state.wait_for_human_after_release)) /\ ~(state.decision_answered)))))) /\ ((~((((state.status = "DECISION_ANSWERED") \/ ((state.decision_present /\ state.decision_answered))))) \/ (req_decision_id = state.decision_id)))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

WaitForHuman ==
  \/ /\ ((((((state.terminal_status = "none") /\ ((state.lease_held \/ state.claim_pending))) /\ (state.status # "PAUSING")) /\ (state.status # "WAITING_HUMAN")) /\ (state.status # "PAUSED")) /\ (state.status # "WAITING_DEPS"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSING", !.wait_for_human_after_release = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((((((state.terminal_status = "none") /\ ((state.lease_held \/ state.claim_pending))) /\ (state.status # "PAUSING")) /\ (state.status # "WAITING_HUMAN")) /\ (state.status # "PAUSED")) /\ (state.status # "WAITING_DEPS")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

WaitHuman ==
  \/ \E req_decision_id \in DecisionIDs :
     /\ (((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ((((state.status # "PAUSING") \/ state.wait_for_human_after_release) \/ state.requeue_after_release))) /\ (((state.status # "WAITING_HUMAN") \/ ~(state.decision_present))))
     /\ ((state.lease_held \/ state.claim_pending) \/ (state.status = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = req_decision_id, !.decision_present = TRUE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSING", !.wait_for_human_after_release = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ (((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ((((state.status # "PAUSING") \/ state.wait_for_human_after_release) \/ state.requeue_after_release))) /\ (((state.status # "WAITING_HUMAN") \/ ~(state.decision_present))))
     /\ ~(((state.lease_held \/ state.claim_pending) \/ (state.status = "PAUSING")))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = req_decision_id, !.decision_present = TRUE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "WAITING_HUMAN", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ ~((((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ((((state.status # "PAUSING") \/ state.wait_for_human_after_release) \/ state.requeue_after_release))) /\ (((state.status # "WAITING_HUMAN") \/ ~(state.decision_present)))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_decision_id \in DecisionIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PauseTask ==
  \/ /\ ((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ~(state.decision_answered))
     /\ (state.lease_held \/ state.claim_pending)
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSING", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ~(state.decision_answered))
     /\ ~((state.lease_held \/ state.claim_pending))
     /\ (state.status # "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ~(state.decision_answered))
     /\ ~((state.lease_held \/ state.claim_pending))
     /\ ~((state.status # "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((((((((state.terminal_status = "none") /\ (state.status # "PAUSED")) /\ (state.status # "DECISION_ANSWERED")) /\ (state.status # "SUCCEEDED")) /\ (state.status # "FAILED")) /\ (state.status # "CANCELED")) /\ (state.status # "WAITING_DEPS")) /\ ~(state.decision_answered)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((state.status = "PAUSING") \/ (state.status = "PAUSED"))) /\ ~(state.decision_answered))
     /\ (Cardinality(state.pending_releases) = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((state.status = "PAUSING") \/ (state.status = "PAUSED"))) /\ ~(state.decision_answered))
     /\ ~((Cardinality(state.pending_releases) = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((((state.status = "PAUSING") \/ (state.status = "PAUSED"))) /\ ~(state.decision_answered)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

CancelTask ==
  \/ /\ (state.terminal_status = "none")
     /\ (state.lease_held \/ state.claim_pending)
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = TRUE, !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \cup {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "CANCELED", !.terminal_acked = FALSE, !.terminal_status = "CANCELED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.terminal_status = "none")
     /\ ~((state.lease_held \/ state.claim_pending))
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = TRUE, !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "CANCELED", !.terminal_acked = FALSE, !.terminal_status = "CANCELED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((state.terminal_status = "none"))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AckTaskTerminal ==
  \/ /\ (state.terminal_status # "none")
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = FALSE, !.ready = FALSE, !.terminal_acked = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((state.terminal_status # "none"))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.terminal_status # "none")
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = FALSE, !.ready = FALSE, !.terminal_acked = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((state.terminal_status # "none"))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ConfirmRelease ==
  \/ /\ (Cardinality(state.pending_releases) <= 1)
     /\ (state.status = "PAUSING")
     /\ state.requeue_after_release
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "QUEUED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.pending_releases) <= 1)
     /\ (state.status = "PAUSING")
     /\ ~(state.requeue_after_release)
     /\ state.decision_answered
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "DECISION_ANSWERED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.pending_releases) <= 1)
     /\ (state.status = "PAUSING")
     /\ ~(state.requeue_after_release)
     /\ ~(state.decision_answered)
     /\ state.wait_for_human_after_release
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "WAITING_HUMAN", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.pending_releases) <= 1)
     /\ (state.status = "PAUSING")
     /\ ~(state.requeue_after_release)
     /\ ~(state.decision_answered)
     /\ ~(state.wait_for_human_after_release)
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.lease_held = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.pending_releases) <= 1)
     /\ ~((state.status = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \ {"l1"})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((Cardinality(state.pending_releases) <= 1))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \ {"l1"})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (((((state.status = "PAUSING") /\ state.wait_for_human_after_release) /\ ~(state.decision_answered)) /\ (Cardinality(state.pending_releases) = 1)) /\ ("l1" \in state.pending_releases))
     /\ (state.status = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "WAITING_HUMAN", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (((((state.status = "PAUSING") /\ state.wait_for_human_after_release) /\ ~(state.decision_answered)) /\ (Cardinality(state.pending_releases) = 1)) /\ ("l1" \in state.pending_releases))
     /\ ~((state.status = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((((state.status = "PAUSING") /\ ~(state.requeue_after_release)) /\ ~(state.wait_for_human_after_release)) /\ ~(state.decision_answered)) /\ (Cardinality(state.pending_releases) = 1)) /\ ("l1" \in state.pending_releases))
     /\ (state.status = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "PAUSED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((((state.status = "PAUSING") /\ ~(state.requeue_after_release)) /\ ~(state.wait_for_human_after_release)) /\ ~(state.decision_answered)) /\ (Cardinality(state.pending_releases) = 1)) /\ ("l1" \in state.pending_releases))
     /\ ~((state.status = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((((((state.status = "PAUSING") /\ state.requeue_after_release) /\ ~(state.wait_for_human_after_release)) /\ ~(state.decision_answered)) /\ (Cardinality(state.pending_releases) = 1)) /\ ("l1" \in state.pending_releases))
     /\ state' = CanonicalizeState([state EXCEPT !.attempt_started = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.pending_releases = (state.pending_releases \ {"l1"}), !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "QUEUED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RetryQueues ==
  \/ \E req \in {r \in reminders : r.name = "task-pending-retry"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req \in {r \in reminders : r.name = "task-pending-retry"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DependenciesSatisfied ==
  \/ /\ ((state.status = "WAITING_DEPS") /\ (state.terminal_status = "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.deps_pending = FALSE, !.status = "QUEUED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((state.status = "WAITING_DEPS") /\ (state.terminal_status = "none")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DependencyFailed ==
  \/ /\ ((state.status = "WAITING_DEPS") /\ (state.terminal_status = "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = TRUE, !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "CANCELED", !.terminal_acked = FALSE, !.terminal_status = "CANCELED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((state.status = "WAITING_DEPS") /\ (state.terminal_status = "none")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((state.status = "WAITING_DEPS") /\ (state.terminal_status = "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.artifact_pinned = TRUE, !.attempt_started = FALSE, !.claim_pending = FALSE, !.decision_answered = FALSE, !.decision_id = "none", !.decision_present = FALSE, !.deps_pending = FALSE, !.lease_held = FALSE, !.ready = FALSE, !.requeue_after_release = FALSE, !.status = "FAILED", !.terminal_acked = FALSE, !.terminal_status = "FAILED", !.wait_for_human_after_release = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~(((state.status = "WAITING_DEPS") /\ (state.terminal_status = "none")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GetTask ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PublishHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \notin network
  /\ network' = network \cup {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)
     \/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

RetryHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \in network
  /\ network' = {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

Next ==
  \/ SubmitTask
  \/ Checkpoint
  \/ StartExecution
  \/ BindLease
  \/ RecordPendingClaim
  \/ ClearPendingClaim
  \/ OnWorkerDead
  \/ ReportReadiness
  \/ CompleteTask
  \/ SubmitDecision
  \/ ResumeTask
  \/ WaitForHuman
  \/ WaitHuman
  \/ PauseTask
  \/ CancelTask
  \/ AckTaskTerminal
  \/ ConfirmRelease
  \/ RetryQueues
  \/ DependenciesSatisfied
  \/ DependencyFailed
  \/ GetTask
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars

Inv_TerminalZeroLease == (((state.terminal_status # "none")) => (~(state.lease_held)))

Inv_WaitingZeroLease == ((((((state.status = "WAITING_HUMAN") \/ (state.status = "DECISION_ANSWERED")) \/ (state.status = "PAUSED"))) => (~(state.lease_held))) /\ (((state.status = "WAITING_DEPS")) => (((~(state.lease_held) /\ ~(state.claim_pending)) /\ (Cardinality(state.pending_releases) = 0)))))

Inv_WaitingDepsClean == ((state.deps_pending = ((state.status = "WAITING_DEPS"))) /\ ((state.deps_pending) => ((((((((~(state.lease_held) /\ ~(state.claim_pending)) /\ ~(state.ready)) /\ ~(state.attempt_started)) /\ (state.attempt = 0)) /\ (state.checkpoint_seq = 0)) /\ (state.terminal_status = "none")) /\ (Cardinality(state.pending_releases) = 0)))))

Inv_PinnedUntilAck == ((((state.terminal_status # "none") /\ ~(state.terminal_acked))) => (state.artifact_pinned))

Inv_PendingReleaseConverging == (((Cardinality(state.pending_releases) > 0)) => (((((state.status = "PAUSING") \/ (state.status = "SUCCEEDED")) \/ (state.status = "FAILED")) \/ (state.status = "CANCELED"))))

Inv_PausingRequiresPendingRelease == (((state.status = "PAUSING")) => ((Cardinality(state.pending_releases) > 0)))

Inv_PendingClaimBeforeLease == ((state.claim_pending) => ((~(state.lease_held) /\ (((state.status = "QUEUED") \/ (state.status = "CLAIMING"))))))

Inv_PausedNoUnansweredDecision == ((((state.status = "PAUSED") /\ ~(state.decision_answered))) => ((~(state.decision_present) /\ (state.decision_id = "none"))))

Inv_DecisionAnsweredRequiresID == (((state.status = "DECISION_ANSWERED")) => ((state.decision_present /\ state.decision_answered)))

Inv_ReadyOnlyWhileRunning == ((state.ready) => ((((state.status = "RUNNING") /\ state.lease_held) /\ (state.terminal_status = "none"))))

Inv_NonReplayableNeverRequeuesAfterStart == (((~(state.requeue_on_worker_loss) /\ state.requeue_after_release)) => (~(state.attempt_started)))

====
