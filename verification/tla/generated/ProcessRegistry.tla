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

StateSet == [idle_shutdown_retired : BOOLEAN, worker_status : [Workers -> {"NONE", "HEALTHY", "SUSPECT", "DEAD"}], worker_max_slots : [Workers -> 0..MaxWorkerMaxSlots], worker_slots : [Workers -> 0..MaxWorkerSlots], probe_nonce : [Workers -> 0..MaxProbeNonce], worker_shutting_down : [Workers -> BOOLEAN], worker_tainted : [Workers -> BOOLEAN], ready_workers : SUBSET Workers, suspect_workers : SUBSET Workers, claim_held : [LeaseKeys -> BOOLEAN], claim_worker : [LeaseKeys -> {"none", "w1", "w2"}], drain_phase : {"IDLE", "RESERVED"}, drain_active : BOOLEAN, drain_holder : {"none", "c1", "c2"}, drain_epoch : 0..MaxDrainEpoch, owner_active_gen : [OwnerKeys -> 0..MaxOwnerActiveGen], owner_pending_gen : [OwnerKeys -> 0..MaxOwnerPendingGen], drain_owner : {"none", "o1"}, drain_gen : 0..MaxDrainGen]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet

Init ==
  /\ state = [idle_shutdown_retired |-> FALSE, worker_status |-> [k \in Workers |-> "NONE"], worker_max_slots |-> [k \in Workers |-> 0], worker_slots |-> [k \in Workers |-> 0], probe_nonce |-> [k \in Workers |-> 0], worker_shutting_down |-> [k \in Workers |-> FALSE], worker_tainted |-> [k \in Workers |-> FALSE], ready_workers |-> {}, suspect_workers |-> {}, claim_held |-> [k \in LeaseKeys |-> FALSE], claim_worker |-> [k \in LeaseKeys |-> "none"], drain_phase |-> "IDLE", drain_active |-> FALSE, drain_holder |-> "none", drain_epoch |-> 0, owner_active_gen |-> [k \in OwnerKeys |-> 0], owner_pending_gen |-> [k \in OwnerKeys |-> 0], drain_owner |-> "none", drain_gen |-> 0]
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
  \/ \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_process_id \in ProcessIDs :
     /\ ((req_max_concurrency > 0) /\ (((state.worker_max_slots[req_process_id] = 0) \/ (state.worker_status[req_process_id] = "DEAD"))))
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_process_id \in ProcessIDs :
     /\ ~(((req_max_concurrency > 0) /\ (((state.worker_max_slots[req_process_id] = 0) \/ (state.worker_status[req_process_id] = "DEAD")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_process_id \in ProcessIDs :
     /\ (((state.worker_max_slots[req_process_id] > 0) /\ (req_max_concurrency > 0)) /\ (state.worker_status[req_process_id] # "DEAD"))
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(req_max_concurrency)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_process_id \in ProcessIDs :
     /\ ~((((state.worker_max_slots[req_process_id] > 0) /\ (req_max_concurrency > 0)) /\ (state.worker_status[req_process_id] # "DEAD")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_process_id \in ProcessIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Heartbeat ==
  \/ \E req_process_id \in ProcessIDs :
     /\ ((0 < state.worker_max_slots[req_process_id]) /\ (state.worker_status[req_process_id] # "DEAD"))
     /\ Cardinality({p \in probes : p.worker = req_process_id}) < MaxInFlightProbes
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![req_process_id] = ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))], !.ready_workers = (state.ready_workers \cup {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "HEALTHY"]], (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> req_process_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[req_process_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     /\ ~(((0 < state.worker_max_slots[req_process_id]) /\ (state.worker_status[req_process_id] # "DEAD")))
     /\ state' = CanonicalizeState(state, probes, reminders)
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

ReportSuspect ==
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ (state.worker_status[proj_worker_id] = "HEALTHY")
     /\ Cardinality({p \in probes : p.worker = proj_worker_id}) < MaxInFlightProbes
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.probe_nonce = [state.probe_nonce EXCEPT ![proj_worker_id] = ClampMaxProbeNonce((state.probe_nonce[proj_worker_id] + 1))], !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \cup {proj_worker_id}), !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "SUSPECT"]], (probes \cup {[worker |-> proj_worker_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[proj_worker_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> proj_worker_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[proj_worker_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ (state.worker_status[proj_worker_id] = "HEALTHY")
     /\ Cardinality({p \in probes : p.worker = proj_worker_id}) < MaxInFlightProbes
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState([state EXCEPT !.probe_nonce = [state.probe_nonce EXCEPT ![proj_worker_id] = ClampMaxProbeNonce((state.probe_nonce[proj_worker_id] + 1))], !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \cup {proj_worker_id}), !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "SUSPECT"]], (probes \cup {[worker |-> proj_worker_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[proj_worker_id] + 1))]}), reminders)
     /\ probes' = (probes \cup {[worker |-> proj_worker_id, nonce |-> ClampMaxProbeNonce((state.probe_nonce[proj_worker_id] + 1))]})
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~((state.worker_status[proj_worker_id] = "HEALTHY"))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~((state.worker_status[proj_worker_id] = "HEALTHY"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_drain_cleared \in BOOLEAN :
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_drain_cleared \in BOOLEAN :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ClaimSlot ==
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~([state.claim_held EXCEPT ![req_lease_key] = TRUE][state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] > 0)) /\ ([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_lease_gen < ClampMaxDrainGen(0))))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (state.drain_holder # req_lease_key)) /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_lease_gen < state.drain_gen)))))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ (((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ state.claim_held[req_lease_key]
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (FALSE /\ ("none" = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((FALSE /\ ("none" = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ state.claim_held[req_lease_key]
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = ""))))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = TRUE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = proj_worker_id], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots((state.worker_slots[proj_worker_id] + 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     /\ ~((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])))
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (state.owner_pending_gen[proj_owner_key] > 0)) /\ (state.owner_pending_gen[proj_owner_key] <= proj_lease_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ state.drain_active) /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen <= proj_lease_gen)))
     /\ ~(state.claim_held[req_lease_key])
     /\ ~(((((proj_worker_id \in state.ready_workers) /\ ~(state.worker_shutting_down[proj_worker_id])) /\ (state.worker_slots[proj_worker_id] < state.worker_max_slots[proj_worker_id])) /\ (((state.claim_worker[req_lease_key] = "none") \/ (state.claim_worker[req_lease_key] = "")))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen)))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((TRUE /\ (proj_drain_holder_owner = proj_owner_key)) /\ (ClampMaxDrainGen(proj_drain_holder_gen) < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_drain_holder_owner = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_drain_holder_gen))))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((TRUE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ (((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])) /\ ~((((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen < proj_lease_gen))))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen)))))
     /\ (TRUE /\ ~(state.claim_held[req_lease_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen)))))
     /\ ~((TRUE /\ ~(state.claim_held[req_lease_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen))))))
     /\ (TRUE /\ ~(state.claim_held[req_lease_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen))))))
     /\ ~((TRUE /\ ~(state.claim_held[req_lease_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [[state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)] EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key]))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)][proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen)))))
     /\ (TRUE /\ ~(state.claim_held[req_lease_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen)))))
     /\ ~((TRUE /\ ~(state.claim_held[req_lease_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen))))))
     /\ (TRUE /\ ~(state.claim_held[req_lease_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((TRUE /\ (proj_owner_key = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(proj_lease_gen))))))
     /\ ~((TRUE /\ ~(state.claim_held[req_lease_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_lease_gen), !.drain_holder = req_lease_key, !.drain_owner = proj_owner_key, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~(((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # proj_owner_key)) \/ (state.drain_gen # proj_lease_gen)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ((proj_owner_key # "") /\ (proj_lease_gen > 0))
     /\ ~(((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ (TRUE /\ ~(state.claim_held[req_lease_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_lease_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ ~((TRUE /\ ~(state.claim_held[req_lease_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_lease_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ (TRUE /\ ~(state.claim_held[req_lease_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_lease_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ (~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((TRUE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ ~((TRUE /\ ~(state.claim_held[req_lease_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = req_lease_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(((proj_owner_key # "") /\ (proj_lease_gen > 0)))
     /\ ~((~(state.claim_held[req_lease_key]) /\ ((((~(state.drain_active) \/ (state.drain_holder # req_lease_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ state.drain_active
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((FALSE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ state.drain_active
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((FALSE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ state.drain_active
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((FALSE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0)))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ state.drain_active
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((FALSE /\ ("none" = proj_owner_key)))) \/ (proj_owner_active_gen < ClampMaxDrainGen(0))))))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(state.drain_active)
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(state.drain_active)
     /\ ((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ ((([state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key] = 0) \/ (proj_owner_active_gen < [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)][proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_lease_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(state.drain_active)
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ (((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen))))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_owner_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_lease_gen \in 0..MaxLeaseGen :
     \E proj_owner_active_gen \in 0..MaxOwnerActiveGen :
     /\ ~(state.drain_active)
     /\ ~(((((proj_owner_key # "") /\ (proj_lease_gen > 0)) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key])))
     /\ ~((((((proj_owner_key # "") /\ (proj_owner_active_gen > 0)) /\ (proj_owner_active_gen > state.owner_active_gen[proj_owner_key])) /\ (((state.owner_pending_gen[proj_owner_key] = 0) \/ (proj_owner_active_gen < state.owner_pending_gen[proj_owner_key])))) /\ ((~(((state.drain_active /\ (state.drain_owner = proj_owner_key)))) \/ (proj_owner_active_gen < state.drain_gen)))))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ state.drain_active
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ ~(state.drain_active)
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReleaseSlot ==
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ (proj_remaining_active_gen = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ ~((proj_remaining_active_gen = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_remaining_active_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~(((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ~(((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ~(((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)][proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)][proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)][proj_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)][proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)][proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)][proj_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ (proj_remaining_active_gen = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ ~((proj_remaining_active_gen = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_remaining_active_gen)], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~(((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ (req_lease_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ (state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0))
     /\ ~((req_lease_key # ""))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_slots = [state.worker_slots EXCEPT ![state.claim_worker[req_lease_key]] = ClampMaxWorkerSlots((state.worker_slots[state.claim_worker[req_lease_key]] - 1))]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ (proj_remaining_active_gen = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ ~((proj_remaining_active_gen = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_remaining_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~(((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ~(((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((ClampMaxDrainEpoch((state.drain_epoch + 1)) + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ~(((FALSE /\ ("none" = proj_owner_key)) /\ (ClampMaxDrainGen(0) > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (state.drain_active /\ (state.drain_holder = req_lease_key))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ~(((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ~(((state.drain_active /\ (state.drain_owner = proj_owner_key)) /\ (state.drain_gen > proj_remaining_pending_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((state.drain_active /\ (state.drain_holder = req_lease_key)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)][proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)][proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)][proj_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ (proj_remaining_pending_gen = 0)
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)][proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)][proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)] EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)][proj_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key]))))
     /\ ~((proj_remaining_pending_gen = 0))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(proj_remaining_pending_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # proj_drain_holder_owner)) \/ (state.drain_gen # proj_drain_holder_gen)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((((~(state.drain_active) \/ (state.drain_holder # proj_drain_holder_key)) \/ (state.drain_owner # "none")) \/ (state.drain_gen # 0)))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_pending_gen \in 0..MaxRemainingPendingGen :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((((proj_owner_key # "") /\ (proj_remaining_pending_gen < state.owner_pending_gen[proj_owner_key])) /\ (((proj_remaining_pending_gen = 0) \/ (proj_remaining_pending_gen > state.owner_active_gen[proj_owner_key])))))
     /\ ~(((proj_drain_holder_key # "") /\ ~([state.claim_held EXCEPT ![req_lease_key] = FALSE][proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ (proj_remaining_active_gen = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key]))
     /\ ~((proj_remaining_active_gen = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"], !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(proj_remaining_active_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     \E proj_owner_key \in OwnerKeys :
     \E proj_remaining_active_gen \in 0..MaxRemainingActiveGen :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~(((proj_owner_key # "") /\ (proj_remaining_active_gen < state.owner_active_gen[proj_owner_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ (req_lease_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [state.claim_held EXCEPT ![req_lease_key] = FALSE], !.claim_worker = [state.claim_worker EXCEPT ![req_lease_key] = "none"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_lease_key \in LeaseKeys :
     /\ ~((state.claim_held[req_lease_key] /\ (state.worker_slots[state.claim_worker[req_lease_key]] > 0)))
     /\ ~((req_lease_key # ""))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

UpdateTaints ==
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_shutting_down \in BOOLEAN :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = proj_shutting_down], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~(((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED", !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner]))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(proj_drain_holder_gen), !.drain_holder = proj_drain_holder_key, !.drain_owner = proj_drain_holder_owner, !.drain_phase = "RESERVED", !.owner_pending_gen = [state.owner_pending_gen EXCEPT ![proj_drain_holder_owner] = ClampMaxOwnerPendingGen(proj_drain_holder_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ (state.drain_active /\ ~(state.claim_held[state.drain_holder]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> state.drain_epoch]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0))
     /\ ~(((proj_drain_holder_gen > state.owner_active_gen[proj_drain_holder_owner]) /\ (proj_drain_holder_gen >= state.owner_pending_gen[proj_drain_holder_owner])))
     /\ ~((state.drain_active /\ ~(state.claim_held[state.drain_holder])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ (TRUE /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "process-liveness-probe", epoch |-> ClampMaxDrainEpoch((state.drain_epoch + 1))]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     \E proj_drain_holder_owner \in DrainHolderOwners :
     \E proj_drain_holder_gen \in 0..MaxDrainHolderGen :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key]))
     /\ ~(((proj_drain_holder_owner # "") /\ (proj_drain_holder_gen > 0)))
     /\ ~((TRUE /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = TRUE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = proj_drain_holder_key, !.drain_owner = "none", !.drain_phase = "RESERVED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_drain_holder_key \in DrainHolderKeys :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ~(((proj_drain_holder_key # "") /\ ~(state.claim_held[proj_drain_holder_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ArchiveShutdownWorker ==
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((state.worker_shutting_down[req_process_id] /\ (state.worker_slots[req_process_id] = 0)) /\ (((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((state.worker_shutting_down[req_process_id] /\ (state.worker_slots[req_process_id] = 0)) /\ (((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT"))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {req_process_id}), !.suspect_workers = (state.suspect_workers \ {req_process_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![req_process_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![req_process_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![req_process_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![req_process_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![req_process_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((state.worker_shutting_down[req_process_id] /\ (state.worker_slots[req_process_id] = 0)) /\ (((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((state.worker_shutting_down[req_process_id] /\ (state.worker_slots[req_process_id] = 0)) /\ (((state.worker_status[req_process_id] = "HEALTHY") \/ (state.worker_status[req_process_id] = "SUSPECT")))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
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
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT"))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![proj_worker_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT"))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![proj_worker_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT")))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT")))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((proj_worker_id \in state.suspect_workers) /\ (0 < state.worker_max_slots[proj_worker_id]))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.ready_workers = (state.ready_workers \cup {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((proj_worker_id \in state.suspect_workers) /\ (0 < state.worker_max_slots[proj_worker_id]))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \cup {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "HEALTHY"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((proj_worker_id \in state.suspect_workers) /\ (0 < state.worker_max_slots[proj_worker_id])))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((proj_worker_id \in state.suspect_workers) /\ (0 < state.worker_max_slots[proj_worker_id])))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((proj_worker_id \in state.suspect_workers) /\ ((~(state.worker_shutting_down[proj_worker_id]) \/ (state.worker_slots[proj_worker_id] > 0))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [key \in LeaseKeys |-> IF (state.claim_worker[key] = proj_worker_id) THEN FALSE ELSE state.claim_held[key]], !.claim_worker = [key \in LeaseKeys |-> IF (state.claim_worker[key] = proj_worker_id) THEN "none" ELSE state.claim_worker[key]], !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.idle_shutdown_retired = (state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)), !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ((proj_worker_id \in state.suspect_workers) /\ ((~(state.worker_shutting_down[proj_worker_id]) \/ (state.worker_slots[proj_worker_id] > 0))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState([state EXCEPT !.claim_held = [key \in LeaseKeys |-> IF (state.claim_worker[key] = proj_worker_id) THEN FALSE ELSE state.claim_held[key]], !.claim_worker = [key \in LeaseKeys |-> IF (state.claim_worker[key] = proj_worker_id) THEN "none" ELSE state.claim_worker[key]], !.idle_shutdown_retired = (state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)), !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "DEAD"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((proj_worker_id \in state.suspect_workers) /\ ((~(state.worker_shutting_down[proj_worker_id]) \/ (state.worker_slots[proj_worker_id] > 0)))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     /\ ~(((proj_worker_id \in state.suspect_workers) /\ ((~(state.worker_shutting_down[proj_worker_id]) \/ (state.worker_slots[proj_worker_id] > 0)))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_drain_cleared \in BOOLEAN :
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E proj_drain_cleared \in BOOLEAN :
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

LivenessSweep_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT"))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ (proj_owner_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)], !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![proj_worker_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT"))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ ~((proj_owner_key # ""))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![proj_worker_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT"))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ (proj_owner_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)], !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![proj_worker_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT"))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ~((proj_owner_key # ""))
     /\ state' = CanonicalizeState([state EXCEPT !.ready_workers = (state.ready_workers \ {proj_worker_id}), !.suspect_workers = (state.suspect_workers \ {proj_worker_id}), !.worker_max_slots = [state.worker_max_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerMaxSlots(0)], !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE], !.worker_slots = [state.worker_slots EXCEPT ![proj_worker_id] = ClampMaxWorkerSlots(0)], !.worker_status = [state.worker_status EXCEPT ![proj_worker_id] = "NONE"], !.worker_tainted = [state.worker_tainted EXCEPT ![proj_worker_id] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ~(((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT")))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ (proj_owner_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ~(((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT")))))
     /\ (proj_drain_cleared /\ state.drain_active)
     /\ ~((proj_owner_key # ""))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ~(((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT")))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ (proj_owner_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_worker_id \in Workers :
     \E proj_drain_cleared \in BOOLEAN :
     \E proj_owner_key \in OwnerKeys :
     /\ ~(((state.worker_shutting_down[proj_worker_id] /\ (state.worker_slots[proj_worker_id] = 0)) /\ (((state.worker_status[proj_worker_id] = "HEALTHY") \/ (state.worker_status[proj_worker_id] = "SUSPECT")))))
     /\ ~((proj_drain_cleared /\ state.drain_active))
     /\ ~((proj_owner_key # ""))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_owner_key \in OwnerKeys :
     /\ (proj_owner_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE", !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch9 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_owner_key \in OwnerKeys :
     /\ ~((proj_owner_key # ""))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_active = FALSE, !.drain_epoch = ClampMaxDrainEpoch((state.drain_epoch + 1)), !.drain_gen = ClampMaxDrainGen(0), !.drain_holder = "none", !.drain_owner = "none", !.drain_phase = "IDLE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch10 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_owner_key \in OwnerKeys :
     /\ (proj_owner_key # "")
     /\ state' = CanonicalizeState([state EXCEPT !.owner_active_gen = [state.owner_active_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerActiveGen(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch11 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     \E proj_owner_key \in OwnerKeys :
     /\ ~((proj_owner_key # ""))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep_Branch12 ==
  \/ \E req \in {r \in reminders : r.name = "process-liveness-probe"} :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

LivenessSweep ==
  \/ LivenessSweep_Branch0
  \/ LivenessSweep_Branch1
  \/ LivenessSweep_Branch2
  \/ LivenessSweep_Branch3
  \/ LivenessSweep_Branch4
  \/ LivenessSweep_Branch5
  \/ LivenessSweep_Branch6
  \/ LivenessSweep_Branch7
  \/ LivenessSweep_Branch8
  \/ LivenessSweep_Branch9
  \/ LivenessSweep_Branch10
  \/ LivenessSweep_Branch11
  \/ LivenessSweep_Branch12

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
  \/ ArchiveShutdownWorker
  \/ ReportProbeResults
  \/ LivenessSweep
  \/ ListProcesses
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(LivenessSweep) /\ WF_vars(LivenessSweep_Branch0) /\ WF_vars(LivenessSweep_Branch1) /\ WF_vars(LivenessSweep_Branch2) /\ WF_vars(LivenessSweep_Branch3) /\ WF_vars(LivenessSweep_Branch4) /\ WF_vars(LivenessSweep_Branch5) /\ WF_vars(LivenessSweep_Branch6) /\ WF_vars(LivenessSweep_Branch7) /\ WF_vars(LivenessSweep_Branch8) /\ WF_vars(LivenessSweep_Branch9) /\ WF_vars(LivenessSweep_Branch10) /\ WF_vars(LivenessSweep_Branch11) /\ WF_vars(LivenessSweep_Branch12)

Inv_NoOversubscription == (\A qElem1 \in state.ready_workers : ((state.worker_max_slots[qElem1] > 0)))

Inv_DeadWorkerZeroLoad == (\A qKey2 \in Workers : ((((state.worker_status[qKey2] = "DEAD")) => (((state.worker_slots[qKey2] = 0) /\ ~((qKey2 \in state.ready_workers)))))))

Inv_ConsistentDrainState == ((((state.drain_phase = "RESERVED")) => (state.drain_active)) /\ ((state.drain_active) => ((state.drain_phase = "RESERVED"))))

Inv_DrainHolderNotLeased == (((state.drain_holder # "none")) => (~(state.claim_held[state.drain_holder])))

Inv_NoSupersededPendingOrDrain == ((((((\A qKey3 \in OwnerKeys : (((((state.owner_pending_gen[qKey3] > 0) /\ (state.owner_active_gen[qKey3] > 0))) => ((state.owner_pending_gen[qKey3] > state.owner_active_gen[qKey3]))))) /\ ((((state.drain_active /\ (state.drain_owner # "none")) /\ (state.owner_active_gen[state.drain_owner] > 0))) => ((state.drain_gen > state.owner_active_gen[state.drain_owner])))) /\ ((((state.drain_active /\ (state.drain_owner # "none")) /\ (state.owner_pending_gen[state.drain_owner] > 0))) => ((state.drain_gen >= state.owner_pending_gen[state.drain_owner])))) /\ ((~(state.drain_active)) => (((state.drain_owner = "none") /\ (state.drain_gen = 0))))) /\ (((state.drain_owner = "none")) => ((state.drain_gen = 0)))) /\ (((state.drain_gen = 0)) => ((state.drain_owner = "none"))))

Inv_NoLiveLeaseOnArchivedWorker == ((\A qKey4 \in Workers : ((((state.worker_status[qKey4] = "NONE")) => ((state.worker_slots[qKey4] = 0))))) /\ (\A qKey5 \in LeaseKeys : (((state.claim_held[qKey5]) => ((state.worker_status[state.claim_worker[qKey5]] # "NONE"))))))

Inv_ShutdownIdleNeverDead == (~(state.idle_shutdown_retired) /\ (\A qKey6 \in Workers : ((((state.worker_shutting_down[qKey6] /\ (state.worker_slots[qKey6] = 0))) => ((state.worker_status[qKey6] # "DEAD"))))))

Inv_ShutdownTainted == (\A qKey7 \in Workers : (((state.worker_shutting_down[qKey7]) => (state.worker_tainted[qKey7]))))

Live_DrainEventuallyClears == ((state.drain_phase = "RESERVED")) ~> ((state.drain_phase = "IDLE"))

====
