---- MODULE ClaimLifecycleGC ----
EXTENDS Naturals, Sequences, FiniteSets

ClaimKeys == {"c1"}

MaxOutbox == 3
MaxInFlightProbes == 1
MaxAdmittedAt == 20
MaxChecked == 20
MaxClosedAt == 20
MaxDeadline == 23
MaxNow == 20
MaxProbeNonce == 1

ClampMaxAdmittedAt(v) == IF v <= MaxAdmittedAt THEN v ELSE MaxAdmittedAt
ClampMaxChecked(v) == IF v <= MaxChecked THEN v ELSE MaxChecked
ClampMaxClosedAt(v) == IF v <= MaxClosedAt THEN v ELSE MaxClosedAt
ClampMaxDeadline(v) == IF v <= MaxDeadline THEN v ELSE MaxDeadline
ClampMaxNow(v) == IF v <= MaxNow THEN v ELSE MaxNow

MessageSet == {}

ReminderSet == [name : {"claim-gc-sweep"}, epoch : 0..0]

ProbeSet == [worker : ClaimKeys, nonce : 0..MaxProbeNonce]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [now : 0..MaxNow, issued : [ClaimKeys -> BOOLEAN], queued : [ClaimKeys -> BOOLEAN], leased : [ClaimKeys -> BOOLEAN], closed : [ClaimKeys -> BOOLEAN], closed_once : [ClaimKeys -> BOOLEAN], released : [ClaimKeys -> BOOLEAN], legacy : [ClaimKeys -> BOOLEAN], rejected : [ClaimKeys -> BOOLEAN], deadline : [ClaimKeys -> 0..MaxDeadline], admitted_at : [ClaimKeys -> 0..MaxAdmittedAt], closed_at : [ClaimKeys -> 0..MaxClosedAt], checked : [ClaimKeys -> 0..MaxChecked], probe_nonce : [ClaimKeys -> 0..MaxProbeNonce]]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet

Init ==
  /\ state = [now |-> 0, issued |-> [k \in ClaimKeys |-> FALSE], queued |-> [k \in ClaimKeys |-> FALSE], leased |-> [k \in ClaimKeys |-> FALSE], closed |-> [k \in ClaimKeys |-> FALSE], closed_once |-> [k \in ClaimKeys |-> FALSE], released |-> [k \in ClaimKeys |-> FALSE], legacy |-> [k \in ClaimKeys |-> FALSE], rejected |-> [k \in ClaimKeys |-> FALSE], deadline |-> [k \in ClaimKeys |-> 0], admitted_at |-> [k \in ClaimKeys |-> 0], closed_at |-> [k \in ClaimKeys |-> 0], checked |-> [k \in ClaimKeys |-> 0], probe_nonce |-> [k \in ClaimKeys |-> 0]]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

