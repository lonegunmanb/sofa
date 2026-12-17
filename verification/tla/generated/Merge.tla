---- MODULE Merge ----
EXTENDS Naturals, Sequences, FiniteSets

Runs == {"r1"}
Tickets == {"t1", "t2"}

MaxOutbox == 1
MaxEpoch == 1
MaxFaults == 1
MaxLatestEpoch == 1
MaxQueue == 2

MessageSet == [kind : {"MERGE_TO_RUN"}, actor : {"RunActor"}, subject : {"none", "r1"}, event : {"OnMergeCandidateResult"}]

ReminderSet == [name : {"merge-adopt-retry", "merge-cancel-retry", "merge-slot-retry", "merge-task-ack-retry", "merge-task-poll", "merge-task-submit-retry"}, epoch : 0..MaxEpoch]

VARIABLES state, outbox, network, reminders, probes, sf_try_dispatch_pc, sf_try_dispatch_wake, sf_try_dispatch_arg, sf_submit_task_pc, sf_submit_task_wake, sf_submit_task_arg, sf_track_task_pc, sf_track_task_wake, sf_track_task_arg, sf_adopt_terminal_pc, sf_adopt_terminal_wake, sf_adopt_terminal_arg, sf_ack_terminal_pc, sf_ack_terminal_wake, sf_ack_terminal_arg, sf_cancel_in_flight_task_pc, sf_cancel_in_flight_task_wake, sf_cancel_in_flight_task_arg

vars == <<state, outbox, network, reminders, probes, sf_try_dispatch_pc, sf_try_dispatch_wake, sf_try_dispatch_arg, sf_submit_task_pc, sf_submit_task_wake, sf_submit_task_arg, sf_track_task_pc, sf_track_task_wake, sf_track_task_arg, sf_adopt_terminal_pc, sf_adopt_terminal_wake, sf_adopt_terminal_arg, sf_ack_terminal_pc, sf_ack_terminal_wake, sf_ack_terminal_arg, sf_cancel_in_flight_task_pc, sf_cancel_in_flight_task_wake, sf_cancel_in_flight_task_arg>>

StateSet == [queue : Seq(Tickets), ticket_runs : [Tickets -> {"none", "r1"}], dispatch_phase : {"IDLE", "SUBMITTING", "RUNNING", "ADOPTING", "CANCELING"}, cancel_pending : BOOLEAN, in_flight : {"none", "t1", "t2"}, pending_acks : SUBSET Tickets, latest_epoch : 0..MaxLatestEpoch]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}
  /\ sf_try_dispatch_pc \in {"IDLE", "WAIT_1"}
  /\ sf_try_dispatch_wake \in BOOLEAN
  /\ sf_try_dispatch_arg \in Tickets \cup {"none"}
  /\ sf_submit_task_pc \in {"IDLE", "WAIT_1"}
  /\ sf_submit_task_wake \in BOOLEAN
  /\ sf_submit_task_arg \in {"none", "t1", "t2"} \cup {"none"}
  /\ sf_track_task_pc \in {"IDLE", "WAIT_1"}
  /\ sf_track_task_wake \in BOOLEAN
  /\ sf_track_task_arg \in {"none", "t1", "t2"} \cup {"none"}
  /\ sf_adopt_terminal_pc \in {"IDLE", "WAIT_1"}
  /\ sf_adopt_terminal_wake \in BOOLEAN
  /\ sf_adopt_terminal_arg \in {"none", "t1", "t2"} \cup {"none"}
  /\ sf_ack_terminal_pc \in {"IDLE", "WAIT_1"}
  /\ sf_ack_terminal_wake \in BOOLEAN
  /\ sf_ack_terminal_arg \in Tickets \cup {"none"}
  /\ sf_cancel_in_flight_task_pc \in {"IDLE", "WAIT_1"}
  /\ sf_cancel_in_flight_task_wake \in BOOLEAN
  /\ sf_cancel_in_flight_task_arg \in {"none", "t1", "t2"} \cup {"none"}

