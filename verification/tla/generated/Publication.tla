---- MODULE Publication ----
EXTENDS Naturals, Sequences, FiniteSets

ExpectedVersions == {"v0", "v1", "v2"}
Leases == {"l1", "l2"}
Nodes == {"n1"}
Ops == {"o1", "o2"}
Tips == {"v0", "v1", "v2"}
Versions == {"v0", "v1", "v2"}
Workers == {"w1", "w2"}

MaxOutbox == 4
MaxConfirmedEpoch == 2
MaxDownstreamReleaseCount == 1
MaxEpoch == 2
MaxExpectedGeneration == 2
MaxExpectedOpGeneration == 3
MaxGeneration == 3
MaxMergeReleaseCount == 1
MaxObservedGeneration == 3
MaxOpEpoch == 2
MaxRemoteGeneration == 3

ClampMaxConfirmedEpoch(v) == IF v <= MaxConfirmedEpoch THEN v ELSE MaxConfirmedEpoch
ClampMaxDownstreamReleaseCount(v) == IF v <= MaxDownstreamReleaseCount THEN v ELSE MaxDownstreamReleaseCount
ClampMaxEpoch(v) == IF v <= MaxEpoch THEN v ELSE MaxEpoch
ClampMaxExpectedGeneration(v) == IF v <= MaxExpectedGeneration THEN v ELSE MaxExpectedGeneration
ClampMaxMergeReleaseCount(v) == IF v <= MaxMergeReleaseCount THEN v ELSE MaxMergeReleaseCount
ClampMaxObservedGeneration(v) == IF v <= MaxObservedGeneration THEN v ELSE MaxObservedGeneration
ClampMaxOpEpoch(v) == IF v <= MaxOpEpoch THEN v ELSE MaxOpEpoch
ClampMaxRemoteGeneration(v) == IF v <= MaxRemoteGeneration THEN v ELSE MaxRemoteGeneration

MessageSet == [kind : {"PUBLICATION_TO_DOWNSTREAM", "PUBLICATION_TO_MERGE"}, actor : {"MergeActor", "RunActor"}, subject : {"r1"}, event : {"OnPublicationConfirmed", "OnPublicationReleased"}]

ReminderSet == [name : {"publication-ack-watchdog", "publication-reconcile-retry", "publication-release-downstream", "publication-release-merge"}, epoch : 0..MaxEpoch]

VARIABLES state, outbox, network, reminders, probes, sf_issue_push_pc, sf_issue_push_wake, sf_issue_push_arg1, sf_issue_push_arg2, sf_issue_push_arg3, sf_issue_push_arg4

vars == <<state, outbox, network, reminders, probes, sf_issue_push_pc, sf_issue_push_wake, sf_issue_push_arg1, sf_issue_push_arg2, sf_issue_push_arg3, sf_issue_push_arg4>>

StateSet == [node : {"none", "n1"}, worker : {"none", "w1", "w2"}, lease : {"none", "l1", "l2"}, epoch : 0..MaxEpoch, candidate_version : {"none", "v1", "v2"}, op_id : {"none", "o1", "o2"}, op_epoch : 0..MaxOpEpoch, target_version : {"none", "v1", "v2"}, expected_old_version : {"none", "v0", "v1", "v2"}, expected_generation : 0..MaxExpectedGeneration, remote_tip : {"v0", "v1", "v2"}, remote_generation : 0..MaxRemoteGeneration, observed_tip : {"v0", "v1", "v2"}, observed_generation : 0..MaxObservedGeneration, remote_readable : BOOLEAN, remote_stable : BOOLEAN, need_reconcile : BOOLEAN, phase : {"IDLE", "AUTHORIZED", "ISSUED", "REMOTE", "CONFIRMED", "UNKNOWN"}, confirmed_version : {"none", "v1", "v2"}, confirmed_epoch : 0..MaxConfirmedEpoch, merge_released : BOOLEAN, downstream_released : BOOLEAN, release_version : {"none", "v1", "v2"}, merge_release_count : 0..MaxMergeReleaseCount, downstream_release_count : 0..MaxDownstreamReleaseCount]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}
  /\ sf_issue_push_pc \in {"IDLE", "WAIT_1"}
  /\ sf_issue_push_wake \in BOOLEAN
  /\ sf_issue_push_arg1 \in {"none", "o1", "o2"} \cup {"none"}
  /\ sf_issue_push_arg2 \in {"none", "v1", "v2"} \cup {"none"}
  /\ sf_issue_push_arg3 \in {"none", "v0", "v1", "v2"} \cup {"none"}
  /\ sf_issue_push_arg4 \in {"none", "l1", "l2"} \cup {"none"}

