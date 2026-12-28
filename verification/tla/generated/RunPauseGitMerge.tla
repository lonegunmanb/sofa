---- MODULE RunPauseGitMerge ----
EXTENDS Naturals, Sequences, FiniteSets

Heads == {"A", "B"}
Modes == {"COOPERATIVE", "GRACE", "IMMEDIATE"}

MaxOutbox == 2
MaxCapturedGitEpoch == 1
MaxCapturedGitGeneration == 1
MaxGeneration == 1
MaxGitDelivery == 2
MaxGitEpoch == 1
MaxGitPending == 2
MaxGitPublished == 2
MaxMergeEpoch == 1
MaxMergeSourceEpoch == 2
MaxOutboxDeliveries == 2
MaxOutboxEpoch == 1
MaxOutboxSourceEpoch == 2
MaxReworkCount == 2
MaxSenderQueue == 2
MaxTicketEpoch == 1
MaxTicketSourceEpoch == 1

ClampMaxCapturedGitEpoch(v) == IF v <= MaxCapturedGitEpoch THEN v ELSE MaxCapturedGitEpoch
ClampMaxCapturedGitGeneration(v) == IF v <= MaxCapturedGitGeneration THEN v ELSE MaxCapturedGitGeneration
ClampMaxGeneration(v) == IF v <= MaxGeneration THEN v ELSE MaxGeneration
ClampMaxGitDelivery(v) == IF v <= MaxGitDelivery THEN v ELSE MaxGitDelivery
ClampMaxGitEpoch(v) == IF v <= MaxGitEpoch THEN v ELSE MaxGitEpoch
ClampMaxGitPending(v) == IF v <= MaxGitPending THEN v ELSE MaxGitPending
ClampMaxGitPublished(v) == IF v <= MaxGitPublished THEN v ELSE MaxGitPublished
ClampMaxMergeEpoch(v) == IF v <= MaxMergeEpoch THEN v ELSE MaxMergeEpoch
ClampMaxMergeSourceEpoch(v) == IF v <= MaxMergeSourceEpoch THEN v ELSE MaxMergeSourceEpoch
ClampMaxOutboxDeliveries(v) == IF v <= MaxOutboxDeliveries THEN v ELSE MaxOutboxDeliveries
ClampMaxOutboxEpoch(v) == IF v <= MaxOutboxEpoch THEN v ELSE MaxOutboxEpoch
ClampMaxOutboxSourceEpoch(v) == IF v <= MaxOutboxSourceEpoch THEN v ELSE MaxOutboxSourceEpoch
ClampMaxReworkCount(v) == IF v <= MaxReworkCount THEN v ELSE MaxReworkCount
ClampMaxTicketEpoch(v) == IF v <= MaxTicketEpoch THEN v ELSE MaxTicketEpoch
ClampMaxTicketSourceEpoch(v) == IF v <= MaxTicketSourceEpoch THEN v ELSE MaxTicketSourceEpoch

MessageSet == {}