Init ==
  /\ state = [queue |-> <<>>, ticket_runs |-> [k \in Tickets |-> "none"], dispatch_phase |-> "IDLE", cancel_pending |-> FALSE, in_flight |-> "none", pending_acks |-> {}, latest_epoch |-> 0]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}
  /\ sf_try_dispatch_pc = "IDLE"
  /\ sf_try_dispatch_wake = FALSE
  /\ sf_try_dispatch_arg = "none"
  /\ sf_submit_task_pc = "IDLE"
  /\ sf_submit_task_wake = FALSE
  /\ sf_submit_task_arg = "none"
  /\ sf_track_task_pc = "IDLE"
  /\ sf_track_task_wake = FALSE
  /\ sf_track_task_arg = "none"
  /\ sf_adopt_terminal_pc = "IDLE"
  /\ sf_adopt_terminal_wake = FALSE
  /\ sf_adopt_terminal_arg = "none"
  /\ sf_ack_terminal_pc = "IDLE"
  /\ sf_ack_terminal_wake = FALSE
  /\ sf_ack_terminal_arg = "none"
  /\ sf_cancel_in_flight_task_pc = "IDLE"
  /\ sf_cancel_in_flight_task_wake = FALSE
  /\ sf_cancel_in_flight_task_arg = "none"

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

