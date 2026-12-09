---- MODULE ProcessRegistry ----
EXTENDS Naturals, Sequences, FiniteSets

LeaseKeys == {"c1", "c2"}
ProcessIDs == {"w1", "w2"}
Workers == {"w1", "w2"}

MaxOutbox == 3
MaxInFlightProbes == 1
MaxDrainEpoch == 2
MaxEpoch == 2
MaxMaxConcurrency == 4
MaxProbeNonce == 3
MaxWorkerMaxSlots == 2
MaxWorkerSlots == 2

ClampMaxDrainEpoch(v) == IF v <= MaxDrainEpoch THEN v ELSE MaxDrainEpoch
ClampMaxProbeNonce(v) == IF v <= MaxProbeNonce THEN v ELSE MaxProbeNonce
ClampMaxWorkerMaxSlots(v) == IF v <= MaxWorkerMaxSlots THEN v ELSE MaxWorkerMaxSlots
ClampMaxWorkerSlots(v) == IF v <= MaxWorkerSlots THEN v ELSE MaxWorkerSlots

MessageSet == {}

ReminderSet == [name : {"process-liveness-probe"}, epoch : 0..MaxEpoch]

ProbeSet == [worker : Workers, nonce : 0..MaxProbeNonce]

VARIABLES state, outbox, network, reminders, probes, sf_claim_slot_pc, sf_claim_slot_wake, sf_claim_slot_arg, sf_report_probe_results_pc, sf_report_probe_results_wake, sf_report_probe_results_arg

vars == <<state, outbox, network, reminders, probes, sf_claim_slot_pc, sf_claim_slot_wake, sf_claim_slot_arg, sf_report_probe_results_pc, sf_report_probe_results_wake, sf_report_probe_results_arg>>

StateSet == [worker_status : [Workers -> {"NONE", "HEALTHY", "SUSPECT", "DEAD"}], worker_max_slots : [Workers -> 0..MaxWorkerMaxSlots], worker_slots : [Workers -> 0..MaxWorkerSlots], probe_nonce : [Workers -> 0..MaxProbeNonce], worker_tainted : [Workers -> BOOLEAN], ready_workers : SUBSET Workers, suspect_workers : SUBSET Workers, claim_held : [LeaseKeys -> BOOLEAN], claim_worker : [LeaseKeys -> {"none", "w1", "w2"}], drain_phase : {"IDLE", "RESERVED"}, drain_active : BOOLEAN, drain_holder : {"none", "c1", "c2"}, drain_epoch : 0..MaxDrainEpoch]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet
  /\ sf_claim_slot_pc \in {"IDLE", "WAIT_1"}
  /\ sf_claim_slot_wake \in BOOLEAN
  /\ sf_claim_slot_arg \in Workers \cup {"none"}
  /\ sf_report_probe_results_pc \in {"IDLE", "WAIT_1"}
  /\ sf_report_probe_results_wake \in BOOLEAN
  /\ sf_report_probe_results_arg \in Workers \cup {"none"}

Init ==
  /\ state = [worker_status |-> [k \in Workers |-> "NONE"], worker_max_slots |-> [k \in Workers |-> 0], worker_slots |-> [k \in Workers |-> 0], probe_nonce |-> [k \in Workers |-> 0], worker_tainted |-> [k \in Workers |-> FALSE], ready_workers |-> {}, suspect_workers |-> {}, claim_held |-> [k \in LeaseKeys |-> FALSE], claim_worker |-> [k \in LeaseKeys |-> "none"], drain_phase |-> "IDLE", drain_active |-> FALSE, drain_holder |-> "none", drain_epoch |-> 0]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}
  /\ sf_claim_slot_pc = "IDLE"
  /\ sf_claim_slot_wake = FALSE
  /\ sf_claim_slot_arg = "none"
  /\ sf_report_probe_results_pc = "IDLE"
  /\ sf_report_probe_results_wake = FALSE
  /\ sf_report_probe_results_arg = "none"

CanonicalizeState(raw, nextProbes, nextReminders) ==
  [raw EXCEPT
    !.probe_nonce = [w \in Workers |->
         IF raw.worker_status[w] \in {"NONE", "HEALTHY", "SUSPECT", "DEAD"} /\ ~(\E p \in nextProbes : p.worker = w)
         THEN 0 ELSE raw.probe_nonce[w]]
  ]