Init ==
  /\ state = [node |-> "none", worker |-> "none", lease |-> "none", epoch |-> 0, candidate_version |-> "none", op_id |-> "none", op_epoch |-> 0, target_version |-> "none", expected_old_version |-> "none", expected_generation |-> 0, remote_tip |-> "v0", remote_generation |-> 0, observed_tip |-> "v0", observed_generation |-> 0, remote_readable |-> FALSE, remote_stable |-> FALSE, need_reconcile |-> FALSE, phase |-> "IDLE", confirmed_version |-> "none", confirmed_epoch |-> 0, merge_released |-> FALSE, downstream_released |-> FALSE, release_version |-> "none", merge_release_count |-> 0, downstream_release_count |-> 0]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}
  /\ sf_issue_push_pc = "IDLE"
  /\ sf_issue_push_wake = FALSE
  /\ sf_issue_push_arg1 = "none"
  /\ sf_issue_push_arg2 = "none"
  /\ sf_issue_push_arg3 = "none"
  /\ sf_issue_push_arg4 = "none"

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

AdmitCandidate ==
  \/ \E req_node \in Nodes :
     \E req_version \in Versions :
     \E req_epoch \in 0..MaxEpoch :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     /\ (((((req_node = "n1") /\ (((((((req_version = "v1") /\ (req_epoch = 1)) /\ (req_worker = "w1")) /\ (req_lease = "l1"))) \/ (((((req_version = "v2") /\ (req_epoch = 2)) /\ (req_worker = "w2")) /\ (req_lease = "l2")))))) /\ (req_epoch >= state.epoch)) /\ (((state.phase = "IDLE") \/ ((((state.phase = "CONFIRMED") /\ state.merge_released) /\ state.downstream_released))))) /\ ~(state.need_reconcile))
     /\ state' = CanonicalizeState([state EXCEPT !.candidate_version = req_version, !.epoch = ClampMaxEpoch(req_epoch), !.lease = req_lease, !.node = req_node, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.remote_readable = FALSE, !.worker = req_worker], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_node \in Nodes :
     \E req_version \in Versions :
     \E req_epoch \in 0..MaxEpoch :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     /\ (((((state.node = req_node) /\ (state.worker = req_worker)) /\ (state.lease = req_lease)) /\ (state.epoch = req_epoch)) /\ (state.candidate_version = req_version))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_node \in Nodes :
     \E req_version \in Versions :
     \E req_epoch \in 0..MaxEpoch :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