ReminderSet == [name : {"run-pause-reconcile", "run-resume-wake"}, epoch : 0..MaxCapturedGitEpoch]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [run_status : {"RUNNING", "PAUSING", "PAUSED"}, resumed : BOOLEAN, node_active : BOOLEAN, pause_mode : {"NONE", "COOPERATIVE", "GRACE", "IMMEDIATE"}, git_epoch : 0..MaxGitEpoch, generation : 0..MaxGeneration, git_pending : 0..MaxGitPending, git_delivery : 0..MaxGitDelivery, captured_git_epoch : 0..MaxCapturedGitEpoch, captured_git_generation : 0..MaxCapturedGitGeneration, git_published : 0..MaxGitPublished, git_published_stale : BOOLEAN, merge_epoch : 0..MaxMergeEpoch, merge_source_epoch : 0..MaxMergeSourceEpoch, merge_active : BOOLEAN, ticket_epoch : 0..MaxTicketEpoch, ticket_source_epoch : 0..MaxTicketSourceEpoch, merge_applied_stale : BOOLEAN, force_paused : BOOLEAN, rework_state : {"NONE", "A_PENDING", "A_ADVANCED"}, rework_count : 0..MaxReworkCount, resume_queued : BOOLEAN, resume_wake : BOOLEAN, outbox_state : [Heads -> {"NONE", "PENDING", "DELIVERED", "ACKED"}], outbox_accepted : [Heads -> BOOLEAN], outbox_epoch : [Heads -> 0..MaxOutboxEpoch], outbox_source_epoch : [Heads -> 0..MaxOutboxSourceEpoch], outbox_deliveries : [Heads -> 0..MaxOutboxDeliveries], sender_queue : Seq(Heads)]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [run_status |-> "RUNNING", resumed |-> FALSE, node_active |-> FALSE, pause_mode |-> "NONE", git_epoch |-> 0, generation |-> 0, git_pending |-> 0, git_delivery |-> 0, captured_git_epoch |-> 0, captured_git_generation |-> 0, git_published |-> 0, git_published_stale |-> FALSE, merge_epoch |-> 0, merge_source_epoch |-> 0, merge_active |-> FALSE, ticket_epoch |-> 0, ticket_source_epoch |-> 0, merge_applied_stale |-> FALSE, force_paused |-> FALSE, rework_state |-> "NONE", rework_count |-> 0, resume_queued |-> FALSE, resume_wake |-> FALSE, outbox_state |-> [k \in Heads |-> "NONE"], outbox_accepted |-> [k \in Heads |-> FALSE], outbox_epoch |-> [k \in Heads |-> 0], outbox_source_epoch |-> [k \in Heads |-> 0], outbox_deliveries |-> [k \in Heads |-> 0], sender_queue |-> <<>>]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

