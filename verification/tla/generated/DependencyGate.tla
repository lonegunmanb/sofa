---- MODULE DependencyGate ----
EXTENDS Naturals, Sequences, FiniteSets

MaxOutbox == 3

MessageSet == {}

ReminderSet == [name : {}, epoch : 0..0]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [registered : BOOLEAN, u1_status : {"QUEUED", "RUNNING", "SUCCEEDED", "FAILED", "CANCELED"}, u1_ready : BOOLEAN, u1_ever_ready : BOOLEAN, u1_latched : BOOLEAN, u1_ever_latched : BOOLEAN, u2_status : {"QUEUED", "RUNNING", "SUCCEEDED", "FAILED", "CANCELED"}, m1_gate : {"unregistered", "waiting", "released", "failed"}, m1_ever_released : BOOLEAN, m1_status : {"WAITING_DEPS", "QUEUED", "SUCCEEDED", "FAILED", "CANCELED"}, d1_gate : {"unregistered", "waiting", "released", "failed"}]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [registered |-> FALSE, u1_status |-> "QUEUED", u1_ready |-> FALSE, u1_ever_ready |-> FALSE, u1_latched |-> FALSE, u1_ever_latched |-> FALSE, u2_status |-> "QUEUED", m1_gate |-> "unregistered", m1_ever_released |-> FALSE, m1_status |-> "WAITING_DEPS", d1_gate |-> "unregistered"]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

RegisterBatch ==
  \/ /\ ~(state.registered)
     /\ state' = CanonicalizeState([state EXCEPT !.d1_gate = "waiting", !.m1_gate = "waiting", !.m1_status = "WAITING_DEPS", !.registered = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U1Ready ==
  \/ /\ ((state.u1_status = "QUEUED") \/ (state.u1_status = "RUNNING"))
     /\ ~(state.u1_ready)
     /\ state' = CanonicalizeState([state EXCEPT !.u1_ever_latched = TRUE, !.u1_ever_ready = TRUE, !.u1_latched = TRUE, !.u1_ready = TRUE, !.u1_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U1NotReady ==
  \/ /\ state.u1_ready
     /\ state' = CanonicalizeState([state EXCEPT !.u1_ready = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U1Succeeds ==
  \/ /\ ((state.u1_status = "QUEUED") \/ (state.u1_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.u1_ready = FALSE, !.u1_status = "SUCCEEDED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U1Fails ==
  \/ /\ ((state.u1_status = "QUEUED") \/ (state.u1_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.u1_ready = FALSE, !.u1_status = "FAILED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U1Canceled ==
  \/ /\ ((state.u1_status = "QUEUED") \/ (state.u1_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.u1_ready = FALSE, !.u1_status = "CANCELED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U2Starts ==
  \/ /\ (state.u2_status = "QUEUED")
     /\ state' = CanonicalizeState([state EXCEPT !.u2_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U2Succeeds ==
  \/ /\ ((state.u2_status = "QUEUED") \/ (state.u2_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.u2_status = "SUCCEEDED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U2Fails ==
  \/ /\ ((state.u2_status = "QUEUED") \/ (state.u2_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.u2_status = "FAILED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

U2Canceled ==
  \/ /\ ((state.u2_status = "QUEUED") \/ (state.u2_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.u2_status = "CANCELED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

EvaluateSnapshot ==
  \/ /\ ((state.registered /\ (state.m1_gate = "waiting")) /\ (((((state.u2_status = "FAILED") \/ (state.u2_status = "CANCELED"))) \/ ((~(state.u1_ever_ready) /\ ((((state.u1_status = "SUCCEEDED") \/ (state.u1_status = "FAILED")) \/ (state.u1_status = "CANCELED"))))))))
     /\ state' = CanonicalizeState([state EXCEPT !.m1_gate = "failed", !.m1_status = "CANCELED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (((state.registered /\ (state.m1_gate = "waiting")) /\ state.u1_latched) /\ (state.u2_status = "SUCCEEDED"))
     /\ state' = CanonicalizeState([state EXCEPT !.m1_ever_released = TRUE, !.m1_gate = "released", !.m1_status = "SUCCEEDED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (((state.d1_gate = "waiting") /\ (state.m1_gate = "released")) /\ (state.m1_status = "SUCCEEDED"))
     /\ state' = CanonicalizeState([state EXCEPT !.d1_gate = "released"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ((state.d1_gate = "waiting") /\ ((((state.m1_gate = "failed") \/ (state.m1_status = "FAILED")) \/ (state.m1_status = "CANCELED"))))
     /\ state' = CanonicalizeState([state EXCEPT !.d1_gate = "failed"], probes, reminders)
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
  \/ RegisterBatch
  \/ U1Ready
  \/ U1NotReady
  \/ U1Succeeds
  \/ U1Fails
  \/ U1Canceled
  \/ U2Starts
  \/ U2Succeeds
  \/ U2Fails
  \/ U2Canceled
  \/ EvaluateSnapshot
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars

Inv_NoPrematureDispatch == (((state.m1_gate = "released")) => (((state.registered /\ state.u1_latched) /\ (state.u2_status = "SUCCEEDED"))))

Inv_OnReadyLatchMonotonic == ((((state.u1_ever_latched) => (state.u1_latched)) /\ ((state.u1_latched) => (state.u1_ever_ready))) /\ ((state.m1_ever_released) => ((state.m1_gate = "released"))))

Inv_FailurePropagationSound == (((((state.u2_status = "FAILED") \/ (state.u2_status = "CANCELED"))) => ((state.m1_gate # "released"))) /\ (((~(state.u1_ever_ready) /\ ((((state.u1_status = "SUCCEEDED") \/ (state.u1_status = "FAILED")) \/ (state.u1_status = "CANCELED"))))) => ((state.m1_gate # "released"))))

Inv_CascadeSound == ((((state.d1_gate = "released")) => (((state.m1_gate = "released") /\ (state.m1_status = "SUCCEEDED")))) /\ (((((state.m1_gate = "failed") \/ (state.m1_status = "FAILED")) \/ (state.m1_status = "CANCELED"))) => ((state.d1_gate # "released"))))

====