AuthorizePublish ==
  \/ \E req_op_id \in Ops :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     \E req_epoch \in 0..MaxEpoch :
     \E req_version \in Versions :
     \E req_expected_version \in ExpectedVersions :
     \E req_expected_generation \in 0..MaxExpectedGeneration :
     /\ (((((((((((req_op_id # "none") /\ (req_worker = state.worker)) /\ (req_lease = state.lease)) /\ (req_epoch = state.epoch)) /\ (req_version = state.candidate_version)) /\ (req_expected_version = state.remote_tip)) /\ (req_expected_generation = state.remote_generation)) /\ (req_version # req_expected_version)) /\ (req_version # state.confirmed_version)) /\ ~(state.need_reconcile)) /\ (((state.phase = "IDLE") \/ ((((state.phase = "CONFIRMED") /\ state.merge_released) /\ state.downstream_released)))))
     /\ state' = CanonicalizeState([state EXCEPT !.downstream_release_count = ClampMaxDownstreamReleaseCount(0), !.downstream_released = FALSE, !.expected_generation = ClampMaxExpectedGeneration(req_expected_generation), !.expected_old_version = req_expected_version, !.merge_release_count = ClampMaxMergeReleaseCount(0), !.merge_released = FALSE, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.op_epoch = ClampMaxOpEpoch(req_epoch), !.op_id = req_op_id, !.phase = "AUTHORIZED", !.release_version = "none", !.remote_readable = FALSE, !.remote_stable = FALSE, !.target_version = req_version], probes, {x \in reminders : x.name # "publication-release-merge" /\ x.name # "publication-release-downstream"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-release-merge" /\ x.name # "publication-release-downstream"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ sf_issue_push_wake' = TRUE
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_op_id \in Ops :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     \E req_epoch \in 0..MaxEpoch :
     \E req_version \in Versions :
     \E req_expected_version \in ExpectedVersions :
     \E req_expected_generation \in 0..MaxExpectedGeneration :
     /\ state.need_reconcile
     /\ state' = CanonicalizeState([state EXCEPT !.phase = "UNKNOWN"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_op_id \in Ops :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     \E req_epoch \in 0..MaxEpoch :
     \E req_version \in Versions :
     \E req_expected_version \in ExpectedVersions :
     \E req_expected_generation \in 0..MaxExpectedGeneration :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

Stage0_IssuePush ==
  /\ sf_issue_push_pc = "IDLE"
  /\ sf_issue_push_wake = TRUE
  /\ ((state.phase = "AUTHORIZED") /\ ~(state.need_reconcile))
  /\ sf_issue_push_arg1' = state.op_id
  /\ sf_issue_push_arg2' = state.target_version
  /\ sf_issue_push_arg3' = state.expected_old_version
  /\ sf_issue_push_arg4' = state.lease
  /\ sf_issue_push_wake' = FALSE
  /\ sf_issue_push_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

IssuePush_Resume ==
  \/ /\ ((((((state.op_id = sf_issue_push_arg1) /\ (state.target_version = sf_issue_push_arg2)) /\ (state.expected_old_version = sf_issue_push_arg3)) /\ (state.lease = sf_issue_push_arg4)) /\ (state.phase = "AUTHORIZED")) /\ ~(state.need_reconcile))
     /\ sf_issue_push_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.need_reconcile = FALSE, !.phase = "ISSUED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_issue_push_pc' = "IDLE"
     /\ UNCHANGED sf_issue_push_wake
     /\ sf_issue_push_arg1' = "none"
     /\ sf_issue_push_arg2' = "none"
     /\ sf_issue_push_arg3' = "none"
     /\ sf_issue_push_arg4' = "none"
  \/ /\ ((((((state.op_id = sf_issue_push_arg1) /\ (state.target_version = sf_issue_push_arg2)) /\ (state.expected_old_version = sf_issue_push_arg3)) /\ (state.lease = sf_issue_push_arg4)) /\ (state.phase = "AUTHORIZED")) /\ ~(state.need_reconcile))
     /\ sf_issue_push_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.need_reconcile = TRUE, !.phase = "UNKNOWN"], probes, (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_issue_push_pc' = "IDLE"
     /\ UNCHANGED sf_issue_push_wake
     /\ sf_issue_push_arg1' = "none"
     /\ sf_issue_push_arg2' = "none"
     /\ sf_issue_push_arg3' = "none"
     /\ sf_issue_push_arg4' = "none"
  \/ /\ ((((((state.op_id = sf_issue_push_arg1) /\ (state.target_version = sf_issue_push_arg2)) /\ (state.expected_old_version = sf_issue_push_arg3)) /\ (state.lease = sf_issue_push_arg4)) /\ (state.phase = "AUTHORIZED")) /\ ~(state.need_reconcile))
     /\ sf_issue_push_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.expected_generation = ClampMaxExpectedGeneration(0), !.expected_old_version = "none", !.need_reconcile = FALSE, !.op_epoch = ClampMaxOpEpoch(0), !.op_id = "none", !.phase = "IDLE", !.target_version = "none"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_issue_push_pc' = "IDLE"
     /\ UNCHANGED sf_issue_push_wake
     /\ sf_issue_push_arg1' = "none"
     /\ sf_issue_push_arg2' = "none"
     /\ sf_issue_push_arg3' = "none"
     /\ sf_issue_push_arg4' = "none"

RemoteUpdate ==
  \/ \E req_op_id \in Ops :
     \E req_epoch \in 0..MaxEpoch :
     \E req_version \in Versions :
     \E req_expected_version \in ExpectedVersions :
     \E req_expected_generation \in 0..MaxExpectedGeneration :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     /\ ((((((((((((req_op_id = state.op_id) /\ (req_epoch = state.op_epoch)) /\ (req_version = state.target_version)) /\ (req_expected_version = state.expected_old_version)) /\ (req_expected_generation = state.expected_generation)) /\ (req_worker = state.worker)) /\ (req_lease = state.lease)) /\ (state.phase = "ISSUED")) /\ ~(state.need_reconcile)) /\ (state.remote_tip = state.expected_old_version)) /\ (state.remote_generation = state.expected_generation)) /\ (state.remote_generation < 3))
     /\ state' = CanonicalizeState([state EXCEPT !.phase = "REMOTE", !.remote_generation = ClampMaxRemoteGeneration((state.remote_generation + 1)), !.remote_tip = req_version], probes, (reminders \cup {[name |-> "publication-ack-watchdog", epoch |-> state.op_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "publication-ack-watchdog", epoch |-> state.op_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_op_id \in Ops :
     \E req_epoch \in 0..MaxEpoch :
     \E req_version \in Versions :
     \E req_expected_version \in ExpectedVersions :
     \E req_expected_generation \in 0..MaxExpectedGeneration :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     /\ (((((((req_op_id = state.op_id) /\ (req_epoch = state.op_epoch)) /\ (req_version = state.target_version)) /\ (req_lease = state.lease)) /\ (state.phase = "ISSUED")) /\ ~(state.need_reconcile)) /\ (((state.remote_tip # state.expected_old_version) \/ (state.remote_generation # state.expected_generation))))
     /\ state' = CanonicalizeState([state EXCEPT !.need_reconcile = TRUE, !.phase = "UNKNOWN"], probes, (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_op_id \in Ops :
     \E req_epoch \in 0..MaxEpoch :
     \E req_version \in Versions :
     \E req_expected_version \in ExpectedVersions :
     \E req_expected_generation \in 0..MaxExpectedGeneration :
     \E req_worker \in Workers :
     \E req_lease \in Leases :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

ObserveRemote ==
  \/ \E req_epoch \in 0..MaxEpoch :
     \E req_readable \in BOOLEAN :
     \E req_tip \in Tips :
     \E req_generation \in 0..MaxGeneration :
     /\ ((req_epoch = state.op_epoch) /\ state.need_reconcile)
     /\ req_readable
     /\ state' = CanonicalizeState([state EXCEPT !.observed_generation = ClampMaxObservedGeneration(req_generation), !.observed_tip = req_tip, !.remote_readable = req_readable], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_epoch \in 0..MaxEpoch :
     \E req_readable \in BOOLEAN :
     \E req_tip \in Tips :
     \E req_generation \in 0..MaxGeneration :
     /\ ((req_epoch = state.op_epoch) /\ state.need_reconcile)
     /\ ~(req_readable)
     /\ state' = CanonicalizeState([state EXCEPT !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.remote_readable = req_readable], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_epoch \in 0..MaxEpoch :
     \E req_readable \in BOOLEAN :
     \E req_tip \in Tips :
     \E req_generation \in 0..MaxGeneration :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

Reconcile ==
  \/ \E req \in {r \in reminders : r.name = "publication-reconcile-retry"} :
     /\ ((((((req.epoch = state.op_epoch) /\ state.need_reconcile) /\ state.remote_readable) /\ (state.observed_tip = state.target_version)) /\ (state.observed_generation = (state.expected_generation + 1))) /\ (state.observed_generation <= 3))
     /\ state' = CanonicalizeState([state EXCEPT !.need_reconcile = FALSE, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.phase = "REMOTE", !.remote_generation = ClampMaxRemoteGeneration(state.observed_generation), !.remote_readable = FALSE, !.remote_stable = FALSE, !.remote_tip = state.observed_tip], probes, {x \in (reminders \cup {[name |-> "publication-ack-watchdog", epoch |-> state.op_epoch]}) : x.name # "publication-reconcile-retry"})
     /\ probes' = probes
     /\ reminders' = {x \in (reminders \cup {[name |-> "publication-ack-watchdog", epoch |-> state.op_epoch]}) : x.name # "publication-reconcile-retry"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-reconcile-retry"} :
     /\ (((((req.epoch = state.op_epoch) /\ state.need_reconcile) /\ state.remote_readable) /\ ~((((state.observed_tip = state.target_version) /\ (state.observed_generation = (state.expected_generation + 1)))))) /\ (state.observed_generation <= 3))
     /\ state' = CanonicalizeState([state EXCEPT !.downstream_release_count = ClampMaxDownstreamReleaseCount(0), !.downstream_released = FALSE, !.expected_generation = ClampMaxExpectedGeneration(0), !.expected_old_version = "none", !.merge_release_count = ClampMaxMergeReleaseCount(0), !.merge_released = FALSE, !.need_reconcile = FALSE, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.op_epoch = ClampMaxOpEpoch(0), !.op_id = "none", !.phase = "IDLE", !.release_version = "none", !.remote_generation = ClampMaxRemoteGeneration(state.observed_generation), !.remote_readable = FALSE, !.remote_stable = FALSE, !.remote_tip = state.observed_tip, !.target_version = "none"], probes, {x \in reminders : x.name # "publication-reconcile-retry" /\ x.name # "publication-ack-watchdog"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-reconcile-retry" /\ x.name # "publication-ack-watchdog"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-reconcile-retry"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

ReceiveAck ==
  \/ \E req \in {r \in reminders : r.name = "publication-ack-watchdog"} :
     /\ ((((((req.epoch = state.op_epoch) /\ (state.phase = "REMOTE")) /\ ~(state.need_reconcile)) /\ (state.remote_tip = state.target_version)) /\ (state.remote_generation = (state.expected_generation + 1))) /\ (state.remote_generation <= 3))
     /\ state' = CanonicalizeState([state EXCEPT !.confirmed_epoch = ClampMaxConfirmedEpoch(state.op_epoch), !.confirmed_version = state.target_version, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.phase = "CONFIRMED", !.remote_readable = FALSE, !.remote_stable = TRUE], probes, {x \in (reminders \cup {[name |-> "publication-release-merge", epoch |-> ClampMaxConfirmedEpoch(state.op_epoch)], [name |-> "publication-release-downstream", epoch |-> ClampMaxConfirmedEpoch(state.op_epoch)]}) : x.name # "publication-ack-watchdog"})
     /\ probes' = probes
     /\ reminders' = {x \in (reminders \cup {[name |-> "publication-release-merge", epoch |-> ClampMaxConfirmedEpoch(state.op_epoch)], [name |-> "publication-release-downstream", epoch |-> ClampMaxConfirmedEpoch(state.op_epoch)]}) : x.name # "publication-ack-watchdog"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-ack-watchdog"} :
     /\ (((req.epoch = state.confirmed_epoch) /\ (state.phase = "CONFIRMED")) /\ (state.confirmed_version # "none"))
     /\ state' = CanonicalizeState(state, probes, {x \in reminders : x.name # "publication-ack-watchdog"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-ack-watchdog"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-ack-watchdog"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

ReleaseMerge ==
  \/ \E req \in {r \in reminders : r.name = "publication-release-merge"} :
     /\ (((((req.epoch = state.confirmed_epoch) /\ (state.phase = "CONFIRMED")) /\ (state.confirmed_version # "none")) /\ ~(state.merge_released)) /\ (state.merge_release_count < 1))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_release_count = ClampMaxMergeReleaseCount((state.merge_release_count + 1)), !.merge_released = TRUE, !.release_version = state.confirmed_version], probes, {x \in reminders : x.name # "publication-release-merge"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-release-merge"}
     /\ Len(outbox \o <<[kind |-> "PUBLICATION_TO_MERGE", actor |-> "MergeActor", subject |-> "r1", event |-> "OnPublicationConfirmed"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "PUBLICATION_TO_MERGE", actor |-> "MergeActor", subject |-> "r1", event |-> "OnPublicationConfirmed"]>>
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-release-merge"} :
     /\ (state.merge_released /\ (state.confirmed_version # "none"))
     /\ state' = CanonicalizeState(state, probes, {x \in reminders : x.name # "publication-release-merge"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-release-merge"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-release-merge"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

ReleaseDownstream ==
  \/ \E req \in {r \in reminders : r.name = "publication-release-downstream"} :
     /\ (((((req.epoch = state.confirmed_epoch) /\ (state.phase = "CONFIRMED")) /\ (state.confirmed_version # "none")) /\ ~(state.downstream_released)) /\ (state.downstream_release_count < 1))
     /\ state' = CanonicalizeState([state EXCEPT !.downstream_release_count = ClampMaxDownstreamReleaseCount((state.downstream_release_count + 1)), !.downstream_released = TRUE, !.release_version = state.confirmed_version], probes, {x \in reminders : x.name # "publication-release-downstream"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-release-downstream"}
     /\ Len(outbox \o <<[kind |-> "PUBLICATION_TO_DOWNSTREAM", actor |-> "RunActor", subject |-> "r1", event |-> "OnPublicationReleased"]>>) <= MaxOutbox
     /\ outbox' = outbox \o <<[kind |-> "PUBLICATION_TO_DOWNSTREAM", actor |-> "RunActor", subject |-> "r1", event |-> "OnPublicationReleased"]>>
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-release-downstream"} :
     /\ (state.downstream_released /\ (state.confirmed_version # "none"))
     /\ state' = CanonicalizeState(state, probes, {x \in reminders : x.name # "publication-release-downstream"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "publication-release-downstream"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req \in {r \in reminders : r.name = "publication-release-downstream"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

RemoteRepoint ==
  \/ \E req_version \in Versions :
     /\ (((req_version # state.remote_tip) /\ (state.remote_generation < 3)) /\ (((((state.phase = "AUTHORIZED") \/ (state.phase = "ISSUED")) \/ (state.phase = "REMOTE")) \/ (state.phase = "CONFIRMED"))))
     /\ (((state.phase = "ISSUED") \/ (state.phase = "REMOTE")) \/ (state.phase = "CONFIRMED"))
     /\ state' = CanonicalizeState([state EXCEPT !.need_reconcile = TRUE, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.phase = "UNKNOWN", !.remote_generation = ClampMaxRemoteGeneration((state.remote_generation + 1)), !.remote_readable = FALSE, !.remote_stable = FALSE, !.remote_tip = req_version], probes, (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_version \in Versions :
     /\ (((req_version # state.remote_tip) /\ (state.remote_generation < 3)) /\ (((((state.phase = "AUTHORIZED") \/ (state.phase = "ISSUED")) \/ (state.phase = "REMOTE")) \/ (state.phase = "CONFIRMED"))))
     /\ ~((((state.phase = "ISSUED") \/ (state.phase = "REMOTE")) \/ (state.phase = "CONFIRMED")))
     /\ state' = CanonicalizeState([state EXCEPT !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.remote_generation = ClampMaxRemoteGeneration((state.remote_generation + 1)), !.remote_readable = FALSE, !.remote_stable = FALSE, !.remote_tip = req_version], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ \E req_version \in Versions :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

Restart ==
  \/ /\ ((state.phase = "AUTHORIZED") \/ (state.phase = "ISSUED"))
     /\ state' = CanonicalizeState([state EXCEPT !.need_reconcile = TRUE, !.observed_generation = ClampMaxObservedGeneration(0), !.observed_tip = "v0", !.phase = "UNKNOWN", !.remote_readable = FALSE], probes, (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "publication-reconcile-retry", epoch |-> state.op_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4
  \/ /\ ~(((state.phase = "AUTHORIZED") \/ (state.phase = "ISSUED")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

GetPublicationState ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_issue_push_pc
     /\ UNCHANGED sf_issue_push_wake
     /\ UNCHANGED sf_issue_push_arg1
     /\ UNCHANGED sf_issue_push_arg2
     /\ UNCHANGED sf_issue_push_arg3
     /\ UNCHANGED sf_issue_push_arg4

PublishHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \notin network
  /\ network' = network \cup {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_issue_push_pc
  /\ UNCHANGED sf_issue_push_wake
  /\ UNCHANGED sf_issue_push_arg1
  /\ UNCHANGED sf_issue_push_arg2
  /\ UNCHANGED sf_issue_push_arg3
  /\ UNCHANGED sf_issue_push_arg4

SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)
     \/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_issue_push_pc
  /\ UNCHANGED sf_issue_push_wake
  /\ UNCHANGED sf_issue_push_arg1
  /\ UNCHANGED sf_issue_push_arg2
  /\ UNCHANGED sf_issue_push_arg3
  /\ UNCHANGED sf_issue_push_arg4

RetryHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \in network
  /\ network' = {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_issue_push_pc
  /\ UNCHANGED sf_issue_push_wake
  /\ UNCHANGED sf_issue_push_arg1
  /\ UNCHANGED sf_issue_push_arg2
  /\ UNCHANGED sf_issue_push_arg3
  /\ UNCHANGED sf_issue_push_arg4

Next ==
  \/ AdmitCandidate
  \/ AuthorizePublish
  \/ Stage0_IssuePush
  \/ IssuePush_Resume
  \/ RemoteUpdate
  \/ ObserveRemote
  \/ Reconcile
  \/ ReceiveAck
  \/ ReleaseMerge
  \/ ReleaseDownstream
  \/ RemoteRepoint
  \/ Restart
  \/ GetPublicationState
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_IssuePush) /\ WF_vars(IssuePush_Resume) /\ WF_vars(Reconcile) /\ WF_vars(ReceiveAck) /\ WF_vars(ReleaseMerge) /\ WF_vars(ReleaseDownstream)

Inv_OpPersistedBeforeWrite == (((((state.phase = "ISSUED") \/ (state.phase = "REMOTE")) \/ (state.phase = "CONFIRMED"))) => ((((state.op_id # "none") /\ (state.target_version # "none")) /\ (state.expected_old_version # "none"))))

Inv_StaleWriteIsolated == (((state.phase = "REMOTE")) => (((state.remote_tip = state.target_version) /\ (state.remote_generation = (state.expected_generation + 1)))))

Inv_ConfirmedMatchesTip == ((((state.phase = "CONFIRMED") /\ state.remote_stable)) => (((state.remote_tip = state.confirmed_version) /\ (state.confirmed_version # "none"))))

Inv_NoReleaseBeforeConfirmation == (((state.merge_released \/ state.downstream_released)) => (((state.confirmed_version # "none") /\ (state.release_version = state.confirmed_version))))

Inv_NoDuplicateRelease == ((((state.merge_release_count <= 1) /\ (state.downstream_release_count <= 1)) /\ ((state.merge_released) => ((state.merge_release_count = 1)))) /\ ((state.downstream_released) => ((state.downstream_release_count = 1))))

Inv_UnknownRequiresReconcile == ((((state.phase = "UNKNOWN") \/ state.need_reconcile)) => ((state.need_reconcile /\ (state.phase = "UNKNOWN"))))

Inv_WorkerEpochBinding == ((((state.candidate_version = "v1")) => ((((state.epoch = 1) /\ (state.worker = "w1")) /\ (state.lease = "l1")))) /\ (((state.candidate_version = "v2")) => ((((state.epoch = 2) /\ (state.worker = "w2")) /\ (state.lease = "l2")))))

Live_ReconcileProgress == (((state.need_reconcile /\ state.remote_readable) /\ (state.phase = "UNKNOWN"))) ~> ((((~(state.need_reconcile) /\ (state.phase # "UNKNOWN"))) \/ ~(state.remote_readable)))

Live_ConfirmAfterRemoteUpdate == ((((state.phase = "REMOTE") /\ ~(state.need_reconcile)) /\ (state.confirmed_version # state.target_version))) ~> ((((state.confirmed_version = state.target_version) \/ state.need_reconcile) \/ (state.phase # "REMOTE")))

Live_ReleasesFollowConfirmation == (((state.phase = "CONFIRMED") /\ ((~(state.merge_released) \/ ~(state.downstream_released))))) ~> ((((((state.merge_released /\ state.downstream_released) /\ (state.release_version = state.confirmed_version))) \/ (state.phase # "CONFIRMED")) \/ state.need_reconcile))

Live_IssuePushProgress ==
  [](((((state.phase = "AUTHORIZED") /\ ~(state.need_reconcile))) /\ sf_issue_push_pc = "IDLE") => <>(sf_issue_push_pc # "IDLE" \/ ~(((state.phase = "AUTHORIZED") /\ ~(state.need_reconcile)))))

====