RegisterProcess ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ (0 < req_max_concurrency)
     /\ (req_max_concurrency <= 0)
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce(0)], !.ready_workers = ((state.ready_workers \cup {req_process_id}) \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ (0 < req_max_concurrency)
     /\ ~((req_max_concurrency <= 0))
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce(0)], !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ ~((0 < req_max_concurrency))
     /\ (req_max_concurrency <= 0)
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce(0)], !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ ~((0 < req_max_concurrency))
     /\ ~((req_max_concurrency <= 0))
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce(0)], !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce(0)]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (state.worker_slots[req_process_id] <= req_max_concurrency)
     /\ (0 < req_max_concurrency)
     /\ (0 < req_max_concurrency)
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (state.worker_slots[req_process_id] <= req_max_concurrency)
     /\ (0 < req_max_concurrency)
     /\ ~((0 < req_max_concurrency))
     /\ state' = CanonicalizeState([state EXCEPT !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (state.worker_slots[req_process_id] <= req_max_concurrency)
     /\ ~((0 < req_max_concurrency))
     /\ (0 < req_max_concurrency)
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ (state.worker_slots[req_process_id] <= req_max_concurrency)
     /\ ~((0 < req_max_concurrency))
     /\ ~((0 < req_max_concurrency))
     /\ state' = CanonicalizeState([state EXCEPT !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ ~((state.worker_slots[req_process_id] <= req_max_concurrency))
     /\ (0 < req_max_concurrency)
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ ~((state.worker_slots[req_process_id] <= req_max_concurrency))
     /\ ~((0 < req_max_concurrency))
     /\ state' = CanonicalizeState([state EXCEPT !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

Heartbeat ==
  \/ \E req_process_id \in ProcessIDs :
     /\ (0 < state.worker_max_slots[req_process_id])
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))], !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     /\ ~((0 < state.worker_max_slots[req_process_id]))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

ReportSuspect ==
  \/ \E req_process_id \in ProcessIDs :
     /\ (0 < state.worker_max_slots[req_process_id])
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))], !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \cup {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "SUSPECT"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     /\ ~((0 < state.worker_max_slots[req_process_id]))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

Stage0_ClaimSlot ==
  /\ sf_claim_slot_pc = "IDLE"
  /\ sf_claim_slot_wake = TRUE
  /\ \E peek1 \in state.ready_workers : (Cardinality(state.ready_workers) > 0 /\ sf_claim_slot_arg' = peek1)
  /\ sf_claim_slot_wake' = FALSE
  /\ sf_claim_slot_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_report_probe_results_pc
  /\ UNCHANGED sf_report_probe_results_wake
  /\ UNCHANGED sf_report_probe_results_arg

ClaimSlot_Resume ==
  \/ \E req_lease_key \in LeaseKeys :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = sf_claim_slot_arg], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = sf_claim_slot_arg]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = sf_claim_slot_arg]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = req_lease_key, !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ sf_claim_slot_pc = "WAIT_1"
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_claim_slot_pc' = "IDLE"
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

ReleaseSlot ==
  \/ \E req_lease_key \in LeaseKeys :
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_lease_key \in LeaseKeys :
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

UpdateTaints ==
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

