---- MODULE ProcessRegistry ----
EXTENDS Naturals, Sequences, FiniteSets

Claims == {"c1", "c2"}
Messages == {"m1", "m2"}
Workers == {"w1", "w2"}

MaxOutbox == 3
MaxInFlightProbes == 1
MaxDrainEpoch == 2
MaxGPUCount == 1
MaxMaxConcurrency == 4
MaxMemoryBytes == 4
MaxMilliCPU == 4
MaxNonce == 3
MaxProbeNonce == 3
MaxWorkerMaxSlots == 2
MaxWorkerSlots == 2

ClampMaxDrainEpoch(v) == IF v <= MaxDrainEpoch THEN v ELSE MaxDrainEpoch
ClampMaxProbeNonce(v) == IF v <= MaxProbeNonce THEN v ELSE MaxProbeNonce
ClampMaxWorkerMaxSlots(v) == IF v <= MaxWorkerMaxSlots THEN v ELSE MaxWorkerMaxSlots
ClampMaxWorkerSlots(v) == IF v <= MaxWorkerSlots THEN v ELSE MaxWorkerSlots

MessageSet == {}

ReminderSet == [name : {"process-liveness-probe"}, epoch : 0..MaxDrainEpoch]

ProbeSet == [worker : Workers, nonce : 0..MaxWorkerMaxSlots]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [worker_status : [Workers -> {"NONE", "HEALTHY", "SUSPECT", "DEAD"}], worker_max_slots : [Workers -> 0..MaxWorkerMaxSlots], worker_slots : [Workers -> 0..MaxWorkerSlots], probe_nonce : [Workers -> 0..MaxProbeNonce], claim_held : [Claims -> BOOLEAN], claim_worker : [Claims -> {"none", "w1", "w2"}], drain_phase : {"IDLE", "RESERVED"}, drain_active : BOOLEAN, drain_holder : {"none", "c1", "c2"}, drain_worker : {"none", "w1", "w2"}, drain_epoch : 0..MaxDrainEpoch]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet

Init ==
  /\ state = [worker_status |-> [k \in Workers |-> "NONE"], worker_max_slots |-> [k \in Workers |-> 0], worker_slots |-> [k \in Workers |-> 0], probe_nonce |-> [k \in Workers |-> 0], claim_held |-> [k \in Claims |-> FALSE], claim_worker |-> [k \in Claims |-> "none"], drain_phase |-> "IDLE", drain_active |-> FALSE, drain_holder |-> "none", drain_worker |-> "none", drain_epoch |-> 0]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  [raw EXCEPT
    !.worker_max_slots = [w \in Workers |->
         IF raw.worker_status[w] \in {"NONE", "HEALTHY", "SUSPECT", "DEAD"} /\ ~(\E p \in nextProbes : p.worker = w)
         THEN 0 ELSE raw.worker_max_slots[w]]
  ]

