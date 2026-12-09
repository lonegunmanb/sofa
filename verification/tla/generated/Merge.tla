---- MODULE Merge ----
EXTENDS Naturals, Sequences, FiniteSets

ClaimKeys == {"c1", "c2"}
Claims == {"c1", "c2"}
Runs == {"r1"}
Tickets == {"t1", "t2"}
Workers == {"w1"}

MaxOutbox == 3
MaxEpoch == 2
MaxFaults == 2
MaxLatestEpoch == 2
MaxQueue == 2

MessageSet == [kind : {"MERGE_TO_RUN"}, actor : {"RunActor"}, subject : {"none", "r1"}, event : {"OnMergeCandidateResult"}]

ReminderSet == [name : {"merge-claim-release-retry", "merge-slot-retry"}, epoch : 0..MaxEpoch]

VARIABLES state, outbox, network, reminders, probes, sf_try_dispatch_pc, sf_try_dispatch_wake, sf_try_dispatch_arg1, sf_try_dispatch_arg2, sf_launch_claimed_pc, sf_launch_claimed_wake, sf_launch_claimed_arg1, sf_launch_claimed_arg2, sf_sweep_releases_pc, sf_sweep_releases_wake, sf_sweep_releases_arg

vars == <<state, outbox, network, reminders, probes, sf_try_dispatch_pc, sf_try_dispatch_wake, sf_try_dispatch_arg1, sf_try_dispatch_arg2, sf_launch_claimed_pc, sf_launch_claimed_wake, sf_launch_claimed_arg1, sf_launch_claimed_arg2, sf_sweep_releases_pc, sf_sweep_releases_wake, sf_sweep_releases_arg>>

StateSet == [queue : Seq(Tickets), ticket_claims : [Tickets -> {"none", "c1", "c2"}], ticket_runs : [Tickets -> {"none", "r1"}], dispatch_phase : {"IDLE", "CLAIMED", "RUNNING"}, in_flight : {"none", "t1", "t2"}, in_flight_claim : {"none", "c1", "c2"}, latest_epoch : 0..MaxLatestEpoch, pending_releases : SUBSET Claims]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}
  /\ sf_try_dispatch_pc \in {"IDLE", "WAIT_1"}
  /\ sf_try_dispatch_wake \in BOOLEAN
  /\ sf_try_dispatch_arg1 \in Tickets \cup {"none"}
  /\ sf_try_dispatch_arg2 \in {"none", "c1", "c2"} \cup {"none"}
  /\ sf_launch_claimed_pc \in {"IDLE", "WAIT_1"}
  /\ sf_launch_claimed_wake \in BOOLEAN
  /\ sf_launch_claimed_arg1 \in {"none", "t1", "t2"} \cup {"none"}
  /\ sf_launch_claimed_arg2 \in {"none", "c1", "c2"} \cup {"none"}
  /\ sf_sweep_releases_pc \in {"IDLE", "WAIT_1"}
  /\ sf_sweep_releases_wake \in BOOLEAN
  /\ sf_sweep_releases_arg \in Claims \cup {"none"}

Init ==
  /\ state = [queue |-> <<>>, ticket_claims |-> [k \in Tickets |-> "none"], ticket_runs |-> [k \in Tickets |-> "none"], dispatch_phase |-> "IDLE", in_flight |-> "none", in_flight_claim |-> "none", latest_epoch |-> 0, pending_releases |-> {}]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}
  /\ sf_try_dispatch_pc = "IDLE"
  /\ sf_try_dispatch_wake = FALSE
  /\ sf_try_dispatch_arg1 = "none"
  /\ sf_try_dispatch_arg2 = "none"
  /\ sf_launch_claimed_pc = "IDLE"
  /\ sf_launch_claimed_wake = FALSE
  /\ sf_launch_claimed_arg1 = "none"
  /\ sf_launch_claimed_arg2 = "none"
  /\ sf_sweep_releases_pc = "IDLE"
  /\ sf_sweep_releases_wake = FALSE
  /\ sf_sweep_releases_arg = "none"

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