AdvanceClock ==
  \/ \E req_now \in 0..MaxNow :
     /\ (req_now >= state.now)
     /\ state' = CanonicalizeState([state EXCEPT !.now = ClampMaxNow(req_now)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdmitClaim ==
  \/ \E req_claim_key \in ClaimKeys :
     \E req_deadline \in 0..MaxDeadline :
     \E req_legacy \in BOOLEAN :
     /\ ((((~(state.released[req_claim_key]) /\ ~(state.issued[req_claim_key])) /\ ~(state.closed[req_claim_key])) /\ (state.now <= req_deadline)) /\ (req_deadline <= ((state.now + 2) + 1)))
     /\ state' = CanonicalizeState([state EXCEPT !.admitted_at = [state.admitted_at EXCEPT ![req_claim_key] = ClampMaxAdmittedAt(state.now)], !.deadline = [state.deadline EXCEPT ![req_claim_key] = ClampMaxDeadline(req_deadline)], !.issued = [state.issued EXCEPT ![req_claim_key] = TRUE], !.legacy = [state.legacy EXCEPT ![req_claim_key] = req_legacy], !.queued = [state.queued EXCEPT ![req_claim_key] = TRUE], !.rejected = [state.rejected EXCEPT ![req_claim_key] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     \E req_deadline \in 0..MaxDeadline :
     \E req_legacy \in BOOLEAN :
     /\ (((((~(state.released[req_claim_key]) /\ state.issued[req_claim_key]) /\ ~(state.closed[req_claim_key])) /\ ~(state.leased[req_claim_key])) /\ ~(state.rejected[req_claim_key])) /\ (state.now <= state.deadline[req_claim_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.admitted_at = [state.admitted_at EXCEPT ![req_claim_key] = ClampMaxAdmittedAt(state.now)], !.queued = [state.queued EXCEPT ![req_claim_key] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     \E req_deadline \in 0..MaxDeadline :
     \E req_legacy \in BOOLEAN :
     /\ (((~(state.released[req_claim_key]) /\ ~(state.issued[req_claim_key])) /\ ~(state.closed[req_claim_key])) /\ (state.now > req_deadline))
     /\ state' = CanonicalizeState([state EXCEPT !.deadline = [state.deadline EXCEPT ![req_claim_key] = ClampMaxDeadline(req_deadline)], !.issued = [state.issued EXCEPT ![req_claim_key] = TRUE], !.rejected = [state.rejected EXCEPT ![req_claim_key] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     \E req_deadline \in 0..MaxDeadline :
     \E req_legacy \in BOOLEAN :
     /\ (((((((state.issued[req_claim_key] \/ state.released[req_claim_key])) /\ ~(state.closed[req_claim_key])) /\ ~(state.queued[req_claim_key])) /\ ~(state.leased[req_claim_key])) /\ ~(state.rejected[req_claim_key])) /\ (state.now > state.deadline[req_claim_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.rejected = [state.rejected EXCEPT ![req_claim_key] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     \E req_deadline \in 0..MaxDeadline :
     \E req_legacy \in BOOLEAN :
     /\ ((((state.queued[req_claim_key] \/ state.leased[req_claim_key]) \/ state.released[req_claim_key]) \/ state.closed[req_claim_key]) \/ state.rejected[req_claim_key])
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GrantClaim ==
  \/ \E req_claim_key \in ClaimKeys :
     /\ ((state.queued[req_claim_key] /\ ~(state.closed[req_claim_key])) /\ ~(state.released[req_claim_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.leased = [state.leased EXCEPT ![req_claim_key] = TRUE], !.queued = [state.queued EXCEPT ![req_claim_key] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     /\ ~(state.queued[req_claim_key])
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReleaseClaim ==
  \/ \E req_claim_key \in ClaimKeys :
     /\ (state.issued[req_claim_key] /\ ((state.queued[req_claim_key] \/ state.leased[req_claim_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.admitted_at = [state.admitted_at EXCEPT ![req_claim_key] = ClampMaxAdmittedAt(0)], !.closed = [state.closed EXCEPT ![req_claim_key] = TRUE], !.closed_at = [state.closed_at EXCEPT ![req_claim_key] = ClampMaxClosedAt(state.now)], !.closed_once = [state.closed_once EXCEPT ![req_claim_key] = TRUE], !.leased = [state.leased EXCEPT ![req_claim_key] = FALSE], !.queued = [state.queued EXCEPT ![req_claim_key] = FALSE], !.released = [state.released EXCEPT ![req_claim_key] = TRUE]], probes, (reminders \cup {[name |-> "claim-gc-sweep", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "claim-gc-sweep", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     /\ ~(state.issued[req_claim_key])
     /\ state' = CanonicalizeState([state EXCEPT !.closed = [state.closed EXCEPT ![req_claim_key] = TRUE], !.closed_at = [state.closed_at EXCEPT ![req_claim_key] = ClampMaxClosedAt(state.now)], !.closed_once = [state.closed_once EXCEPT ![req_claim_key] = TRUE], !.deadline = [state.deadline EXCEPT ![req_claim_key] = ClampMaxDeadline(state.now)], !.issued = [state.issued EXCEPT ![req_claim_key] = TRUE], !.legacy = [state.legacy EXCEPT ![req_claim_key] = TRUE], !.released = [state.released EXCEPT ![req_claim_key] = TRUE]], probes, (reminders \cup {[name |-> "claim-gc-sweep", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "claim-gc-sweep", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     /\ ((state.issued[req_claim_key] /\ ~(state.queued[req_claim_key])) /\ ~(state.leased[req_claim_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.admitted_at = [state.admitted_at EXCEPT ![req_claim_key] = ClampMaxAdmittedAt(0)], !.closed = [state.closed EXCEPT ![req_claim_key] = TRUE], !.closed_at = [state.closed_at EXCEPT ![req_claim_key] = ClampMaxClosedAt(state.now)], !.closed_once = [state.closed_once EXCEPT ![req_claim_key] = TRUE], !.released = [state.released EXCEPT ![req_claim_key] = TRUE]], probes, (reminders \cup {[name |-> "claim-gc-sweep", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "claim-gc-sweep", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

CollectClosed ==
  \/ \E req_claim_key \in ClaimKeys :
     /\ (state.closed[req_claim_key] /\ (state.now >= (state.closed_at[req_claim_key] + 5)))
     /\ state' = CanonicalizeState([state EXCEPT !.checked = [state.checked EXCEPT ![req_claim_key] = ClampMaxChecked(state.now)], !.closed = [state.closed EXCEPT ![req_claim_key] = FALSE], !.closed_at = [state.closed_at EXCEPT ![req_claim_key] = ClampMaxClosedAt(0)]], probes, {x \in reminders : x.name # "claim-gc-sweep"})
     /\ probes' = probes
     /\ reminders' = {x \in reminders : x.name # "claim-gc-sweep"}
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     /\ (~(state.closed[req_claim_key]) \/ (state.now < (state.closed_at[req_claim_key] + 5)))
     /\ state' = CanonicalizeState([state EXCEPT !.checked = [state.checked EXCEPT ![req_claim_key] = ClampMaxChecked(state.now)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

EvictEvidence ==
  \/ \E req_claim_key \in ClaimKeys :
     /\ ((((((state.issued[req_claim_key] /\ ~(state.legacy[req_claim_key])) /\ ~(state.released[req_claim_key])) /\ ~(state.closed[req_claim_key])) /\ ~(state.queued[req_claim_key])) /\ ~(state.leased[req_claim_key])) /\ (state.now > ((state.deadline[req_claim_key] + 1) + 1)))
     /\ state' = CanonicalizeState([state EXCEPT !.checked = [state.checked EXCEPT ![req_claim_key] = ClampMaxChecked(state.now)], !.deadline = [state.deadline EXCEPT ![req_claim_key] = ClampMaxDeadline(0)], !.issued = [state.issued EXCEPT ![req_claim_key] = FALSE], !.legacy = [state.legacy EXCEPT ![req_claim_key] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim_key \in ClaimKeys :
     /\ ((((((state.legacy[req_claim_key] \/ ~(state.issued[req_claim_key])) \/ state.released[req_claim_key]) \/ state.closed[req_claim_key]) \/ state.queued[req_claim_key]) \/ state.leased[req_claim_key]) \/ (state.now <= ((state.deadline[req_claim_key] + 1) + 1)))
     /\ state' = CanonicalizeState([state EXCEPT !.checked = [state.checked EXCEPT ![req_claim_key] = ClampMaxChecked(state.now)]], probes, reminders)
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
  \/ AdvanceClock
  \/ AdmitClaim
  \/ GrantClaim
  \/ ReleaseClaim
  \/ CollectClosed
  \/ EvictEvidence
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars

Inv_GCNoOverlap == ((((state.queued["c1"]) => ((~(state.leased["c1"]) /\ ~(state.closed["c1"])))) /\ ((state.leased["c1"]) => ((~(state.queued["c1"]) /\ ~(state.closed["c1"]))))) /\ ((state.closed["c1"]) => ((~(state.queued["c1"]) /\ ~(state.leased["c1"])))))

Inv_GCAdmittedWithinDeadline == (((state.queued["c1"] \/ state.leased["c1"])) => ((state.admitted_at["c1"] <= state.deadline["c1"])))

Inv_GCRejectedNeverLeased == ((state.rejected["c1"]) => (~(state.leased["c1"])))

Inv_GCTombstoneAlwaysIssued == ((state.closed["c1"]) => (state.issued["c1"]))

Inv_GCNoRegrantAfterCollect == (((state.closed_once["c1"] /\ ~(state.closed["c1"]))) => ((~(state.queued["c1"]) /\ ~(state.leased["c1"]))))

Inv_GCLongQueueSurvives == ((state.queued["c1"]) => ((((state.issued["c1"] /\ ~(state.closed["c1"])) /\ ~(state.leased["c1"])) /\ ~(state.rejected["c1"]))))

Inv_GCReleasedNeverLive == ((state.released["c1"]) => ((~(state.queued["c1"]) /\ ~(state.leased["c1"]))))

Inv_GCReleasedEvidenceSurvivesPressure == ((state.released["c1"]) => (state.issued["c1"]))

Inv_GCLegacyEvidenceNeverPruned == ((state.legacy["c1"]) => (state.issued["c1"]))

====
