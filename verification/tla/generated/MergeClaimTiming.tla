---- MODULE MergeClaimTiming ----
EXTENDS Naturals, Sequences, FiniteSets

ClaimKeys == {"c1", "c2"}
Tickets == {"t1"}

MaxOutbox == 3
MaxInFlightProbes == 1
MaxActiveSlots == 1
MaxClaimSeq == 1
MaxFirstIssuedAt == 6
MaxGrantedAt == 6
MaxIssuedAt == 6
MaxNow == 6
MaxOutboxLen == 1
MaxProbeNonce == 1

ClampMaxActiveSlots(v) == IF v <= MaxActiveSlots THEN v ELSE MaxActiveSlots
ClampMaxClaimSeq(v) == IF v <= MaxClaimSeq THEN v ELSE MaxClaimSeq
ClampMaxFirstIssuedAt(v) == IF v <= MaxFirstIssuedAt THEN v ELSE MaxFirstIssuedAt
ClampMaxGrantedAt(v) == IF v <= MaxGrantedAt THEN v ELSE MaxGrantedAt
ClampMaxIssuedAt(v) == IF v <= MaxIssuedAt THEN v ELSE MaxIssuedAt
ClampMaxNow(v) == IF v <= MaxNow THEN v ELSE MaxNow
ClampMaxOutboxLen(v) == IF v <= MaxOutboxLen THEN v ELSE MaxOutboxLen

MessageSet == {}

ReminderSet == [name : {}, epoch : 0..0]

ProbeSet == [worker : Tickets, nonce : 0..MaxProbeNonce]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [now : 0..MaxNow, phase : [Tickets -> {"idle", "issued", "granted", "releasing", "settled"}], claim_key : [Tickets -> {"none", "c1", "c2"}], claim_seq : [Tickets -> 0..MaxClaimSeq], first_issued_at : [Tickets -> 0..MaxFirstIssuedAt], issued_at : [Tickets -> 0..MaxIssuedAt], granted_key : [Tickets -> {"none", "c1", "c2"}], release_key : [Tickets -> {"none", "c1", "c2"}], granted_at : [Tickets -> 0..MaxGrantedAt], active_slots : 0..MaxActiveSlots, pending_releases : SUBSET Tickets, outbox_len : 0..MaxOutboxLen, probe_nonce : [Tickets -> 0..MaxProbeNonce]]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet

Init ==
  /\ state = [now |-> 0, phase |-> [k \in Tickets |-> "idle"], claim_key |-> [k \in Tickets |-> "none"], claim_seq |-> [k \in Tickets |-> 0], first_issued_at |-> [k \in Tickets |-> 0], issued_at |-> [k \in Tickets |-> 0], granted_key |-> [k \in Tickets |-> "none"], release_key |-> [k \in Tickets |-> "none"], granted_at |-> [k \in Tickets |-> 0], active_slots |-> 0, pending_releases |-> {}, outbox_len |-> 0, probe_nonce |-> [k \in Tickets |-> 0]]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  [raw EXCEPT
    !.probe_nonce = [w \in Tickets |->
         IF raw.phase[w] \in {"idle", "issued", "granted", "releasing", "settled"} /\ ~(\E p \in nextProbes : p.worker = w)
         THEN 0 ELSE raw.probe_nonce[w]]
  ]