OnRegisterProcess ==
  \/ \E req_worker_id \in Workers :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] = "DEAD")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] # "HEALTHY")
     /\ Cardinality({p \in probes : p.worker = req_worker_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_worker_id] = ClampMaxProbeNonce(0)], !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_worker_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_slots = [state.worker_slots EXCEPT ![req_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "HEALTHY"]], (probes \cup {[worker |-> req_worker_id, nonce |-> ClampMaxWorkerMaxSlots(req_max_concurrency)]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_worker_id, nonce |-> ClampMaxWorkerMaxSlots(req_max_concurrency)]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] # "DEAD")
     /\ Cardinality({p \in probes : p.worker = req_worker_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_worker_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "HEALTHY"]], (probes \cup {[worker |-> req_worker_id, nonce |-> ClampMaxWorkerMaxSlots(req_max_concurrency)]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_worker_id, nonce |-> ClampMaxWorkerMaxSlots(req_max_concurrency)]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnHeartbeat ==
  \/ \E req_worker_id \in Workers :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] = "DEAD")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     /\ (req_worker_id # "")
     /\ (((state.worker_status[req_worker_id] # "HEALTHY") /\ (state.worker_status[req_worker_id] # "SUSPECT")) /\ (state.worker_status[req_worker_id] # "DEAD"))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] # "DEAD")
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_worker_id] = ClampMaxProbeNonce((state.probe_nonce[req_worker_id] + 1))], !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnReportSuspect ==
  \/ \E req_worker_id \in Workers :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] # "HEALTHY")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] = "HEALTHY")
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_worker_id] = ClampMaxProbeNonce((state.probe_nonce[req_worker_id] + 1))], !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "SUSPECT"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnClaimSlot ==
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ ((state.claim_held[req_claim] = TRUE) /\ (state.claim_worker[req_claim] = req_worker_id))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (state.drain_phase = "RESERVED")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ ((((state.drain_active = FALSE) /\ (state.worker_status[req_worker_id] = "HEALTHY")) /\ (state.worker_slots[req_worker_id] < state.worker_max_slots[req_worker_id])) /\ (state.claim_held[req_claim] = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_claim] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_claim] = req_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![req_worker_id] = ClampMaxWorkerSlots((state.worker_slots[req_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (((state.worker_status[req_worker_id] # "HEALTHY") \/ (state.worker_slots[req_worker_id] >= state.worker_max_slots[req_worker_id])) \/ (state.claim_held[req_claim] = TRUE))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnReleaseSlot ==
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ ((state.drain_active = TRUE) /\ (state.drain_holder = req_claim))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE", !.drain_worker = "none"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (state.claim_held[req_claim] = TRUE)
     /\ (state.worker_slots[req_worker_id] > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_claim] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_claim] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![req_worker_id] = ClampMaxWorkerSlots((state.worker_slots[req_worker_id] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (state.claim_held[req_claim] = TRUE)
     /\ ~((state.worker_slots[req_worker_id] > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_claim] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_claim] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (state.claim_held[req_claim] = FALSE)
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnReportProbeResults ==
  \/ \E req_worker_id \in Workers :
     \E req_nonce \in 0..MaxNonce :
     /\ (req_worker_id # "")
     /\ (req_nonce # state.probe_nonce[req_worker_id])
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     \E req_nonce \in 0..MaxNonce :
     /\ (req_worker_id # "")
     /\ (state.worker_status[req_worker_id] # "SUSPECT")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     \E req_nonce \in 0..MaxNonce :
     /\ (req_worker_id # "")
     /\ ((req_nonce = state.probe_nonce[req_worker_id]) /\ (state.worker_status[req_worker_id] = "SUSPECT"))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     \E req_nonce \in 0..MaxNonce :
     /\ (req_worker_id # "")
     /\ ((req_nonce = state.probe_nonce[req_worker_id]) /\ (state.worker_status[req_worker_id] # "DEAD"))
     /\ (state.drain_worker = req_worker_id)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [claimKey \in Claims |-> IF (state.claim_held[claimKey] /\ (state.claim_worker[claimKey] = req_worker_id)) THEN FALSE ELSE state.claim_held[claimKey]], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE", !.drain_worker = "none", !.worker_slots = [state.worker_slots EXCEPT ![req_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_worker_id \in Workers :
     \E req_nonce \in 0..MaxNonce :
     /\ (req_worker_id # "")
     /\ ((req_nonce = state.probe_nonce[req_worker_id]) /\ (state.worker_status[req_worker_id] # "DEAD"))
     /\ ~((state.drain_worker = req_worker_id))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [claimKey \in Claims |-> IF (state.claim_held[claimKey] /\ (state.claim_worker[claimKey] = req_worker_id)) THEN FALSE ELSE state.claim_held[claimKey]], !.worker_slots = [state.worker_slots EXCEPT ![req_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnReserveDrain ==
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (((state.drain_active = TRUE) \/ (state.claim_held[req_claim] = TRUE)) \/ (state.worker_status[req_worker_id] # "HEALTHY"))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_claim \in Claims :
     \E req_worker_id \in Workers :
     /\ (req_claim # "")
     /\ (((state.drain_active = FALSE) /\ (state.claim_held[req_claim] = FALSE)) /\ (state.worker_status[req_worker_id] = "HEALTHY"))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = req_claim, !.drain_phase = "RESERVED", !.drain_worker = req_worker_id], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnLivenessSweep ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     /\ ((state.drain_active = FALSE) \/ (state.drain_epoch # req.epoch))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     /\ ((state.drain_active = TRUE) /\ (state.drain_epoch = req.epoch))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE", !.drain_worker = "none"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnAckOutbox ==
  \/ \E req_message_id \in Messages :
     /\ (req_message_id # "")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_message_id \in Messages :
     /\ (req_message_id # "")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ListProcesses ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PlacePlacement ==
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
  \/ OnRegisterProcess
  \/ OnHeartbeat
  \/ OnReportSuspect
  \/ OnClaimSlot
  \/ OnReleaseSlot
  \/ OnReportProbeResults
  \/ OnReserveDrain
  \/ OnLivenessSweep
  \/ OnAckOutbox
  \/ ListProcesses
  \/ PlacePlacement
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(OnRegisterProcess) /\ WF_vars(OnHeartbeat) /\ WF_vars(OnReportSuspect) /\ WF_vars(OnClaimSlot) /\ WF_vars(OnReleaseSlot) /\ WF_vars(OnReportProbeResults) /\ WF_vars(OnReserveDrain) /\ WF_vars(OnLivenessSweep) /\ WF_vars(OnAckOutbox) /\ WF_vars(ListProcesses) /\ WF_vars(PlacePlacement)

Inv_NoOversubscription == ((state.worker_slots["w1"] <= state.worker_max_slots["w1"]) /\ (state.worker_slots["w2"] <= state.worker_max_slots["w2"]))

Inv_DeadWorkerZeroLoad == ((((state.worker_status["w1"] # "DEAD") \/ (state.worker_slots["w1"] = 0))) /\ (((state.worker_status["w2"] # "DEAD") \/ (state.worker_slots["w2"] = 0))))

Inv_ConsistentDrainState == (((state.drain_phase = "RESERVED")) = state.drain_active)

Live_DrainEventuallyClears == ((state.drain_phase = "RESERVED")) ~> ((state.drain_phase = "IDLE"))

====
