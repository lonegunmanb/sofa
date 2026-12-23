---- MODULE DispatcherRegistry ----
EXTENDS Naturals, Sequences, FiniteSets

Tasks == {"t1", "t2"}
Workers == {"w1"}

MaxOutbox == 3
MaxInFlightProbes == 1
MaxIncarnation == 2
MaxProbeNonce == 1
MaxRegistrySlotGen == 2
MaxRestarts == 1
MaxSlots == 1
MaxStaleLeaseGen == 2
MaxTaskLease == 2

ClampMaxIncarnation(v) == IF v <= MaxIncarnation THEN v ELSE MaxIncarnation
ClampMaxRegistrySlotGen(v) == IF v <= MaxRegistrySlotGen THEN v ELSE MaxRegistrySlotGen
ClampMaxRestarts(v) == IF v <= MaxRestarts THEN v ELSE MaxRestarts
ClampMaxStaleLeaseGen(v) == IF v <= MaxStaleLeaseGen THEN v ELSE MaxStaleLeaseGen
ClampMaxTaskLease(v) == IF v <= MaxTaskLease THEN v ELSE MaxTaskLease

MessageSet == {}

ReminderSet == [name : {"dispatch-launch", "dispatch-reconcile", "dispatch-rehydrate", "dispatch-release"}, epoch : 0..0]

ProbeSet == [worker : Tasks, nonce : 0..MaxProbeNonce]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [incarnation : 0..MaxIncarnation, restarts : 0..MaxRestarts, task_status : [Tasks -> {"ABSENT", "QUEUED", "LAUNCHING", "RUNNING", "DONE"}], task_lease : [Tasks -> 0..MaxTaskLease], registry_slot_owner : {"none", "t1", "t2"}, registry_slot_gen : 0..MaxRegistrySlotGen, stale_lease_gen : 0..MaxStaleLeaseGen, dispatcher_tracked : [Tasks -> BOOLEAN], wake_pending : BOOLEAN, preclaim_lease : [Tasks -> {"none", "l1"}], slot_phase : {"IDLE", "PRECLAIMED", "BIND_BLOCKED", "BOUND", "RELEASE_PENDING"}, canceled_task : {"none", "t1", "t2"}, rehydrate_pending : BOOLEAN, probe_nonce : [Tasks -> 0..MaxProbeNonce]]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes \subseteq ProbeSet

Init ==
  /\ state = [incarnation |-> 0, restarts |-> 0, task_status |-> [k \in Tasks |-> "ABSENT"], task_lease |-> [k \in Tasks |-> 0], registry_slot_owner |-> "none", registry_slot_gen |-> 0, stale_lease_gen |-> 0, dispatcher_tracked |-> [k \in Tasks |-> FALSE], wake_pending |-> FALSE, preclaim_lease |-> [k \in Tasks |-> "none"], slot_phase |-> "IDLE", canceled_task |-> "none", rehydrate_pending |-> FALSE, probe_nonce |-> [k \in Tasks |-> 0]]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  [raw EXCEPT
    !.probe_nonce = [w \in Tasks |->
         IF raw.task_status[w] \in {"ABSENT", "QUEUED", "LAUNCHING", "RUNNING", "DONE"} /\ ~(\E p \in nextProbes : p.worker = w)
         THEN 0 ELSE raw.probe_nonce[w]]
  ]