Stage0_ReportProbeResults ==
  /\ sf_report_probe_results_pc = "IDLE"
  /\ sf_report_probe_results_wake = TRUE
  /\ \E peek1 \in state.suspect_workers : (Cardinality(state.suspect_workers) > 0 /\ sf_report_probe_results_arg' = peek1)
  /\ sf_report_probe_results_wake' = FALSE
  /\ sf_report_probe_results_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_claim_slot_pc
  /\ UNCHANGED sf_claim_slot_wake
  /\ UNCHANGED sf_claim_slot_arg

ReportProbeResults_Resume ==
  \/ /\ sf_report_probe_results_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {sf_report_probe_results_arg}), !.suspect_workers = (state.suspect_workers \ {sf_report_probe_results_arg}), !.worker_status = [state.worker_status EXCEPT ![sf_report_probe_results_arg] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_report_probe_results_pc' = "IDLE"
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
  \/ /\ state.drain_active
     /\ sf_report_probe_results_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE", !.ready_workers = (state.ready_workers \ {sf_report_probe_results_arg}), !.suspect_workers = (state.suspect_workers \ {sf_report_probe_results_arg}), !.worker_slots = [state.worker_slots EXCEPT ![sf_report_probe_results_arg] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![sf_report_probe_results_arg] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_report_probe_results_pc' = "IDLE"
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
  \/ /\ ~(state.drain_active)
     /\ sf_report_probe_results_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {sf_report_probe_results_arg}), !.suspect_workers = (state.suspect_workers \ {sf_report_probe_results_arg}), !.worker_slots = [state.worker_slots EXCEPT ![sf_report_probe_results_arg] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![sf_report_probe_results_arg] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_report_probe_results_pc' = "IDLE"
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
  \/ /\ sf_report_probe_results_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.claim_worker = [state.claim_worker EXCEPT ![sf_report_probe_results_arg] = "none"], !.suspect_workers = (state.suspect_workers \ {sf_report_probe_results_arg})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_report_probe_results_pc' = "IDLE"
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg

LivenessSweep ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_holder = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     /\ state' = CanonicalizeState([state EXCEPT !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

ListProcesses ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_claim_slot_pc
     /\ UNCHANGED sf_claim_slot_wake
     /\ UNCHANGED sf_claim_slot_arg
     /\ UNCHANGED sf_report_probe_results_pc
     /\ UNCHANGED sf_report_probe_results_wake
     /\ UNCHANGED sf_report_probe_results_arg

PublishHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \notin network
  /\ network' = network \cup {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_claim_slot_pc
  /\ UNCHANGED sf_claim_slot_wake
  /\ UNCHANGED sf_claim_slot_arg
  /\ UNCHANGED sf_report_probe_results_pc
  /\ UNCHANGED sf_report_probe_results_wake
  /\ UNCHANGED sf_report_probe_results_arg

SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)
     \/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_claim_slot_pc
  /\ UNCHANGED sf_claim_slot_wake
  /\ UNCHANGED sf_claim_slot_arg
  /\ UNCHANGED sf_report_probe_results_pc
  /\ UNCHANGED sf_report_probe_results_wake
  /\ UNCHANGED sf_report_probe_results_arg

RetryHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \in network
  /\ network' = {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_claim_slot_pc
  /\ UNCHANGED sf_claim_slot_wake
  /\ UNCHANGED sf_claim_slot_arg
  /\ UNCHANGED sf_report_probe_results_pc
  /\ UNCHANGED sf_report_probe_results_wake
  /\ UNCHANGED sf_report_probe_results_arg

Next ==
  \/ RegisterProcess
  \/ Heartbeat
  \/ ReportSuspect
  \/ Stage0_ClaimSlot
  \/ ClaimSlot_Resume
  \/ ReleaseSlot
  \/ UpdateTaints
  \/ Stage0_ReportProbeResults
  \/ ReportProbeResults_Resume
  \/ LivenessSweep
  \/ ListProcesses
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_ClaimSlot) /\ WF_vars(ClaimSlot_Resume) /\ WF_vars(Stage0_ReportProbeResults) /\ WF_vars(ReportProbeResults_Resume) /\ WF_vars(RegisterProcess) /\ WF_vars(Heartbeat) /\ WF_vars(ReportSuspect) /\ WF_vars(ReleaseSlot) /\ WF_vars(UpdateTaints) /\ WF_vars(LivenessSweep) /\ WF_vars(ListProcesses)

Inv_NoOversubscription == (((("w1" \in state.ready_workers)) => ((state.worker_max_slots["w1"] > 0))) /\ ((("w2" \in state.ready_workers)) => ((state.worker_max_slots["w2"] > 0))))

Inv_DeadWorkerZeroLoad == ((((state.worker_status["w1"] = "DEAD")) => (((state.worker_slots["w1"] = 0) /\ ~(("w1" \in state.ready_workers))))) /\ (((state.worker_status["w2"] = "DEAD")) => (((state.worker_slots["w2"] = 0) /\ ~(("w2" \in state.ready_workers))))))

Inv_ConsistentDrainState == ((((state.drain_phase = "RESERVED")) => (state.drain_active)) /\ ((state.drain_active) => ((state.drain_phase = "RESERVED"))))

Live_DrainEventuallyClears == ((state.drain_phase = "RESERVED")) ~> ((state.drain_phase = "IDLE"))

Live_ClaimSlotProgress ==
  [](((Cardinality(state.ready_workers) > 0) /\ sf_claim_slot_pc = "IDLE") => <>(sf_claim_slot_pc # "IDLE" \/ ~(Cardinality(state.ready_workers) > 0)))

Live_ReportProbeResultsProgress ==
  [](((Cardinality(state.suspect_workers) > 0) /\ sf_report_probe_results_pc = "IDLE") => <>(sf_report_probe_results_pc # "IDLE" \/ ~(Cardinality(state.suspect_workers) > 0)))

====