StartWork ==
  \/ /\ (state.run_status = "RUNNING")
     /\ ~(state.resumed)
     /\ ~(state.node_active)
     /\ state' = CanonicalizeState([state EXCEPT !.captured_git_epoch = ClampMaxCapturedGitEpoch(state.git_epoch), !.captured_git_generation = ClampMaxCapturedGitGeneration(state.generation), !.git_delivery = ClampMaxGitDelivery(1), !.git_pending = ClampMaxGitPending(1), !.git_published_stale = FALSE, !.node_active = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdvanceGitEpoch ==
  \/ /\ (state.git_epoch < 1)
     /\ ((state.git_pending # 0) \/ (state.git_delivery # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.git_epoch = ClampMaxGitEpoch((state.git_epoch + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdvanceGitGeneration ==
  \/ /\ (state.generation < 1)
     /\ ((state.git_pending # 0) \/ (state.git_delivery # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.generation = ClampMaxGeneration((state.generation + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PauseRun ==
  \/ \E req_mode \in Modes :
     /\ ((state.run_status = "RUNNING") \/ (((state.run_status = "PAUSING") /\ (req_mode = "IMMEDIATE"))))
     /\ ~(state.resumed)
     /\ state' = CanonicalizeState([state EXCEPT !.pause_mode = req_mode, !.run_status = "PAUSING"], probes, (reminders \cup {[name |-> "run-pause-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-pause-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ExpireGrace ==
  \/ /\ (state.run_status = "PAUSING")
     /\ (state.pause_mode = "GRACE")
     /\ state' = CanonicalizeState([state EXCEPT !.pause_mode = "IMMEDIATE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

NodeHandIn ==
  \/ /\ (state.run_status = "PAUSING")
     /\ state.node_active
     /\ state' = CanonicalizeState([state EXCEPT !.node_active = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

QueueResume ==
  \/ /\ (state.run_status = "PAUSING")
     /\ ~(state.resume_queued)
     /\ state' = CanonicalizeState([state EXCEPT !.resume_queued = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReconcilePause ==
  \/ \E req \in {r \in reminders : r.name = "run-pause-reconcile"} :
     /\ (state.run_status = "PAUSING")
     /\ ((state.pause_mode = "COOPERATIVE") \/ (state.pause_mode = "GRACE"))
     /\ (~(state.node_active) /\ ~(state.merge_active))
     /\ state' = CanonicalizeState([state EXCEPT !.git_pending = ClampMaxGitPending(0), !.pause_mode = "NONE", !.resume_wake = state.resume_queued, !.run_status = "PAUSED"], probes, (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ForceSettlePause ==
  \/ \E req \in {r \in reminders : r.name = "run-pause-reconcile"} :
     /\ (state.run_status = "PAUSING")
     /\ (state.pause_mode = "IMMEDIATE")
     /\ state' = CanonicalizeState([state EXCEPT !.force_paused = TRUE, !.git_pending = ClampMaxGitPending(0), !.merge_active = FALSE, !.merge_applied_stale = FALSE, !.node_active = FALSE, !.pause_mode = "NONE", !.resume_wake = state.resume_queued, !.run_status = "PAUSED"], probes, (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ConsumeResumeWake ==
  \/ \E req \in {r \in reminders : r.name = "run-resume-wake"} :
     /\ (state.run_status = "PAUSED")
     /\ state.resume_queued
     /\ state.resume_wake
     /\ state' = CanonicalizeState([state EXCEPT !.resume_queued = FALSE, !.resume_wake = FALSE, !.resumed = TRUE, !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PlanFreshGit ==
  \/ /\ state.resumed
     /\ (state.git_pending = 0)
     /\ (state.git_published # 2)
     /\ state' = CanonicalizeState([state EXCEPT !.captured_git_epoch = ClampMaxCapturedGitEpoch(state.git_epoch), !.captured_git_generation = ClampMaxCapturedGitGeneration(state.generation), !.git_pending = ClampMaxGitPending(2)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DeliverFreshGit ==
  \/ /\ (state.git_pending = 2)
     /\ (state.git_delivery = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(2)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnGitTaskResult ==
  \/ /\ (state.git_delivery # 0)
     /\ ((((state.run_status # "PAUSED") /\ (state.git_pending = state.git_delivery)) /\ (state.captured_git_epoch = state.git_epoch)) /\ (state.captured_git_generation = state.generation))
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(0), !.git_pending = ClampMaxGitPending(0), !.git_published = ClampMaxGitPublished(state.git_delivery), !.git_published_stale = (((((state.run_status = "PAUSED") \/ (state.git_pending # state.git_delivery)) \/ (state.captured_git_epoch # state.git_epoch)) \/ (state.captured_git_generation # state.generation)) \/ ((state.resumed /\ (state.git_delivery = 1))))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.git_delivery # 0)
     /\ ~(((((state.run_status # "PAUSED") /\ (state.git_pending = state.git_delivery)) /\ (state.captured_git_epoch = state.git_epoch)) /\ (state.captured_git_generation = state.generation)))
     /\ (state.git_pending = state.git_delivery)
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(0), !.git_pending = ClampMaxGitPending(0), !.git_published_stale = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.git_delivery # 0)
     /\ ~(((((state.run_status # "PAUSED") /\ (state.git_pending = state.git_delivery)) /\ (state.captured_git_epoch = state.git_epoch)) /\ (state.captured_git_generation = state.generation)))
     /\ ~((state.git_pending = state.git_delivery))
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(0), !.git_published_stale = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

StartMerge ==
  \/ /\ (state.run_status = "RUNNING")
     /\ ~(state.resumed)
     /\ ~(state.merge_active)
     /\ state' = CanonicalizeState([state EXCEPT !.force_paused = FALSE, !.merge_active = TRUE, !.merge_applied_stale = FALSE, !.ticket_epoch = ClampMaxTicketEpoch(state.merge_epoch), !.ticket_source_epoch = ClampMaxTicketSourceEpoch(state.merge_source_epoch)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

MergeFinish ==
  \/ \E req_head \in Heads :
     /\ state.merge_active
     /\ ((state.outbox_state[req_head] = "NONE") \/ (state.outbox_state[req_head] = "ACKED"))
     /\ Len(state.sender_queue) < MaxSenderQueue
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_accepted = [state.outbox_accepted EXCEPT ![req_head] = TRUE], !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries(0)], !.outbox_epoch = [state.outbox_epoch EXCEPT ![req_head] = ClampMaxOutboxEpoch(state.ticket_epoch)], !.outbox_source_epoch = [state.outbox_source_epoch EXCEPT ![req_head] = ClampMaxOutboxSourceEpoch(state.ticket_source_epoch)], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "PENDING"], !.sender_queue = Append(state.sender_queue, req_head)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ResetMergeHost ==
  \/ /\ (state.run_status = "RUNNING")
     /\ state.merge_active
     /\ ~(state.force_paused)
     /\ (state.merge_epoch < 1)
     /\ ((state.outbox_state["A"] = "PENDING") \/ (state.outbox_state["B"] = "PENDING"))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_active = FALSE, !.merge_applied_stale = FALSE, !.merge_epoch = ClampMaxMergeEpoch((state.merge_epoch + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Deliver ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ((req_head = "A") /\ (state.rework_state = "NONE"))
     /\ ((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_active = FALSE, !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"], !.rework_count = ClampMaxReworkCount((state.rework_count + 1)), !.rework_state = "A_PENDING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ((req_head = "A") /\ (state.rework_state = "NONE"))
     /\ ~(((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch)))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"], !.rework_count = ClampMaxReworkCount((state.rework_count + 1)), !.rework_state = "A_PENDING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ~(((req_head = "A") /\ (state.rework_state = "NONE")))
     /\ ((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_active = FALSE, !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ~(((req_head = "A") /\ (state.rework_state = "NONE")))
     /\ ~(((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch)))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ~(((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED")))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = FALSE, !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

LoseAck ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "DELIVERED")
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "PENDING"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Ack ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "DELIVERED")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "ACKED"], !.sender_queue = Tail(state.sender_queue)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DuplicateAck ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "ACKED")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdvanceMergeSource ==
  \/ /\ (state.rework_state = "A_PENDING")
     /\ (state.merge_source_epoch < 2)
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = FALSE, !.merge_source_epoch = ClampMaxMergeSourceEpoch((state.merge_source_epoch + 1)), !.rework_state = "A_ADVANCED"], probes, reminders)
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
  \/ StartWork
  \/ AdvanceGitEpoch
  \/ AdvanceGitGeneration
  \/ PauseRun
  \/ ExpireGrace
  \/ NodeHandIn
  \/ QueueResume
  \/ ReconcilePause
  \/ ForceSettlePause
  \/ ConsumeResumeWake
  \/ PlanFreshGit
  \/ DeliverFreshGit
  \/ OnGitTaskResult
  \/ StartMerge
  \/ MergeFinish
  \/ ResetMergeHost
  \/ Deliver
  \/ LoseAck
  \/ Ack
  \/ DuplicateAck
  \/ AdvanceMergeSource
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(ReconcilePause) /\ WF_vars(ForceSettlePause) /\ WF_vars(ConsumeResumeWake)

Inv_PauseGitMergeRejectsStaleCallbacks == (~(state.git_published_stale) /\ ~(state.merge_applied_stale))

Inv_PauseGitMergePreservesResumeWake == ((((state.run_status = "PAUSED") /\ state.resume_queued)) => (state.resume_wake))

Inv_PauseGitMergePreservesOutbox == ((((((state.outbox_accepted["A"]) => ((state.outbox_state["A"] # "NONE"))) /\ ((state.outbox_accepted["B"]) => ((state.outbox_state["B"] # "NONE")))) /\ (((state.outbox_accepted["A"] /\ (state.outbox_state["A"] # "ACKED"))) => ((\E i \in DOMAIN state.sender_queue : state.sender_queue[i] = "A")))) /\ (((state.outbox_accepted["B"] /\ (state.outbox_state["B"] # "ACKED"))) => ((\E i \in DOMAIN state.sender_queue : state.sender_queue[i] = "B")))) /\ (\A qIdx1 \in DOMAIN state.sender_queue : ((state.outbox_state[state.sender_queue[qIdx1]] # "ACKED"))))

Inv_PauseGitMergeReworkDedup == (((((state.rework_count <= 1) /\ (((state.rework_state = "NONE")) => ((state.rework_count = 0)))) /\ (((state.rework_state # "NONE")) => ((state.rework_count >= 1)))) /\ (((state.rework_state = "A_PENDING")) => ((state.merge_source_epoch = 0)))) /\ (((state.rework_state = "A_ADVANCED")) => ((state.merge_source_epoch = 1))))

Live_PauseGitMergeNoStrandedPausing == []((([]((((state.run_status = "PAUSING") /\ ~(state.node_active)) /\ ~(state.merge_active)))) => (<>((state.run_status # "PAUSING")))))

Live_PauseGitMergeConsumesResumeWake == (((state.run_status = "PAUSED") /\ state.resume_queued)) ~> (state.resumed)

====
