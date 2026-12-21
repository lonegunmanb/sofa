---- MODULE ProcessRegistry ----
EXTENDS Naturals, Sequences, FiniteSets

DrainHolderKeys == {"c1", "c2"}
DrainHolderOwners == {"o1"}
LeaseKeys == {"c1", "c2"}
OwnerKeys == {"o1"}
ProcessIDs == {"w1", "w2"}
Workers == {"w1", "w2"}

MaxOutbox == 3
MaxInFlightProbes == 1
MaxDrainEpoch == 1
MaxDrainGen == 2
MaxDrainHolderGen == 2
MaxEpoch == 1
MaxLeaseGen == 2
MaxMaxConcurrency == 1
MaxOwnerActiveGen == 2
MaxOwnerPendingGen == 2
MaxProbeNonce == 1
MaxRemainingActiveGen == 2
MaxRemainingPendingGen == 2
MaxWorkerMaxSlots == 1
MaxWorkerSlots == 1

ClampMaxDrainEpoch(v) == IF v <= MaxDrainEpoch THEN v ELSE MaxDrainEpoch
ClampMaxDrainGen(v) == IF v <= MaxDrainGen THEN v ELSE MaxDrainGen
ClampMaxOwnerActiveGen(v) == IF v <= MaxOwnerActiveGen THEN v ELSE MaxOwnerActiveGen
ClampMaxOwnerPendingGen(v) == IF v <= MaxOwnerPendingGen THEN v ELSE MaxOwnerPendingGen
ClampMaxProbeNonce(v) == IF v <= MaxProbeNonce THEN v ELSE MaxProbeNonce
ClampMaxWorkerMaxSlots(v) == IF v <= MaxWorkerMaxSlots THEN v ELSE MaxWorkerMaxSlots
ClampMaxWorkerSlots(v) == IF v <= MaxWorkerSlots THEN v ELSE MaxWorkerSlots

MessageSet == {}

ReminderSet == [name : {"process-liveness-probe"}, epoch : 0..MaxEpoch]

ProbeSet == [worker : Workers, nonce : 0..MaxProbeNonce]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [worker_status : [Workers -> {"NONE", "HEALTHY", "SUSPECT", "DEAD"}], worker_max_slots : [Workers -> 0..MaxWorkerMaxSlots], worker_slots : [Workers -> 0..MaxWorkerSlots], probe_nonce : [Workers -> 0..MaxProbeNonce], worker_tainted : [Workers -> BOOLEAN], ready_workers : SUBSET Workers, suspect_workers : SUBSET Workers, claim_held : [LeaseKeys -> BOOLEAN], claim_worker : [LeaseKeys -> {"none", "w1", "w2"}], drain_phase : {"IDLE", "RESERVED"}, drain_active : BOOLEAN, drain_holder : {"none", "c1", "c2"}, drain_epoch : 0..MaxDrainEpoch, owner_active_gen : [OwnerKeys -> 0..MaxOwnerActiveGen], owner_pending_gen : [OwnerKeys -> 0..MaxOwnerPendingGen], drain_owner : {"none", "o1"}, drain_gen : 0..MaxDrainGen]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet

Init ==
  /\ state = [worker_status |-> [k \in Workers |-> "NONE"], worker_max_slots |-> [k \in Workers |-> 0], worker_slots |-> [k \in Workers |-> 0], probe_nonce |-> [k \in Workers |-> 0], worker_tainted |-> [k \in Workers |-> FALSE], ready_workers |-> {}, suspect_workers |-> {}, claim_held |-> [k \in LeaseKeys |-> FALSE], claim_worker |-> [k \in LeaseKeys |-> "none"], drain_phase |-> "IDLE", drain_active |-> FALSE, drain_holder |-> "none", drain_epoch |-> 0, owner_active_gen |-> [k \in OwnerKeys |-> 0], owner_pending_gen |-> [k \in OwnerKeys |-> 0], drain_owner |-> "none", drain_gen |-> 0]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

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
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ ~((state.worker_slots[req_process_id] <= req_max_concurrency))
     /\ (0 < req_max_concurrency)
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ ~((state.worker_slots[req_process_id] <= req_max_concurrency))
     /\ ~((0 < req_max_concurrency))
     /\ state' = CanonicalizeState([state EXCEPT !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Heartbeat ==
  \/ \E req_process_id \in ProcessIDs :
     /\ (0 < state.worker_max_slots[req_process_id])
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))], !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ ~((0 < state.worker_max_slots[req_process_id]))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReportSuspect ==
  \/ \E req_process_id \in ProcessIDs :
     /\ (0 < state.worker_max_slots[req_process_id])
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))], !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \cup {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "SUSPECT"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ ~((0 < state.worker_max_slots[req_process_id]))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id})], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ClaimSlot ==
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)][req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ (Cardinality(state.ready_workers) > 0)))
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key]))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ (Cardinality(state.ready_workers) > 0)
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = CHOOSE x \in state.ready_workers : TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])))
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (state.owner_pending_gen[req_owner_key] > 0)) /\ (state.owner_pending_gen[req_owner_key] <= req_lease_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen <= req_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~((Cardinality(state.ready_workers) > 0))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen))))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)][req_owner_key])) /\ ~((((TRUE /\ (req_drain_holder_owner = req_owner_key)) /\ (ClampMaxDrainGen(req_drain_holder_gen) < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)] EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)][req_owner_key])) /\ ~((((TRUE /\ (req_drain_holder_owner = req_owner_key)) /\ (ClampMaxDrainGen(req_drain_holder_gen) < req_lease_gen))))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)][req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)] EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)][req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen))))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen))))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((TRUE /\ ("none" = req_owner_key)) /\ (ClampMaxDrainGen(0) < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((TRUE /\ ("none" = req_owner_key)) /\ (ClampMaxDrainGen(0) < req_lease_gen))))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen))))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ (((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ ~((((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen < req_lease_gen))))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key]))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # req_owner_key)) \/ (state.drain_gen # req_lease_gen))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = req_owner_key, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key]))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # req_owner_key)) \/ (state.drain_gen # req_lease_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_lease_gen > 0))
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_owner_key # "") /\ (req_lease_gen > 0)))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_lease_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_owner_key # "") /\ (req_lease_gen > 0)))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ state.drain_active
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ state.drain_active
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(state.drain_active)
     /\ ((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(state.drain_active)
     /\ ~(((((req_owner_key # "") /\ (req_lease_gen > 0)) /\ (req_lease_gen > state.owner_active_gen[req_owner_key])) /\ (req_lease_gen >= state.owner_pending_gen[req_owner_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_lease_gen \in 0..MaxLeaseGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReleaseSlot ==
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_remaining_active_gen < state.owner_active_gen[req_owner_key]))
     /\ (req_remaining_active_gen = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_remaining_active_gen < state.owner_active_gen[req_owner_key]))
     /\ ~((req_remaining_active_gen = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_remaining_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_owner_key # "") /\ (req_remaining_active_gen < state.owner_active_gen[req_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((FALSE /\ ("none" = req_owner_key)) /\ (ClampMaxDrainGen(0) > req_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((FALSE /\ ("none" = req_owner_key)) /\ (ClampMaxDrainGen(0) > req_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((FALSE /\ ("none" = req_owner_key)) /\ (ClampMaxDrainGen(0) > req_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((FALSE /\ ("none" = req_owner_key)) /\ (ClampMaxDrainGen(0) > req_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ (req_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)][req_drain_holder_owner]))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)][req_drain_holder_owner]))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # req_drain_holder_owner)) \/ (ClampMaxDrainGen(0) # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(FALSE) \/ ("none" # req_drain_holder_key)) \/ ("none" # "none")) \/ (ClampMaxDrainGen(0) # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)][req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)][req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)] EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)][req_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key]))))
     /\ ~((req_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = req_owner_key)) /\ (state.drain_gen > req_remaining_pending_gen)))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_owner_key] = ClampMaxOwnerPendingGen(req_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(req_drain_holder_gen), !.drain_holder = req_drain_holder_key, !.drain_owner = req_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # req_drain_holder_owner)) \/ (state.drain_gen # req_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![req_drain_holder_owner] = ClampMaxOwnerPendingGen(req_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0))
     /\ ~(((req_drain_holder_gen > state.owner_active_gen[req_drain_holder_owner]) /\ (req_drain_holder_gen >= state.owner_pending_gen[req_drain_holder_owner])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ ((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key]))
     /\ ~(((req_drain_holder_owner # "") /\ (req_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # req_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((((req_owner_key # "") /\ (req_remaining_pending_gen < state.owner_pending_gen[req_owner_key])) /\ (((req_remaining_pending_gen = 0) \/ (req_remaining_pending_gen > state.owner_active_gen[req_owner_key])))))
     /\ ~(((req_drain_holder_key # "") /\ ~(state.claim_held[req_drain_holder_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_remaining_active_gen < state.owner_active_gen[req_owner_key]))
     /\ (req_remaining_active_gen = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((req_owner_key # "") /\ (req_remaining_active_gen < state.owner_active_gen[req_owner_key]))
     /\ ~((req_remaining_active_gen = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![req_owner_key] = ClampMaxOwnerActiveGen(req_remaining_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((req_owner_key # "") /\ (req_remaining_active_gen < state.owner_active_gen[req_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (req_lease_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E req_owner_key \in OwnerKeys :
     \E req_remaining_active_gen \in 0..MaxRemainingActiveGen :
     \E req_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E req_drain_holder_key \in DrainHolderKeys :
     \E req_drain_holder_owner \in DrainHolderOwners :
     \E req_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((req_lease_key # ""))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

UpdateTaints ==
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState([state EXCEPT !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReportProbeResults ==
  \/ /\ (Cardinality(state.suspect_workers) > 0)
     /\ (0 < state.worker_max_slots[CHOOSE x \in state.suspect_workers : TRUE])
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {CHOOSE x \in state.suspect_workers : TRUE}), !.suspect_workers = (state.suspect_workers \ {CHOOSE x \in state.suspect_workers : TRUE}), !.worker_status = [state.worker_status EXCEPT ![CHOOSE x \in state.suspect_workers : TRUE] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.suspect_workers) > 0)
     /\ ~((0 < state.worker_max_slots[CHOOSE x \in state.suspect_workers : TRUE]))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((Cardinality(state.suspect_workers) > 0))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.suspect_workers) > 0)
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.ready_workers = (state.ready_workers \ {CHOOSE x \in state.suspect_workers : TRUE}), !.suspect_workers = (state.suspect_workers \ {CHOOSE x \in state.suspect_workers : TRUE}), !.worker_slots = [state.worker_slots EXCEPT ![CHOOSE x \in state.suspect_workers : TRUE] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![CHOOSE x \in state.suspect_workers : TRUE] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (Cardinality(state.suspect_workers) > 0)
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {CHOOSE x \in state.suspect_workers : TRUE}), !.suspect_workers = (state.suspect_workers \ {CHOOSE x \in state.suspect_workers : TRUE}), !.worker_slots = [state.worker_slots EXCEPT ![CHOOSE x \in state.suspect_workers : TRUE] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![CHOOSE x \in state.suspect_workers : TRUE] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((Cardinality(state.suspect_workers) > 0))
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

LivenessSweep ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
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
  \/ RegisterProcess
  \/ Heartbeat
  \/ ReportSuspect
  \/ ClaimSlot
  \/ ReleaseSlot
  \/ UpdateTaints
  \/ ReportProbeResults
  \/ LivenessSweep
  \/ ListProcesses
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(LivenessSweep)

Inv_NoOversubscription == (((("w1" \in state.ready_workers)) => ((state.worker_max_slots["w1"] > 0))) /\ ((("w2" \in state.ready_workers)) => ((state.worker_max_slots["w2"] > 0))))

Inv_DeadWorkerZeroLoad == ((((state.worker_status["w1"] = "DEAD")) => (((state.worker_slots["w1"] = 0) /\ ~(("w1" \in state.ready_workers))))) /\ (((state.worker_status["w2"] = "DEAD")) => (((state.worker_slots["w2"] = 0) /\ ~(("w2" \in state.ready_workers))))))

Inv_ConsistentDrainState == ((((state.drain_phase = "RESERVED")) => (state.drain_active)) /\ ((state.drain_active) => ((state.drain_phase = "RESERVED"))))

Inv_DrainHolderNotLeased == ((((state.drain_holder = "c1")) => (~(state.claim_held["c1"]))) /\ (((state.drain_holder = "c2")) => (~(state.claim_held["c2"]))))

Inv_NoSupersededPendingOrDrain == (((((((((state.owner_pending_gen["o1"] > 0) /\ (state.owner_active_gen["o1"] > 0))) => ((state.owner_pending_gen["o1"] > state.owner_active_gen["o1"]))) /\ ((((state.drain_active /\ (state.drain_owner = "o1")) /\ (state.owner_active_gen["o1"] > 0))) => ((state.drain_gen > state.owner_active_gen["o1"])))) /\ ((((state.drain_active /\ (state.drain_owner = "o1")) /\ (state.owner_pending_gen["o1"] > 0))) => ((state.drain_gen >= state.owner_pending_gen["o1"])))) /\ ((~(state.drain_active)) => (((state.drain_owner = "none") /\ (state.drain_gen = 0))))) /\ (((state.drain_owner = "none")) => ((state.drain_gen = 0)))) /\ (((state.drain_gen = 0)) => ((state.drain_owner = "none"))))

Live_DrainEventuallyClears == ((state.drain_phase = "RESERVED")) ~> ((state.drain_phase = "IDLE"))

====
