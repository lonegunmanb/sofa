---- MODULE RunDispatchLiveness ----
EXTENDS Naturals, Sequences, FiniteSets

MaxOutbox == 3

MessageSet == {}

ReminderSet == [name : {"run-reconcile"}, epoch : 0..0]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [run_status : {"RUNNING", "PAUSING", "PAUSED", "SUCCEEDED", "FAILED"}, global_paused : BOOLEAN, upstream_status : {"PENDING", "SUCCEEDED"}, ready_status : {"PENDING", "RUNNING", "SUCCEEDED"}, reminder_armed : BOOLEAN]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [run_status |-> "RUNNING", global_paused |-> FALSE, upstream_status |-> "PENDING", ready_status |-> "PENDING", reminder_armed |-> FALSE]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

DropInitialDispatch ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.global_paused = FALSE)
     /\ (state.upstream_status = "PENDING")
     /\ (state.ready_status = "PENDING")
     /\ (state.reminder_armed = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.reminder_armed = TRUE, !.upstream_status = "SUCCEEDED"], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Reconcile ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ (state.run_status = "RUNNING")
     /\ (state.global_paused = FALSE)
     /\ (state.upstream_status = "SUCCEEDED")
     /\ (state.ready_status = "PENDING")
     /\ (state.reminder_armed = TRUE)
     /\ state' = CanonicalizeState([state EXCEPT !.ready_status = "RUNNING"], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PauseRun ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.global_paused = FALSE)
     /\ (state.ready_status = "PENDING")
     /\ state' = CanonicalizeState([state EXCEPT !.run_status = "PAUSING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

SettlePause ==
  \/ /\ (state.run_status = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.run_status = "PAUSED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ResumeRun ==
  \/ /\ (state.run_status = "PAUSED")
     /\ (state.global_paused = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.reminder_armed = TRUE, !.run_status = "RUNNING"], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GlobalPause ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.global_paused = FALSE)
     /\ (state.ready_status = "PENDING")
     /\ state' = CanonicalizeState([state EXCEPT !.global_paused = TRUE, !.run_status = "PAUSED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

SystemResume ==
  \/ /\ (state.run_status = "PAUSED")
     /\ (state.global_paused = TRUE)
     /\ state' = CanonicalizeState([state EXCEPT !.global_paused = FALSE, !.reminder_armed = TRUE, !.run_status = "RUNNING"], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

SiblingFail ==
  \/ /\ (state.run_status = "RUNNING")
     /\ (state.ready_status = "PENDING")
     /\ state' = CanonicalizeState([state EXCEPT !.run_status = "FAILED"], probes, reminders)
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
  \/ DropInitialDispatch
  \/ Reconcile
  \/ PauseRun
  \/ SettlePause
  \/ ResumeRun
  \/ GlobalPause
  \/ SystemResume
  \/ SiblingFail
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile)

Inv_DispatchOnlyWhileRunning == (((state.ready_status = "RUNNING")) => (((state.run_status = "RUNNING") /\ (state.global_paused = FALSE))))

Inv_ReadyNodeHasReconcileReminder == ((((((state.run_status = "RUNNING") /\ (state.global_paused = FALSE)) /\ (state.upstream_status = "SUCCEEDED")) /\ (state.ready_status = "PENDING"))) => (state.reminder_armed))

Live_ReadyNodeDispatch == []((([](((((state.run_status = "RUNNING") /\ (state.global_paused = FALSE)) /\ (state.upstream_status = "SUCCEEDED")) /\ (state.ready_status = "PENDING")))) => (<>((state.ready_status # "PENDING")))))

====
