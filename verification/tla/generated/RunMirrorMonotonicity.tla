---- MODULE RunMirrorMonotonicity ----
EXTENDS Naturals, Sequences, FiniteSets

MaxOutbox == 3
MaxCurrentEpoch == 2
MaxCurrentGeneration == 1
MaxMirrorEpoch == 2
MaxMirrorGeneration == 1
MaxPendingEpoch == 2
MaxPendingGeneration == 1

ClampMaxCurrentEpoch(v) == IF v <= MaxCurrentEpoch THEN v ELSE MaxCurrentEpoch
ClampMaxCurrentGeneration(v) == IF v <= MaxCurrentGeneration THEN v ELSE MaxCurrentGeneration
ClampMaxMirrorEpoch(v) == IF v <= MaxMirrorEpoch THEN v ELSE MaxMirrorEpoch
ClampMaxMirrorGeneration(v) == IF v <= MaxMirrorGeneration THEN v ELSE MaxMirrorGeneration
ClampMaxPendingEpoch(v) == IF v <= MaxPendingEpoch THEN v ELSE MaxPendingEpoch
ClampMaxPendingGeneration(v) == IF v <= MaxPendingGeneration THEN v ELSE MaxPendingGeneration

MessageSet == {}

ReminderSet == [name : {}, epoch : 0..MaxCurrentEpoch]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [run_status : {"RUNNING", "DELETED"}, current_epoch : 0..MaxCurrentEpoch, current_generation : 0..MaxCurrentGeneration, pending_epoch : 0..MaxPendingEpoch, pending_generation : 0..MaxPendingGeneration, pending_write : BOOLEAN, mirror_epoch : 0..MaxMirrorEpoch, mirror_generation : 0..MaxMirrorGeneration, mirror_active : BOOLEAN]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [run_status |-> "RUNNING", current_epoch |-> 0, current_generation |-> 0, pending_epoch |-> 0, pending_generation |-> 0, pending_write |-> FALSE, mirror_epoch |-> 0, mirror_generation |-> 0, mirror_active |-> FALSE]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

CaptureMirrorWrite ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.pending_write = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.pending_epoch = ClampMaxPendingEpoch(state.current_epoch), !.pending_generation = ClampMaxPendingGeneration(state.current_generation), !.pending_write = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

CommitMirrorWrite ==
  \/ /\ (state.pending_write = TRUE)
     /\ (state.pending_epoch = state.current_epoch)
     /\ (state.run_status # "DELETED")
     /\ (state.pending_generation = state.current_generation)
     /\ state' = CanonicalizeState([state EXCEPT !.mirror_active = TRUE, !.mirror_epoch = ClampMaxMirrorEpoch(state.pending_epoch), !.mirror_generation = ClampMaxMirrorGeneration(state.pending_generation), !.pending_epoch = ClampMaxPendingEpoch(0), !.pending_generation = ClampMaxPendingGeneration(0), !.pending_write = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RerunNode ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.current_epoch < 2)
     /\ state' = CanonicalizeState([state EXCEPT !.current_epoch = ClampMaxCurrentEpoch((state.current_epoch + 1)), !.mirror_active = FALSE, !.mirror_epoch = ClampMaxMirrorEpoch(ClampMaxCurrentEpoch((state.current_epoch + 1))), !.mirror_generation = ClampMaxMirrorGeneration(state.current_generation)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Cancel ==
  \/ /\ (state.run_status = "RUNNING")
     /\ state' = CanonicalizeState([state EXCEPT !.mirror_active = FALSE, !.run_status = "DELETED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ForceSucceed ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.current_generation < 1)
     /\ state' = CanonicalizeState([state EXCEPT !.current_generation = ClampMaxCurrentGeneration((state.current_generation + 1)), !.mirror_active = TRUE, !.mirror_epoch = ClampMaxMirrorEpoch(state.current_epoch), !.mirror_generation = ClampMaxMirrorGeneration(ClampMaxCurrentGeneration((state.current_generation + 1)))], probes, reminders)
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
  \/ CaptureMirrorWrite
  \/ CommitMirrorWrite
  \/ RerunNode
  \/ Cancel
  \/ ForceSucceed
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars

Inv_MirrorEpochMonotonicity == (((state.mirror_active) => (((state.mirror_epoch = state.current_epoch) /\ (state.mirror_generation = state.current_generation)))) /\ (((state.run_status = "DELETED")) => (~(state.mirror_active))))

====