Stage0_TryDispatch ==
  /\ sf_try_dispatch_pc = "IDLE"
  /\ sf_try_dispatch_wake = TRUE
  /\ (((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0))
  /\ ~((sf_try_dispatch_arg \in state.pending_acks))
  /\ sf_try_dispatch_arg' = Head(state.queue)
  /\ sf_try_dispatch_wake' = FALSE
  /\ sf_try_dispatch_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

TryDispatch_Resume ==
  \/ /\ (Len(SelectSeq(state.queue, LAMBDA x : x # sf_try_dispatch_arg)) = 0)
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "SUBMITTING", !.in_flight = sf_try_dispatch_arg, !.queue = SelectSeq(state.queue, LAMBDA x : x # sf_try_dispatch_arg)], probes, {x \in reminders : x.name # "merge-slot-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-slot-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ sf_try_dispatch_arg' = "none"
     /\ UNCHANGED sf_submit_task_pc
     /\ sf_submit_task_wake' = TRUE
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~((Len(SelectSeq(state.queue, LAMBDA x : x # sf_try_dispatch_arg)) = 0))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "SUBMITTING", !.in_flight = sf_try_dispatch_arg, !.queue = SelectSeq(state.queue, LAMBDA x : x # sf_try_dispatch_arg)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ sf_try_dispatch_arg' = "none"
     /\ UNCHANGED sf_submit_task_pc
     /\ sf_submit_task_wake' = TRUE
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

Stage0_SubmitTask ==
  /\ sf_submit_task_pc = "IDLE"
  /\ (sf_submit_task_wake = TRUE \/ (\E r \in reminders : r.name = "merge-task-submit-retry"))
  /\ ((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight # "none"))
  /\ sf_submit_task_arg' = state.in_flight
  /\ sf_submit_task_wake' = FALSE
  /\ sf_submit_task_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-task-submit-retry"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-task-submit-retry"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

SubmitTask_Resume ==
  \/ /\ ((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "RUNNING"], probes, {x \in reminders : x.name # "merge-task-submit-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-submit-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ sf_track_task_wake' = TRUE
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg)))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "RUNNING"], probes, {x \in reminders : x.name # "merge-task-submit-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-submit-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ sf_track_task_wake' = TRUE
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg)))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-task-submit-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-task-submit-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg)))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_submit_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-task-submit-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-submit-retry"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_submit_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_submit_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_submit_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-task-submit-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-submit-retry"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_submit_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_submit_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight = sf_submit_task_arg)))
     /\ sf_submit_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_submit_task_pc' = "IDLE"
     /\ UNCHANGED sf_submit_task_wake
     /\ sf_submit_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

Stage0_TrackTask ==
  /\ sf_track_task_pc = "IDLE"
  /\ (sf_track_task_wake = TRUE \/ (\E r \in reminders : r.name = "merge-task-poll"))
  /\ ((state.in_flight # "none") /\ (((state.dispatch_phase = "RUNNING") \/ (((state.dispatch_phase = "CANCELING") /\ ~(state.cancel_pending))))))
  /\ sf_track_task_arg' = state.in_flight
  /\ sf_track_task_wake' = FALSE
  /\ sf_track_task_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-task-poll"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-task-poll"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

TrackTask_Resume ==
  \/ /\ (((state.in_flight = sf_track_task_arg) /\ (state.dispatch_phase # "IDLE")) /\ (state.dispatch_phase # "ADOPTING"))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-task-poll", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-task-poll", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~((((state.in_flight = sf_track_task_arg) /\ (state.dispatch_phase # "IDLE")) /\ (state.dispatch_phase # "ADOPTING")))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (((state.in_flight = sf_track_task_arg) /\ (state.dispatch_phase # "IDLE")) /\ (state.dispatch_phase # "ADOPTING"))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "ADOPTING"], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ sf_adopt_terminal_wake' = TRUE
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~((((state.in_flight = sf_track_task_arg) /\ (state.dispatch_phase # "IDLE")) /\ (state.dispatch_phase # "ADOPTING")))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ ~((("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg)))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ ~((("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg)))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg)))
     /\ ((state.dispatch_phase = "RUNNING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg)))
     /\ ((state.dispatch_phase = "RUNNING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg)))
     /\ ~(((state.dispatch_phase = "RUNNING") /\ (state.in_flight = sf_track_task_arg)))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ ~((("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg)))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ (("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [[state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"] EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>> \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"][sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ ~((("IDLE" = "RUNNING") /\ ("none" = sf_track_task_arg)))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg)))
     /\ ((state.dispatch_phase = "RUNNING") /\ (state.in_flight = sf_track_task_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg)))
     /\ ((state.dispatch_phase = "RUNNING") /\ (state.in_flight = sf_track_task_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_track_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_track_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "CANCELING") /\ (state.in_flight = sf_track_task_arg)))
     /\ ~(((state.dispatch_phase = "RUNNING") /\ (state.in_flight = sf_track_task_arg)))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (((state.in_flight = sf_track_task_arg) /\ (state.dispatch_phase # "IDLE")) /\ (state.dispatch_phase # "ADOPTING"))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-task-poll", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-task-poll", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~((((state.in_flight = sf_track_task_arg) /\ (state.dispatch_phase # "IDLE")) /\ (state.dispatch_phase # "ADOPTING")))
     /\ sf_track_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_track_task_pc' = "IDLE"
     /\ UNCHANGED sf_track_task_wake
     /\ sf_track_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

Stage0_AdoptTerminal ==
  /\ sf_adopt_terminal_pc = "IDLE"
  /\ (sf_adopt_terminal_wake = TRUE \/ (\E r \in reminders : r.name = "merge-adopt-retry"))
  /\ ((state.dispatch_phase = "ADOPTING") /\ (state.in_flight # "none"))
  /\ sf_adopt_terminal_arg' = state.in_flight
  /\ sf_adopt_terminal_wake' = FALSE
  /\ sf_adopt_terminal_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-adopt-retry"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-adopt-retry"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

AdoptTerminal_Resume ==
  \/ /\ ((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg))
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-adopt-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-adopt-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg)))
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.pending_acks = (state.pending_acks \cup {sf_adopt_terminal_arg}), !.ticket_runs = [state.ticket_runs EXCEPT ![sf_adopt_terminal_arg] = "none"]], probes, {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_adopt_terminal_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_adopt_terminal_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ sf_ack_terminal_wake' = TRUE
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.pending_acks = (state.pending_acks \cup {sf_adopt_terminal_arg}), !.ticket_runs = [state.ticket_runs EXCEPT ![sf_adopt_terminal_arg] = "none"]], probes, {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_adopt_terminal_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_adopt_terminal_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ sf_ack_terminal_wake' = TRUE
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg)))
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg))
     /\ (Len(state.queue) > 0)
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.pending_acks = (state.pending_acks \cup {sf_adopt_terminal_arg}), !.ticket_runs = [state.ticket_runs EXCEPT ![sf_adopt_terminal_arg] = "none"]], probes, {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ sf_ack_terminal_wake' = TRUE
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg))
     /\ ~((Len(state.queue) > 0))
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.pending_acks = (state.pending_acks \cup {sf_adopt_terminal_arg}), !.ticket_runs = [state.ticket_runs EXCEPT ![sf_adopt_terminal_arg] = "none"]], probes, {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-adopt-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ sf_ack_terminal_wake' = TRUE
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~(((state.dispatch_phase = "ADOPTING") /\ (state.in_flight = sf_adopt_terminal_arg)))
     /\ sf_adopt_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_adopt_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ sf_adopt_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

Stage0_AckTerminal ==
  /\ sf_ack_terminal_pc = "IDLE"
  /\ (sf_ack_terminal_wake = TRUE \/ (\E r \in reminders : r.name = "merge-task-ack-retry"))
  /\ (Cardinality(state.pending_acks) > 0)
  /\ \E peek1 \in state.pending_acks : (Cardinality(state.pending_acks) > 0 /\ sf_ack_terminal_arg' = peek1)
  /\ sf_ack_terminal_wake' = FALSE
  /\ sf_ack_terminal_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-task-ack-retry"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-task-ack-retry"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

AckTerminal_Resume ==
  \/ /\ (sf_ack_terminal_arg \in state.pending_acks)
     /\ (Cardinality((state.pending_acks \ {sf_ack_terminal_arg})) > 0)
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_acks = (state.pending_acks \ {sf_ack_terminal_arg})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ sf_ack_terminal_wake' = TRUE
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (sf_ack_terminal_arg \in state.pending_acks)
     /\ ~((Cardinality((state.pending_acks \ {sf_ack_terminal_arg})) > 0))
     /\ (((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0))
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_acks = (state.pending_acks \ {sf_ack_terminal_arg})], probes, {x \in reminders : x.name # "merge-task-ack-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-ack-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (sf_ack_terminal_arg \in state.pending_acks)
     /\ ~((Cardinality((state.pending_acks \ {sf_ack_terminal_arg})) > 0))
     /\ ~((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)))
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_acks = (state.pending_acks \ {sf_ack_terminal_arg})], probes, {x \in reminders : x.name # "merge-task-ack-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-ack-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~((sf_ack_terminal_arg \in state.pending_acks))
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-task-ack-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-task-ack-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (sf_ack_terminal_arg \in state.pending_acks)
     /\ (Cardinality((state.pending_acks \ {sf_ack_terminal_arg})) > 0)
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_acks = (state.pending_acks \ {sf_ack_terminal_arg})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ sf_ack_terminal_wake' = TRUE
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (sf_ack_terminal_arg \in state.pending_acks)
     /\ ~((Cardinality((state.pending_acks \ {sf_ack_terminal_arg})) > 0))
     /\ (((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0))
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_acks = (state.pending_acks \ {sf_ack_terminal_arg})], probes, {x \in reminders : x.name # "merge-task-ack-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-ack-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ (sf_ack_terminal_arg \in state.pending_acks)
     /\ ~((Cardinality((state.pending_acks \ {sf_ack_terminal_arg})) > 0))
     /\ ~((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)))
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_acks = (state.pending_acks \ {sf_ack_terminal_arg})], probes, {x \in reminders : x.name # "merge-task-ack-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-task-ack-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ /\ ~((sf_ack_terminal_arg \in state.pending_acks))
     /\ sf_ack_terminal_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_ack_terminal_pc' = "IDLE"
     /\ UNCHANGED sf_ack_terminal_wake
     /\ sf_ack_terminal_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

AdmitTicket ==
  \/ \E req_ticket_id \in Tickets :
     \E req_run_id \in Runs :
     /\ ((req_ticket_id # "") /\ (req_run_id # ""))
     /\ ~((\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ ((state.in_flight # req_ticket_id) /\ ~((req_ticket_id \in state.pending_acks)))
     /\ Len(state.queue) < MaxQueue
     /\ state' = CanonicalizeState([state EXCEPT !.queue = Append(state.queue, req_ticket_id), !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = req_run_id]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ \E req_ticket_id \in Tickets :
     \E req_run_id \in Runs :
     /\ ((req_ticket_id # "") /\ (req_run_id # ""))
     /\ ~((\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ ~(((state.in_flight # req_ticket_id) /\ ~((req_ticket_id \in state.pending_acks))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ \E req_ticket_id \in Tickets :
     \E req_run_id \in Runs :
     /\ ((req_ticket_id # "") /\ (req_run_id # ""))
     /\ ((\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id) \/ (state.in_flight = req_ticket_id))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

CancelQueuedTicket ==
  \/ \E req_ticket_id \in Tickets :
     /\ ((req_ticket_id # "") /\ (\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) = 0)
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, {x \in reminders : x.name # "merge-slot-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-slot-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ \E req_ticket_id \in Tickets :
     /\ ((req_ticket_id # "") /\ (\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) = 0)
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, {x \in reminders : x.name # "merge-slot-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-slot-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ \E req_ticket_id \in Tickets :
     /\ ((req_ticket_id # "") /\ (\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ ~((Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) = 0))
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ \E req_ticket_id \in Tickets :
     /\ ((req_ticket_id # "") /\ (\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ ~((Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) = 0))
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

RequestCancelInFlight ==
  \/ \E req_ticket_id \in Tickets :
     /\ (((req_ticket_id # "") /\ (state.in_flight = req_ticket_id)) /\ ((((state.dispatch_phase = "SUBMITTING") \/ (state.dispatch_phase = "RUNNING")) \/ (state.dispatch_phase = "CANCELING"))))
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = TRUE, !.dispatch_phase = "CANCELING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ sf_cancel_in_flight_task_wake' = TRUE
     /\ UNCHANGED sf_cancel_in_flight_task_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (((req_ticket_id # "") /\ (state.in_flight = req_ticket_id)) /\ ((((state.dispatch_phase = "SUBMITTING") \/ (state.dispatch_phase = "RUNNING")) \/ (state.dispatch_phase = "CANCELING"))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

Stage0_CancelInFlightTask ==
  /\ sf_cancel_in_flight_task_pc = "IDLE"
  /\ (sf_cancel_in_flight_task_wake = TRUE \/ (\E r \in reminders : r.name = "merge-cancel-retry"))
  /\ ((state.cancel_pending /\ (state.in_flight # "none")) /\ (state.dispatch_phase = "CANCELING"))
  /\ sf_cancel_in_flight_task_arg' = state.in_flight
  /\ sf_cancel_in_flight_task_wake' = FALSE
  /\ sf_cancel_in_flight_task_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-cancel-retry"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-cancel-retry"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg

CancelInFlightTask_Resume ==
  \/ /\ (((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending)
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE], probes, {x \in (reminders \cup {[name |-> "merge-task-poll", epoch |-> 0]}) : x.name # "merge-cancel-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in (reminders \cup {[name |-> "merge-task-poll", epoch |-> 0]}) : x.name # "merge-cancel-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ sf_track_task_wake' = TRUE
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ ~((((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending))
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ (((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending)
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = TRUE], probes, (reminders \cup {[name |-> "merge-cancel-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-cancel-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ ~((((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending))
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ (((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending)
     /\ (Len(state.queue) > 0)
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_cancel_in_flight_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ (((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending)
     /\ ~((Len(state.queue) > 0))
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_cancel_in_flight_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ ~((((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending))
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ (((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending)
     /\ (Len(state.queue) > 0)
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_cancel_in_flight_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_cancel_in_flight_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_cancel_in_flight_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ (((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending)
     /\ ~((Len(state.queue) > 0))
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.cancel_pending = FALSE, !.dispatch_phase = "IDLE", !.in_flight = "none", !.ticket_runs = [state.ticket_runs EXCEPT ![sf_cancel_in_flight_task_arg] = "none"]], probes, {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-cancel-retry" /\ x.name # "merge-task-poll"}
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_cancel_in_flight_task_arg], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_cancel_in_flight_task_arg], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
  \/ /\ ~((((state.in_flight = sf_cancel_in_flight_task_arg) /\ (state.dispatch_phase = "CANCELING")) /\ state.cancel_pending))
     /\ sf_cancel_in_flight_task_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_cancel_in_flight_task_pc' = "IDLE"
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ sf_cancel_in_flight_task_arg' = "none"
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg

GetMergeState ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg
     /\ UNCHANGED sf_submit_task_pc
     /\ UNCHANGED sf_submit_task_wake
     /\ UNCHANGED sf_submit_task_arg
     /\ UNCHANGED sf_track_task_pc
     /\ UNCHANGED sf_track_task_wake
     /\ UNCHANGED sf_track_task_arg
     /\ UNCHANGED sf_adopt_terminal_pc
     /\ UNCHANGED sf_adopt_terminal_wake
     /\ UNCHANGED sf_adopt_terminal_arg
     /\ UNCHANGED sf_ack_terminal_pc
     /\ UNCHANGED sf_ack_terminal_wake
     /\ UNCHANGED sf_ack_terminal_arg
     /\ UNCHANGED sf_cancel_in_flight_task_pc
     /\ UNCHANGED sf_cancel_in_flight_task_wake
     /\ UNCHANGED sf_cancel_in_flight_task_arg

PublishHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \notin network
  /\ network' = network \cup {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)
     \/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

RetryHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \in network
  /\ network' = {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg
  /\ UNCHANGED sf_submit_task_pc
  /\ UNCHANGED sf_submit_task_wake
  /\ UNCHANGED sf_submit_task_arg
  /\ UNCHANGED sf_track_task_pc
  /\ UNCHANGED sf_track_task_wake
  /\ UNCHANGED sf_track_task_arg
  /\ UNCHANGED sf_adopt_terminal_pc
  /\ UNCHANGED sf_adopt_terminal_wake
  /\ UNCHANGED sf_adopt_terminal_arg
  /\ UNCHANGED sf_ack_terminal_pc
  /\ UNCHANGED sf_ack_terminal_wake
  /\ UNCHANGED sf_ack_terminal_arg
  /\ UNCHANGED sf_cancel_in_flight_task_pc
  /\ UNCHANGED sf_cancel_in_flight_task_wake
  /\ UNCHANGED sf_cancel_in_flight_task_arg

Next ==
  \/ Stage0_TryDispatch
  \/ TryDispatch_Resume
  \/ Stage0_SubmitTask
  \/ SubmitTask_Resume
  \/ Stage0_TrackTask
  \/ TrackTask_Resume
  \/ Stage0_AdoptTerminal
  \/ AdoptTerminal_Resume
  \/ Stage0_AckTerminal
  \/ AckTerminal_Resume
  \/ AdmitTicket
  \/ CancelQueuedTicket
  \/ RequestCancelInFlight
  \/ Stage0_CancelInFlightTask
  \/ CancelInFlightTask_Resume
  \/ GetMergeState
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_TryDispatch) /\ WF_vars(TryDispatch_Resume) /\ WF_vars(Stage0_SubmitTask) /\ WF_vars(SubmitTask_Resume) /\ WF_vars(Stage0_TrackTask) /\ WF_vars(TrackTask_Resume) /\ WF_vars(Stage0_AdoptTerminal) /\ WF_vars(AdoptTerminal_Resume) /\ WF_vars(Stage0_AckTerminal) /\ WF_vars(AckTerminal_Resume) /\ WF_vars(Stage0_CancelInFlightTask) /\ WF_vars(CancelInFlightTask_Resume)

Live_TryDispatchProgress ==
  []((((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ ~((sf_try_dispatch_arg \in state.pending_acks))) /\ sf_try_dispatch_pc = "IDLE") => <>(sf_try_dispatch_pc # "IDLE" \/ ~((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ ~((sf_try_dispatch_arg \in state.pending_acks)))))

Live_SubmitTaskProgress ==
  [](((((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight # "none"))) /\ sf_submit_task_pc = "IDLE") => <>(sf_submit_task_pc # "IDLE" \/ ~(((state.dispatch_phase = "SUBMITTING") /\ (state.in_flight # "none")))))

Live_TrackTaskProgress ==
  [](((((state.in_flight # "none") /\ (((state.dispatch_phase = "RUNNING") \/ (((state.dispatch_phase = "CANCELING") /\ ~(state.cancel_pending))))))) /\ sf_track_task_pc = "IDLE") => <>(sf_track_task_pc # "IDLE" \/ ~(((state.in_flight # "none") /\ (((state.dispatch_phase = "RUNNING") \/ (((state.dispatch_phase = "CANCELING") /\ ~(state.cancel_pending)))))))))

Live_AdoptTerminalProgress ==
  [](((((state.dispatch_phase = "ADOPTING") /\ (state.in_flight # "none"))) /\ sf_adopt_terminal_pc = "IDLE") => <>(sf_adopt_terminal_pc # "IDLE" \/ ~(((state.dispatch_phase = "ADOPTING") /\ (state.in_flight # "none")))))

Live_AckTerminalProgress ==
  []((((Cardinality(state.pending_acks) > 0) /\ Cardinality(state.pending_acks) > 0) /\ sf_ack_terminal_pc = "IDLE") => <>(sf_ack_terminal_pc # "IDLE" \/ ~((Cardinality(state.pending_acks) > 0) /\ Cardinality(state.pending_acks) > 0)))

Live_CancelInFlightTaskProgress ==
  [](((((state.cancel_pending /\ (state.in_flight # "none")) /\ (state.dispatch_phase = "CANCELING"))) /\ sf_cancel_in_flight_task_pc = "IDLE") => <>(sf_cancel_in_flight_task_pc # "IDLE" \/ ~(((state.cancel_pending /\ (state.in_flight # "none")) /\ (state.dispatch_phase = "CANCELING")))))

====