Stage0_TryDispatch ==
  /\ sf_try_dispatch_pc = "IDLE"
  /\ (sf_try_dispatch_wake = TRUE \/ (\E r \in reminders : r.name = "merge-slot-retry"))
  /\ (((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0))
  /\ (state.ticket_claims[Head(state.queue)] # "none")
  /\ sf_try_dispatch_arg1' = Head(state.queue)
  /\ sf_try_dispatch_arg2' = state.ticket_claims[sf_try_dispatch_arg1']
  /\ sf_try_dispatch_wake' = FALSE
  /\ sf_try_dispatch_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-slot-retry"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-slot-retry"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_launch_claimed_pc
  /\ UNCHANGED sf_launch_claimed_wake
  /\ UNCHANGED sf_launch_claimed_arg1
  /\ UNCHANGED sf_launch_claimed_arg2
  /\ UNCHANGED sf_sweep_releases_pc
  /\ UNCHANGED sf_sweep_releases_wake
  /\ UNCHANGED sf_sweep_releases_arg

TryDispatch_Resume ==
  \/ /\ (((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1))
     /\ (Len(Tail(state.queue)) > 0)
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.queue = Tail(state.queue), !.ticket_claims = [state.ticket_claims EXCEPT ![sf_try_dispatch_arg1] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![sf_try_dispatch_arg1] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_try_dispatch_arg1], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_try_dispatch_arg1], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ (((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1))
     /\ ~((Len(Tail(state.queue)) > 0))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.queue = Tail(state.queue), !.ticket_claims = [state.ticket_claims EXCEPT ![sf_try_dispatch_arg1] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![sf_try_dispatch_arg1] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_try_dispatch_arg1], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_try_dispatch_arg1], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~((((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1)))
     /\ (Len(state.queue) > 0)
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~((((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1)))
     /\ ~((Len(state.queue) > 0))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~((\E i \in DOMAIN state.queue : state.queue[i] = sf_try_dispatch_arg1))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {sf_try_dispatch_arg2})], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(~((\E i \in DOMAIN state.queue : state.queue[i] = sf_try_dispatch_arg1)))
     /\ ((Len(state.queue) > 0) /\ (Head(state.queue) = sf_try_dispatch_arg1))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-slot-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-slot-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(~((\E i \in DOMAIN state.queue : state.queue[i] = sf_try_dispatch_arg1)))
     /\ ~(((Len(state.queue) > 0) /\ (Head(state.queue) = sf_try_dispatch_arg1)))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "CLAIMED", !.in_flight = sf_try_dispatch_arg1, !.in_flight_claim = sf_try_dispatch_arg2, !.queue = Tail(state.queue)], probes, {x \in reminders : x.name # "merge-slot-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-slot-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ sf_launch_claimed_wake' = TRUE
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1)))
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {sf_try_dispatch_arg2})], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ (Head(state.queue) = sf_try_dispatch_arg1)))
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)))
     /\ sf_try_dispatch_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {sf_try_dispatch_arg2})], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_try_dispatch_pc' = "IDLE"
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg

Stage0_LaunchClaimed ==
  /\ sf_launch_claimed_pc = "IDLE"
  /\ sf_launch_claimed_wake = TRUE
  /\ (((state.dispatch_phase = "CLAIMED") /\ (state.in_flight # "none")) /\ (state.in_flight_claim # "none"))
  /\ sf_launch_claimed_arg1' = state.in_flight
  /\ sf_launch_claimed_arg2' = state.in_flight_claim
  /\ sf_launch_claimed_wake' = FALSE
  /\ sf_launch_claimed_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg1
  /\ UNCHANGED sf_try_dispatch_arg2
  /\ UNCHANGED sf_sweep_releases_pc
  /\ UNCHANGED sf_sweep_releases_wake
  /\ UNCHANGED sf_sweep_releases_arg

LaunchClaimed_Resume ==
  \/ /\ (((state.dispatch_phase = "CLAIMED") /\ (state.in_flight = sf_launch_claimed_arg1)) /\ (state.in_flight_claim = sf_launch_claimed_arg2))
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~((((state.dispatch_phase = "CLAIMED") /\ (state.in_flight = sf_launch_claimed_arg1)) /\ (state.in_flight_claim = sf_launch_claimed_arg2)))
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ((state.in_flight = sf_launch_claimed_arg1) /\ (state.in_flight_claim = sf_launch_claimed_arg2))
     /\ Len(state.queue) < MaxQueue
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {sf_launch_claimed_arg2}), !.queue = <<sf_launch_claimed_arg1>> \o state.queue], probes, (reminders \cup {[name |-> "merge-slot-retry", epoch |-> 0], [name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-slot-retry", epoch |-> 0], [name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(((state.in_flight = sf_launch_claimed_arg1) /\ (state.in_flight_claim = sf_launch_claimed_arg2)))
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {sf_launch_claimed_arg2})], probes, (reminders \cup {[name |-> "merge-slot-retry", epoch |-> 0], [name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-slot-retry", epoch |-> 0], [name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ((state.in_flight = sf_launch_claimed_arg1) /\ (state.in_flight_claim = sf_launch_claimed_arg2))
     /\ (Len(state.queue) > 0)
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {sf_launch_claimed_arg2}), !.ticket_claims = [state.ticket_claims EXCEPT ![sf_launch_claimed_arg1] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![sf_launch_claimed_arg1] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ((state.in_flight = sf_launch_claimed_arg1) /\ (state.in_flight_claim = sf_launch_claimed_arg2))
     /\ ~((Len(state.queue) > 0))
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {sf_launch_claimed_arg2}), !.ticket_claims = [state.ticket_claims EXCEPT ![sf_launch_claimed_arg1] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![sf_launch_claimed_arg1] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(((state.in_flight = sf_launch_claimed_arg1) /\ (state.in_flight_claim = sf_launch_claimed_arg2)))
     /\ (Len(state.queue) > 0)
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {sf_launch_claimed_arg2}), !.ticket_claims = [state.ticket_claims EXCEPT ![sf_launch_claimed_arg1] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![sf_launch_claimed_arg1] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ /\ ~(((state.in_flight = sf_launch_claimed_arg1) /\ (state.in_flight_claim = sf_launch_claimed_arg2)))
     /\ ~((Len(state.queue) > 0))
     /\ sf_launch_claimed_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {sf_launch_claimed_arg2}), !.ticket_claims = [state.ticket_claims EXCEPT ![sf_launch_claimed_arg1] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![sf_launch_claimed_arg1] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[sf_launch_claimed_arg1], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ sf_launch_claimed_pc' = "IDLE"
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg

Stage0_SweepReleases ==
  /\ sf_sweep_releases_pc = "IDLE"
  /\ (sf_sweep_releases_wake = TRUE \/ (\E r \in reminders : r.name = "merge-claim-release-retry"))
  /\ (Cardinality(state.pending_releases) > 0)
  /\ \E peek1 \in state.pending_releases : (Cardinality(state.pending_releases) > 0 /\ sf_sweep_releases_arg' = peek1)
  /\ sf_sweep_releases_wake' = FALSE
  /\ sf_sweep_releases_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, {r \in reminders : r.name # "merge-claim-release-retry"})
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ reminders' = {r \in reminders : r.name # "merge-claim-release-retry"}
  /\ UNCHANGED probes
  /\ UNCHANGED sf_try_dispatch_pc
  /\ UNCHANGED sf_try_dispatch_wake
  /\ UNCHANGED sf_try_dispatch_arg1
  /\ UNCHANGED sf_try_dispatch_arg2
  /\ UNCHANGED sf_launch_claimed_pc
  /\ UNCHANGED sf_launch_claimed_wake
  /\ UNCHANGED sf_launch_claimed_arg1
  /\ UNCHANGED sf_launch_claimed_arg2

SweepReleases_Resume ==
  \/ /\ (Cardinality((state.pending_releases \ {sf_sweep_releases_arg})) > 0)
     /\ sf_sweep_releases_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \ {sf_sweep_releases_arg})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_sweep_releases_pc' = "IDLE"
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
  \/ /\ ~((Cardinality((state.pending_releases \ {sf_sweep_releases_arg})) > 0))
     /\ sf_sweep_releases_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \ {sf_sweep_releases_arg})], probes, {x \in reminders : x.name # "merge-claim-release-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "merge-claim-release-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_sweep_releases_pc' = "IDLE"
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
  \/ /\ sf_sweep_releases_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_sweep_releases_pc' = "IDLE"
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2

AdmitTicket ==
  \/ \E req_ticket_id \in Tickets :
     \E req_claim_key \in ClaimKeys :
     \E req_run_id \in Runs :
     /\ (((req_ticket_id # "") /\ (req_claim_key # "")) /\ (req_run_id # ""))
     /\ ~((\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id))
     /\ Len(state.queue) < MaxQueue
     /\ state' = CanonicalizeState([state EXCEPT !.queue = Append(state.queue, req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = req_claim_key], !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = req_run_id]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     \E req_claim_key \in ClaimKeys :
     \E req_run_id \in Runs :
     /\ (((req_ticket_id # "") /\ (req_claim_key # "")) /\ (req_run_id # ""))
     /\ ((\E i \in DOMAIN state.queue : state.queue[i] = req_ticket_id) \/ (state.in_flight = req_ticket_id))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg

ReportOutcome ==
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ (state.in_flight = req_ticket_id)
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ ~((state.in_flight = req_ticket_id))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ (state.in_flight = req_ticket_id)
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ ~((state.in_flight = req_ticket_id))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"], !.ticket_runs = [state.ticket_runs EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ Len(outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "MERGE_TO_RUN", actor |-> "RunActor", subject |-> state.ticket_runs[req_ticket_id], event |-> "OnMergeCandidateResult"]>>
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg

CancelTicket ==
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(SelectSeq(state.queue, LAMBDA x : x # req_ticket_id)) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.queue = SelectSeq(state.queue, LAMBDA x : x # req_ticket_id), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ (state.in_flight = req_ticket_id)
     /\ (("IDLE" = "IDLE") /\ (Len(state.queue) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ (state.in_flight = req_ticket_id)
     /\ ~((("IDLE" = "IDLE") /\ (Len(state.queue) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ ~((state.in_flight = req_ticket_id))
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ ~((state.in_flight = req_ticket_id))
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ (state.in_flight = req_ticket_id)
     /\ (("IDLE" = "IDLE") /\ (Len(state.queue) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ (state.in_flight = req_ticket_id)
     /\ ~((("IDLE" = "IDLE") /\ (Len(state.queue) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ ~((state.in_flight = req_ticket_id))
     /\ ((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ ~((state.in_flight = req_ticket_id))
     /\ ~(((state.dispatch_phase = "IDLE") /\ (Len(state.queue) > 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.ticket_claims = [state.ticket_claims EXCEPT ![req_ticket_id] = "none"]], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg

WorkerDeadTicket ==
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ (state.in_flight = req_ticket_id)
     /\ Len(state.queue) < MaxQueue
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]}), !.queue = <<req_ticket_id>> \o state.queue], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ (state.ticket_claims[req_ticket_id] # "none")
     /\ ~((state.in_flight = req_ticket_id))
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {state.ticket_claims[req_ticket_id]})], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ (state.in_flight = req_ticket_id)
     /\ Len(state.queue) < MaxQueue
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_phase = "IDLE", !.in_flight = "none", !.in_flight_claim = "none", !.queue = <<req_ticket_id>> \o state.queue], probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ ~((state.ticket_claims[req_ticket_id] # "none"))
     /\ ~((state.in_flight = req_ticket_id))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "merge-claim-release-retry", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ sf_try_dispatch_wake' = TRUE
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ sf_sweep_releases_wake' = TRUE
     /\ UNCHANGED sf_sweep_releases_arg
  \/ \E req_ticket_id \in Tickets :
     /\ (req_ticket_id # "")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg

GetMergeState ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_try_dispatch_pc
     /\ UNCHANGED sf_try_dispatch_wake
     /\ UNCHANGED sf_try_dispatch_arg1
     /\ UNCHANGED sf_try_dispatch_arg2
     /\ UNCHANGED sf_launch_claimed_pc
     /\ UNCHANGED sf_launch_claimed_wake
     /\ UNCHANGED sf_launch_claimed_arg1
     /\ UNCHANGED sf_launch_claimed_arg2
     /\ UNCHANGED sf_sweep_releases_pc
     /\ UNCHANGED sf_sweep_releases_wake
     /\ UNCHANGED sf_sweep_releases_arg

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
  /\ UNCHANGED sf_try_dispatch_arg1
  /\ UNCHANGED sf_try_dispatch_arg2
  /\ UNCHANGED sf_launch_claimed_pc
  /\ UNCHANGED sf_launch_claimed_wake
  /\ UNCHANGED sf_launch_claimed_arg1
  /\ UNCHANGED sf_launch_claimed_arg2
  /\ UNCHANGED sf_sweep_releases_pc
  /\ UNCHANGED sf_sweep_releases_wake
  /\ UNCHANGED sf_sweep_releases_arg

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
  /\ UNCHANGED sf_try_dispatch_arg1
  /\ UNCHANGED sf_try_dispatch_arg2
  /\ UNCHANGED sf_launch_claimed_pc
  /\ UNCHANGED sf_launch_claimed_wake
  /\ UNCHANGED sf_launch_claimed_arg1
  /\ UNCHANGED sf_launch_claimed_arg2
  /\ UNCHANGED sf_sweep_releases_pc
  /\ UNCHANGED sf_sweep_releases_wake
  /\ UNCHANGED sf_sweep_releases_arg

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
  /\ UNCHANGED sf_try_dispatch_arg1
  /\ UNCHANGED sf_try_dispatch_arg2
  /\ UNCHANGED sf_launch_claimed_pc
  /\ UNCHANGED sf_launch_claimed_wake
  /\ UNCHANGED sf_launch_claimed_arg1
  /\ UNCHANGED sf_launch_claimed_arg2
  /\ UNCHANGED sf_sweep_releases_pc
  /\ UNCHANGED sf_sweep_releases_wake
  /\ UNCHANGED sf_sweep_releases_arg

Next ==
  \/ Stage0_TryDispatch
  \/ TryDispatch_Resume
  \/ Stage0_LaunchClaimed
  \/ LaunchClaimed_Resume
  \/ Stage0_SweepReleases
  \/ SweepReleases_Resume
  \/ AdmitTicket
  \/ ReportOutcome
  \/ CancelTicket
  \/ WorkerDeadTicket
  \/ GetMergeState
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_TryDispatch) /\ WF_vars(TryDispatch_Resume) /\ WF_vars(Stage0_LaunchClaimed) /\ WF_vars(LaunchClaimed_Resume) /\ WF_vars(Stage0_SweepReleases) /\ WF_vars(SweepReleases_Resume)

Live_TryDispatchProgress ==
  []((((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ (state.ticket_claims[Head(state.queue)] # "none")) /\ sf_try_dispatch_pc = "IDLE") => <>(sf_try_dispatch_pc # "IDLE" \/ ~((((state.dispatch_phase = "IDLE") /\ (state.in_flight = "none")) /\ (Len(state.queue) > 0)) /\ (state.ticket_claims[Head(state.queue)] # "none"))))

Live_LaunchClaimedProgress ==
  []((((((state.dispatch_phase = "CLAIMED") /\ (state.in_flight # "none")) /\ (state.in_flight_claim # "none"))) /\ sf_launch_claimed_pc = "IDLE") => <>(sf_launch_claimed_pc # "IDLE" \/ ~((((state.dispatch_phase = "CLAIMED") /\ (state.in_flight # "none")) /\ (state.in_flight_claim # "none")))))

Live_SweepReleasesProgress ==
  []((((Cardinality(state.pending_releases) > 0) /\ Cardinality(state.pending_releases) > 0) /\ sf_sweep_releases_pc = "IDLE") => <>(sf_sweep_releases_pc # "IDLE" \/ ~((Cardinality(state.pending_releases) > 0) /\ Cardinality(state.pending_releases) > 0)))

====