Start ==
  \/ /\ ((state.incarnation = 0) /\ (state.restarts = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.incarnation = ClampMaxIncarnation(1)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Submit ==
  \/ \E req_task \in Tasks :
     /\ (state.incarnation >= 1)
     /\ (state.task_status[req_task] = "ABSENT")
     /\ ((state.task_status["t1"] # "QUEUED") /\ (state.task_status["t2"] # "QUEUED"))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [state.dispatcher_tracked EXCEPT ![req_task] = TRUE], !.task_status = [state.task_status EXCEPT ![req_task] = "QUEUED"], !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReconcileT1 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-reconcile"} :
     /\ (state.incarnation >= 1)
     /\ state.wake_pending
     /\ (state.registry_slot_owner = "none")
     /\ (state.slot_phase = "IDLE")
     /\ state.dispatcher_tracked["t1"]
     /\ (state.task_status["t1"] = "QUEUED")
     /\ (state.registry_slot_gen < 2)
     /\ state' = CanonicalizeState([state EXCEPT !.preclaim_lease = [state.preclaim_lease EXCEPT !["t1"] = "l1"], !.registry_slot_gen = ClampMaxRegistrySlotGen((state.registry_slot_gen + 1)), !.registry_slot_owner = "t1", !.slot_phase = "PRECLAIMED", !.task_status = [state.task_status EXCEPT !["t1"] = "LAUNCHING"], !.wake_pending = FALSE], probes, (reminders \cup {[name |-> "dispatch-launch", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-launch", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReconcileT2 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-reconcile"} :
     /\ (state.incarnation >= 1)
     /\ state.wake_pending
     /\ (state.registry_slot_owner = "none")
     /\ (state.slot_phase = "IDLE")
     /\ state.dispatcher_tracked["t2"]
     /\ (state.task_status["t2"] = "QUEUED")
     /\ (state.registry_slot_gen < 2)
     /\ state' = CanonicalizeState([state EXCEPT !.preclaim_lease = [state.preclaim_lease EXCEPT !["t2"] = "l1"], !.registry_slot_gen = ClampMaxRegistrySlotGen((state.registry_slot_gen + 1)), !.registry_slot_owner = "t2", !.slot_phase = "PRECLAIMED", !.task_status = [state.task_status EXCEPT !["t2"] = "LAUNCHING"], !.wake_pending = FALSE], probes, (reminders \cup {[name |-> "dispatch-launch", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-launch", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReconcileBusy ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-reconcile"} :
     /\ (state.incarnation >= 1)
     /\ state.wake_pending
     /\ (state.registry_slot_owner # "none")
     /\ (((state.dispatcher_tracked["t1"] /\ (state.task_status["t1"] = "QUEUED"))) \/ ((state.dispatcher_tracked["t2"] /\ (state.task_status["t2"] = "QUEUED"))))
     /\ state' = CanonicalizeState([state EXCEPT !.wake_pending = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RejectPreclaim ==
  \/ \E req_task \in Tasks :
     /\ (state.incarnation >= 1)
     /\ state.dispatcher_tracked[req_task]
     /\ (state.registry_slot_owner = req_task)
     /\ (state.slot_phase = "PRECLAIMED")
     /\ (state.task_status[req_task] = "LAUNCHING")
     /\ (state.task_lease[req_task] = 0)
     /\ (state.preclaim_lease[req_task] = "l1")
     /\ state' = CanonicalizeState([state EXCEPT !.slot_phase = "BIND_BLOCKED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

BindT1 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-launch"} :
     /\ (state.incarnation >= 1)
     /\ state.dispatcher_tracked["t1"]
     /\ (state.registry_slot_owner = "t1")
     /\ (state.task_status["t1"] = "LAUNCHING")
     /\ (state.task_lease["t1"] = 0)
     /\ (state.preclaim_lease["t1"] = "l1")
     /\ ((state.slot_phase = "PRECLAIMED") \/ (state.slot_phase = "BIND_BLOCKED"))
     /\ state' = CanonicalizeState([state EXCEPT !.slot_phase = "BOUND", !.task_lease = [state.task_lease EXCEPT !["t1"] = ClampMaxTaskLease(state.registry_slot_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

BindT2 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-launch"} :
     /\ (state.incarnation >= 1)
     /\ state.dispatcher_tracked["t2"]
     /\ (state.registry_slot_owner = "t2")
     /\ (state.task_status["t2"] = "LAUNCHING")
     /\ (state.task_lease["t2"] = 0)
     /\ (state.preclaim_lease["t2"] = "l1")
     /\ ((state.slot_phase = "PRECLAIMED") \/ (state.slot_phase = "BIND_BLOCKED"))
     /\ state' = CanonicalizeState([state EXCEPT !.slot_phase = "BOUND", !.task_lease = [state.task_lease EXCEPT !["t2"] = ClampMaxTaskLease(state.registry_slot_gen)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

StartT1 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-launch"} :
     /\ (state.incarnation >= 1)
     /\ state.dispatcher_tracked["t1"]
     /\ (state.task_status["t1"] = "LAUNCHING")
     /\ (state.registry_slot_owner = "t1")
     /\ (state.slot_phase = "BOUND")
     /\ (state.task_lease["t1"] # 0)
     /\ (state.task_lease["t1"] = state.registry_slot_gen)
     /\ (state.preclaim_lease["t1"] = "l1")
     /\ state' = CanonicalizeState([state EXCEPT !.task_status = [state.task_status EXCEPT !["t1"] = "RUNNING"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

StartT2 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-launch"} :
     /\ (state.incarnation >= 1)
     /\ state.dispatcher_tracked["t2"]
     /\ (state.task_status["t2"] = "LAUNCHING")
     /\ (state.registry_slot_owner = "t2")
     /\ (state.slot_phase = "BOUND")
     /\ (state.task_lease["t2"] # 0)
     /\ (state.task_lease["t2"] = state.registry_slot_gen)
     /\ (state.preclaim_lease["t2"] = "l1")
     /\ state' = CanonicalizeState([state EXCEPT !.task_status = [state.task_status EXCEPT !["t2"] = "RUNNING"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

CancelBlockedLaunch ==
  \/ \E req_task \in Tasks :
     /\ (state.incarnation >= 1)
     /\ state.dispatcher_tracked[req_task]
     /\ (state.registry_slot_owner = req_task)
     /\ (state.task_status[req_task] = "LAUNCHING")
     /\ (state.task_lease[req_task] = 0)
     /\ (state.preclaim_lease[req_task] = "l1")
     /\ ((state.slot_phase = "PRECLAIMED") \/ (state.slot_phase = "BIND_BLOCKED"))
     /\ state' = CanonicalizeState([state EXCEPT !.canceled_task = req_task, !.slot_phase = "RELEASE_PENDING", !.task_status = [state.task_status EXCEPT ![req_task] = "DONE"], !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0], [name |-> "dispatch-release", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0], [name |-> "dispatch-release", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Complete ==
  \/ \E req_task \in Tasks :
     /\ (state.incarnation >= 1)
     /\ (state.task_status[req_task] = "RUNNING")
     /\ (state.registry_slot_owner = req_task)
     /\ (state.slot_phase = "BOUND")
     /\ (state.task_lease[req_task] # 0)
     /\ (state.task_lease[req_task] = state.registry_slot_gen)
     /\ state' = CanonicalizeState([state EXCEPT !.slot_phase = "RELEASE_PENDING", !.task_status = [state.task_status EXCEPT ![req_task] = "DONE"], !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0], [name |-> "dispatch-release", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0], [name |-> "dispatch-release", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ConfirmReleaseT1 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-release"} :
     /\ (state.incarnation >= 1)
     /\ (state.registry_slot_owner = "t1")
     /\ (state.slot_phase = "RELEASE_PENDING")
     /\ (state.task_status["t1"] = "DONE")
     /\ ((state.task_lease["t1"] # 0) \/ (state.preclaim_lease["t1"] # "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [state.dispatcher_tracked EXCEPT !["t1"] = FALSE], !.preclaim_lease = [state.preclaim_lease EXCEPT !["t1"] = "none"], !.registry_slot_owner = "none", !.slot_phase = "IDLE", !.task_lease = [state.task_lease EXCEPT !["t1"] = ClampMaxTaskLease(0)], !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ConfirmReleaseT2 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-release"} :
     /\ (state.incarnation >= 1)
     /\ (state.registry_slot_owner = "t2")
     /\ (state.slot_phase = "RELEASE_PENDING")
     /\ (state.task_status["t2"] = "DONE")
     /\ ((state.task_lease["t2"] # 0) \/ (state.preclaim_lease["t2"] # "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [state.dispatcher_tracked EXCEPT !["t2"] = FALSE], !.preclaim_lease = [state.preclaim_lease EXCEPT !["t2"] = "none"], !.registry_slot_owner = "none", !.slot_phase = "IDLE", !.task_lease = [state.task_lease EXCEPT !["t2"] = ClampMaxTaskLease(0)], !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Restart ==
  \/ /\ (state.incarnation = 1)
     /\ (state.restarts = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = FALSE] EXCEPT !["t2"] = FALSE], !.incarnation = ClampMaxIncarnation((state.incarnation + 1)), !.rehydrate_pending = TRUE, !.restarts = ClampMaxRestarts((state.restarts + 1)), !.stale_lease_gen = ClampMaxStaleLeaseGen(state.registry_slot_gen), !.wake_pending = FALSE], probes, (reminders \cup {[name |-> "dispatch-rehydrate", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-rehydrate", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Rehydrate_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-rehydrate"} :
     /\ (state.incarnation = 2)
     /\ (state.restarts = 1)
     /\ state.rehydrate_pending
     /\ (((((state.task_status["t1"] = "QUEUED") \/ (state.task_status["t1"] = "LAUNCHING")) \/ (state.task_status["t1"] = "RUNNING")) \/ (state.task_lease["t1"] # 0)) \/ (state.preclaim_lease["t1"] # "none"))
     /\ (((((state.task_status["t2"] = "QUEUED") \/ (state.task_status["t2"] = "LAUNCHING")) \/ (state.task_status["t2"] = "RUNNING")) \/ (state.task_lease["t2"] # 0)) \/ (state.preclaim_lease["t2"] # "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = TRUE] EXCEPT !["t2"] = TRUE], !.rehydrate_pending = FALSE, !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Rehydrate_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-rehydrate"} :
     /\ (state.incarnation = 2)
     /\ (state.restarts = 1)
     /\ state.rehydrate_pending
     /\ (((((state.task_status["t1"] = "QUEUED") \/ (state.task_status["t1"] = "LAUNCHING")) \/ (state.task_status["t1"] = "RUNNING")) \/ (state.task_lease["t1"] # 0)) \/ (state.preclaim_lease["t1"] # "none"))
     /\ ~((((((state.task_status["t2"] = "QUEUED") \/ (state.task_status["t2"] = "LAUNCHING")) \/ (state.task_status["t2"] = "RUNNING")) \/ (state.task_lease["t2"] # 0)) \/ (state.preclaim_lease["t2"] # "none")))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = TRUE] EXCEPT !["t2"] = FALSE], !.rehydrate_pending = FALSE, !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Rehydrate_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-rehydrate"} :
     /\ (state.incarnation = 2)
     /\ (state.restarts = 1)
     /\ state.rehydrate_pending
     /\ ~((((((state.task_status["t1"] = "QUEUED") \/ (state.task_status["t1"] = "LAUNCHING")) \/ (state.task_status["t1"] = "RUNNING")) \/ (state.task_lease["t1"] # 0)) \/ (state.preclaim_lease["t1"] # "none")))
     /\ (((((state.task_status["t2"] = "QUEUED") \/ (state.task_status["t2"] = "LAUNCHING")) \/ (state.task_status["t2"] = "RUNNING")) \/ (state.task_lease["t2"] # 0)) \/ (state.preclaim_lease["t2"] # "none"))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = FALSE] EXCEPT !["t2"] = TRUE], !.rehydrate_pending = FALSE, !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Rehydrate_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "dispatch-rehydrate"} :
     /\ (state.incarnation = 2)
     /\ (state.restarts = 1)
     /\ state.rehydrate_pending
     /\ ~((((((state.task_status["t1"] = "QUEUED") \/ (state.task_status["t1"] = "LAUNCHING")) \/ (state.task_status["t1"] = "RUNNING")) \/ (state.task_lease["t1"] # 0)) \/ (state.preclaim_lease["t1"] # "none")))
     /\ ~((((((state.task_status["t2"] = "QUEUED") \/ (state.task_status["t2"] = "LAUNCHING")) \/ (state.task_status["t2"] = "RUNNING")) \/ (state.task_lease["t2"] # 0)) \/ (state.preclaim_lease["t2"] # "none")))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [[state.dispatcher_tracked EXCEPT !["t1"] = FALSE] EXCEPT !["t2"] = FALSE], !.rehydrate_pending = FALSE, !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Rehydrate ==
  \/ Rehydrate_Branch0
  \/ Rehydrate_Branch1
  \/ Rehydrate_Branch2
  \/ Rehydrate_Branch3

StaleRelease ==
  \/ \E req_task \in Tasks :
     /\ (state.restarts >= 1)
     /\ (state.registry_slot_owner # "none")
     /\ (req_task = state.registry_slot_owner)
     /\ (state.slot_phase # "IDLE")
     /\ (state.stale_lease_gen = state.registry_slot_gen)
     /\ (state.task_lease[req_task] # 0)
     /\ (state.task_lease[req_task] = state.stale_lease_gen)
     /\ (state.task_lease[req_task] = state.registry_slot_gen)
     /\ (state.task_status[req_task] # "RUNNING")
     /\ ~((((state.task_status[req_task] = "LAUNCHING") /\ (state.slot_phase = "BOUND"))))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatcher_tracked = [state.dispatcher_tracked EXCEPT ![req_task] = FALSE], !.preclaim_lease = [state.preclaim_lease EXCEPT ![req_task] = "none"], !.registry_slot_owner = "none", !.slot_phase = "IDLE", !.task_lease = [state.task_lease EXCEPT ![req_task] = ClampMaxTaskLease(0)], !.wake_pending = TRUE], probes, (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "dispatch-reconcile", epoch |-> 0]})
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
  \/ Start
  \/ Submit
  \/ ReconcileT1
  \/ ReconcileT2
  \/ ReconcileBusy
  \/ RejectPreclaim
  \/ BindT1
  \/ BindT2
  \/ StartT1
  \/ StartT2
  \/ CancelBlockedLaunch
  \/ Complete
  \/ ConfirmReleaseT1
  \/ ConfirmReleaseT2
  \/ Restart
  \/ Rehydrate
  \/ StaleRelease
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(ReconcileT1) /\ WF_vars(ReconcileT2) /\ WF_vars(ReconcileBusy) /\ WF_vars(BindT1) /\ WF_vars(BindT2) /\ WF_vars(StartT1) /\ WF_vars(StartT2) /\ WF_vars(ConfirmReleaseT1) /\ WF_vars(ConfirmReleaseT2) /\ WF_vars(Rehydrate) /\ WF_vars(Rehydrate_Branch0) /\ WF_vars(Rehydrate_Branch1) /\ WF_vars(Rehydrate_Branch2) /\ WF_vars(Rehydrate_Branch3)

Inv_NoOrphanPreclaimSlot == (\A qKey1 \in Tasks : (((((state.registry_slot_owner = qKey1)) => (((((state.slot_phase # "IDLE") /\ ((((state.slot_phase = "PRECLAIMED") \/ (state.slot_phase = "BIND_BLOCKED"))) => ((((state.preclaim_lease[qKey1] # "none") /\ (state.task_lease[qKey1] = 0)) /\ (state.task_status[qKey1] = "LAUNCHING"))))) /\ (((state.slot_phase = "BOUND")) => ((((state.task_lease[qKey1] # 0) /\ (state.task_lease[qKey1] = state.registry_slot_gen)) /\ (((state.task_status[qKey1] = "LAUNCHING") \/ (state.task_status[qKey1] = "RUNNING"))))))) /\ (((state.slot_phase = "RELEASE_PENDING")) => (((((state.task_lease[qKey1] # 0) \/ (state.preclaim_lease[qKey1] # "none"))) /\ (state.task_status[qKey1] = "DONE"))))))) /\ (((state.registry_slot_owner = "none")) => ((((state.slot_phase = "IDLE") /\ (state.task_lease[qKey1] = 0)) /\ (state.preclaim_lease[qKey1] = "none")))))))

Inv_NoDoubleReleaseLiveLease == (\A qKey2 \in Tasks : (((((state.task_status[qKey2] = "RUNNING")) => (((((state.registry_slot_owner = qKey2) /\ (state.slot_phase = "BOUND")) /\ (state.task_lease[qKey2] # 0)) /\ (state.task_lease[qKey2] = state.registry_slot_gen)))) /\ (((state.task_status[qKey2] = "LAUNCHING")) => ((((state.registry_slot_owner = qKey2) /\ ((((state.slot_phase = "PRECLAIMED") \/ (state.slot_phase = "BIND_BLOCKED")) \/ (state.slot_phase = "BOUND")))) /\ (((state.slot_phase = "BOUND")) => (((state.task_lease[qKey2] # 0) /\ (state.task_lease[qKey2] = state.registry_slot_gen))))))))))

Inv_AtMostOneActivePerSlot == ~((((((state.task_status["t1"] = "LAUNCHING") \/ (state.task_status["t1"] = "RUNNING"))) /\ (((state.task_status["t2"] = "LAUNCHING") \/ (state.task_status["t2"] = "RUNNING"))))))

Live_NoLostWakeup == (\A qKey3 \in Tasks : (((((state.registry_slot_owner = "none") /\ state.dispatcher_tracked[qKey3]) /\ (state.task_status[qKey3] = "QUEUED"))) ~> ((((state.task_status[qKey3] = "RUNNING") \/ (state.task_status[qKey3] = "DONE")) \/ (state.canceled_task = qKey3)))))

Live_RestartRehydrateConverges == (\A qKey4 \in Tasks : ((((((state.restarts >= 1) /\ state.rehydrate_pending)) ~> ((~(state.rehydrate_pending) /\ (state.dispatcher_tracked[qKey4] = ((((((state.task_status[qKey4] = "QUEUED") \/ (state.task_status[qKey4] = "LAUNCHING")) \/ (state.task_status[qKey4] = "RUNNING")) \/ (state.task_lease[qKey4] # 0)) \/ (state.preclaim_lease[qKey4] # "none"))))))) /\ (((((state.restarts >= 1) /\ (state.task_status[qKey4] = "QUEUED")) /\ (state.registry_slot_owner = "none"))) ~> ((((state.task_status[qKey4] = "RUNNING") \/ (state.task_status[qKey4] = "DONE")) \/ (state.canceled_task = qKey4)))))))

====