AdvanceTimingClock ==
  \/ \E req_now \in 0..MaxNow :
     /\ (req_now >= state.now)
     /\ state' = CanonicalizeState([state EXCEPT !.now = ClampMaxNow(req_now)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingBeginClaim ==
  \/ /\ (state.phase["t1"] = "idle")
     /\ (state.claim_key["t1"] = "none")
     /\ state' = CanonicalizeState([state EXCEPT !.claim_key = [state.claim_key EXCEPT !["t1"] = "c1"], !.claim_seq = [state.claim_seq EXCEPT !["t1"] = ClampMaxClaimSeq(0)], !.first_issued_at = [state.first_issued_at EXCEPT !["t1"] = ClampMaxFirstIssuedAt((state.now + 1))], !.granted_at = [state.granted_at EXCEPT !["t1"] = ClampMaxGrantedAt(0)], !.issued_at = [state.issued_at EXCEPT !["t1"] = ClampMaxIssuedAt((state.now + 1))], !.phase = [state.phase EXCEPT !["t1"] = "issued"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.phase["t1"] = "idle")
     /\ ~((state.claim_key["t1"] = "none"))
     /\ (state.claim_key["t1"] = "c1")
     /\ state' = CanonicalizeState([state EXCEPT !.claim_key = [state.claim_key EXCEPT !["t1"] = "c2"], !.claim_seq = [state.claim_seq EXCEPT !["t1"] = ClampMaxClaimSeq((state.claim_seq["t1"] + 1))], !.first_issued_at = [state.first_issued_at EXCEPT !["t1"] = ClampMaxFirstIssuedAt((state.now + 1))], !.granted_at = [state.granted_at EXCEPT !["t1"] = ClampMaxGrantedAt(0)], !.issued_at = [state.issued_at EXCEPT !["t1"] = ClampMaxIssuedAt((state.now + 1))], !.phase = [state.phase EXCEPT !["t1"] = "issued"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.phase["t1"] = "idle")
     /\ ~((state.claim_key["t1"] = "none"))
     /\ ~((state.claim_key["t1"] = "c1"))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_key = [state.claim_key EXCEPT !["t1"] = "c1"], !.claim_seq = [state.claim_seq EXCEPT !["t1"] = ClampMaxClaimSeq((state.claim_seq["t1"] + 1))], !.first_issued_at = [state.first_issued_at EXCEPT !["t1"] = ClampMaxFirstIssuedAt((state.now + 1))], !.granted_at = [state.granted_at EXCEPT !["t1"] = ClampMaxGrantedAt(0)], !.issued_at = [state.issued_at EXCEPT !["t1"] = ClampMaxIssuedAt((state.now + 1))], !.phase = [state.phase EXCEPT !["t1"] = "issued"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingRetryIssuedClaim ==
  \/ /\ (state.phase["t1"] = "issued")
     /\ (state.first_issued_at["t1"] # 0)
     /\ state' = CanonicalizeState([state EXCEPT !.issued_at = [state.issued_at EXCEPT !["t1"] = ClampMaxIssuedAt(state.first_issued_at["t1"])]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingGrantClaim ==
  \/ /\ (state.phase["t1"] = "issued")
     /\ (state.first_issued_at["t1"] # 0)
     /\ (state.now <= ((state.first_issued_at["t1"] + 2) + 1))
     /\ (state.active_slots = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.active_slots = ClampMaxActiveSlots((state.active_slots + 1)), !.granted_at = [state.granted_at EXCEPT !["t1"] = ClampMaxGrantedAt(state.now)], !.granted_key = [state.granted_key EXCEPT !["t1"] = state.claim_key["t1"]], !.phase = [state.phase EXCEPT !["t1"] = "granted"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingLaunchRejected ==
  \/ /\ (state.phase["t1"] = "granted")
     /\ (state.granted_key["t1"] # "none")
     /\ state' = CanonicalizeState([state EXCEPT !.pending_releases = (state.pending_releases \cup {"t1"}), !.phase = [state.phase EXCEPT !["t1"] = "releasing"], !.release_key = [state.release_key EXCEPT !["t1"] = state.granted_key["t1"]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingReleaseRejectedClaim ==
  \/ /\ (state.phase["t1"] = "releasing")
     /\ ("t1" \in state.pending_releases)
     /\ (state.release_key["t1"] = state.granted_key["t1"])
     /\ (state.active_slots > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.active_slots = ClampMaxActiveSlots((state.active_slots - 1)), !.pending_releases = (state.pending_releases \ {"t1"}), !.phase = [state.phase EXCEPT !["t1"] = "idle"], !.release_key = [state.release_key EXCEPT !["t1"] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingSettleClaim ==
  \/ /\ (state.phase["t1"] = "granted")
     /\ (state.granted_key["t1"] # "none")
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_len = ClampMaxOutboxLen((state.outbox_len + 1)), !.pending_releases = (state.pending_releases \cup {"t1"}), !.phase = [state.phase EXCEPT !["t1"] = "settled"], !.release_key = [state.release_key EXCEPT !["t1"] = state.granted_key["t1"]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingReleaseSettledClaim ==
  \/ /\ (state.phase["t1"] = "settled")
     /\ ("t1" \in state.pending_releases)
     /\ (state.release_key["t1"] = state.granted_key["t1"])
     /\ (state.active_slots > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.active_slots = ClampMaxActiveSlots((state.active_slots - 1)), !.pending_releases = (state.pending_releases \ {"t1"})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

TimingDrainOutbox ==
  \/ /\ (state.outbox_len > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_len = ClampMaxOutboxLen((state.outbox_len - 1))], probes, reminders)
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
  \/ AdvanceTimingClock
  \/ TimingBeginClaim
  \/ TimingRetryIssuedClaim
  \/ TimingGrantClaim
  \/ TimingLaunchRejected
  \/ TimingReleaseRejectedClaim
  \/ TimingSettleClaim
  \/ TimingReleaseSettledClaim
  \/ TimingDrainOutbox
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars

Inv_RetryIssuanceStable == ((((state.phase["t1"] = "issued") \/ (state.phase["t1"] = "granted"))) => (((state.issued_at["t1"] # 0) /\ (state.issued_at["t1"] = state.first_issued_at["t1"]))))

Inv_GrantWithinFirstIssuance == (((((state.phase["t1"] = "granted") \/ (state.phase["t1"] = "releasing")) \/ (state.phase["t1"] = "settled"))) => ((state.granted_at["t1"] <= ((state.first_issued_at["t1"] + 2) + 1))))

Inv_ReleaseTargetsExactGrant == ((("t1" \in state.pending_releases)) => (((state.release_key["t1"] # "none") /\ (state.release_key["t1"] = state.granted_key["t1"]))))

Inv_DrainedSettlementNoLeak == (((((state.phase["t1"] = "settled") /\ (Cardinality(state.pending_releases) = 0)) /\ (state.outbox_len = 0))) => ((state.active_slots = 0)))

Live_DrainedSettlementNoLeak == []((((((state.phase["t1"] = "settled") /\ (Cardinality(state.pending_releases) = 0)) /\ (state.outbox_len = 0))) => ((state.active_slots = 0))))

====
