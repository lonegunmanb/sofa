---- MODULE OperatorRunGlobal ----
EXTENDS Naturals, Sequences, FiniteSets

Runs == {"r1", "r2"}

MaxOutbox == 3
MaxAppliedEpoch == 3
MaxCrashCount == 1
MaxEpoch == 2
MaxGlobalEpoch == 3
MaxOpIndexRev == 8
MaxQueuedResumeEpoch == 3

ClampMaxAppliedEpoch(v) == IF v <= MaxAppliedEpoch THEN v ELSE MaxAppliedEpoch
ClampMaxCrashCount(v) == IF v <= MaxCrashCount THEN v ELSE MaxCrashCount
ClampMaxGlobalEpoch(v) == IF v <= MaxGlobalEpoch THEN v ELSE MaxGlobalEpoch
ClampMaxOpIndexRev(v) == IF v <= MaxOpIndexRev THEN v ELSE MaxOpIndexRev
ClampMaxQueuedResumeEpoch(v) == IF v <= MaxQueuedResumeEpoch THEN v ELSE MaxQueuedResumeEpoch

MessageSet == {}

ReminderSet == [name : {"operator-reconcile"}, epoch : 0..MaxEpoch]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [global_mode : {"NONE", "PAUSED", "ESTOP"}, global_epoch : 0..MaxGlobalEpoch, pending_intent : [Runs -> {"NONE", "PAUSE", "ESTOP", "RESUME"}], op_index : [Runs -> {"NONE", "QUEUED", "RUNNING", "PAUSING", "PAUSED", "SUCCEEDED", "FAILED"}], op_index_rev : [Runs -> 0..MaxOpIndexRev], index_settled : [Runs -> BOOLEAN], run_status : [Runs -> {"QUEUED", "RUNNING", "PAUSING", "PAUSED", "SUCCEEDED", "FAILED"}], pause_source : [Runs -> {"NONE", "MANUAL", "GLOBAL", "ESTOP"}], applied_epoch : [Runs -> 0..MaxAppliedEpoch], queued_resume_epoch : [Runs -> 0..MaxQueuedResumeEpoch], manual_paused : [Runs -> BOOLEAN], manual_origin : [Runs -> BOOLEAN], terminal_outcome : [Runs -> {"NONE", "SUCCEEDED", "FAILED"}], op_to_run_cmd : [Runs -> {"NONE", "PAUSE1", "ESTOP1", "ESTOP2", "ESTOP3", "RESUME2"}], prior_cmd : [Runs -> {"NONE", "PAUSE1", "ESTOP1", "ESTOP2", "ESTOP3", "RESUME2"}], outbox_report : [Runs -> {"NONE", "RUNNING1", "PAUSING2_MANUAL", "PAUSING2_GLOBAL", "PAUSED3_MANUAL", "PAUSED3_GLOBAL", "PAUSED3_ESTOP", "SUCCEEDED3", "FAILED3", "RUNNING4", "PAUSING5_GLOBAL", "PAUSED5_ESTOP", "PAUSED6_GLOBAL", "PAUSED6_ESTOP", "RUNNING7", "PAUSED8_ESTOP"}], prior_outbox : [Runs -> {"NONE", "PAUSING2_MANUAL", "PAUSING2_GLOBAL", "PAUSING5_GLOBAL"}], crash_count : 0..MaxCrashCount, admission_violation : {"NONE", "LOCKED"}]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [global_mode |-> "NONE", global_epoch |-> 0, pending_intent |-> [k \in Runs |-> "NONE"], op_index |-> [k \in Runs |-> "NONE"], op_index_rev |-> [k \in Runs |-> 0], index_settled |-> [k \in Runs |-> FALSE], run_status |-> [k \in Runs |-> "QUEUED"], pause_source |-> [k \in Runs |-> "NONE"], applied_epoch |-> [k \in Runs |-> 0], queued_resume_epoch |-> [k \in Runs |-> 0], manual_paused |-> [k \in Runs |-> FALSE], manual_origin |-> [k \in Runs |-> FALSE], terminal_outcome |-> [k \in Runs |-> "NONE"], op_to_run_cmd |-> [k \in Runs |-> "NONE"], prior_cmd |-> [k \in Runs |-> "NONE"], outbox_report |-> [k \in Runs |-> "NONE"], prior_outbox |-> [k \in Runs |-> "NONE"], crash_count |-> 0, admission_violation |-> "NONE"]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

OperatorAdmitRun ==
  \/ \E req_run \in Runs :
     /\ (state.global_mode = "NONE")
     /\ (state.op_index[req_run] = "NONE")
     /\ (state.run_status[req_run] = "QUEUED")
     /\ (state.global_mode # "NONE")
     /\ state' = CanonicalizeState([state EXCEPT !.admission_violation = "LOCKED", !.op_index = [state.op_index EXCEPT ![req_run] = "QUEUED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_run \in Runs :
     /\ (state.global_mode = "NONE")
     /\ (state.op_index[req_run] = "NONE")
     /\ (state.run_status[req_run] = "QUEUED")
     /\ ~((state.global_mode # "NONE"))
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT ![req_run] = "QUEUED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RunStartDispatchR1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.global_mode = "NONE")
     /\ (state.op_index["r1"] = "QUEUED")
     /\ (state.run_status["r1"] = "QUEUED")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.index_settled = [state.index_settled EXCEPT !["r1"] = FALSE], !.manual_origin = [state.manual_origin EXCEPT !["r1"] = FALSE], !.manual_paused = [state.manual_paused EXCEPT !["r1"] = FALSE], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(0)], !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "NONE"], !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING1"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"], !.terminal_outcome = [state.terminal_outcome EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RunStartDispatchR2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.global_mode = "NONE")
     /\ (state.op_index["r2"] = "QUEUED")
     /\ (state.run_status["r2"] = "QUEUED")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.index_settled = [state.index_settled EXCEPT !["r2"] = FALSE], !.manual_origin = [state.manual_origin EXCEPT !["r2"] = FALSE], !.manual_paused = [state.manual_paused EXCEPT !["r2"] = FALSE], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(0)], !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "NONE"], !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "RUNNING1"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r2"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "RUNNING"], !.terminal_outcome = [state.terminal_outcome EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ManualPauseRun ==
  \/ \E req_run \in Runs :
     /\ (req_run = "r1")
     /\ (state.global_mode = "NONE")
     /\ (state.run_status[req_run] = "RUNNING")
     /\ (state.outbox_report[req_run] = "RUNNING1")
     /\ state' = CanonicalizeState([state EXCEPT !.manual_origin = [state.manual_origin EXCEPT ![req_run] = TRUE], !.manual_paused = [state.manual_paused EXCEPT ![req_run] = TRUE], !.outbox_report = [state.outbox_report EXCEPT ![req_run] = "PAUSING2_MANUAL"], !.pause_source = [state.pause_source EXCEPT ![req_run] = "MANUAL"], !.pending_intent = [state.pending_intent EXCEPT ![req_run] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT ![req_run] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT ![req_run] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT ![req_run] = "PAUSING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ManualResumeRun ==
  \/ \E req_run \in Runs :
     /\ (req_run = "r1")
     /\ (state.global_mode = "NONE")
     /\ state.manual_paused[req_run]
     /\ state.manual_origin[req_run]
     /\ (state.run_status[req_run] = "PAUSED")
     /\ state' = CanonicalizeState([state EXCEPT !.manual_origin = [state.manual_origin EXCEPT ![req_run] = FALSE], !.manual_paused = [state.manual_paused EXCEPT ![req_run] = FALSE], !.outbox_report = [state.outbox_report EXCEPT ![req_run] = "RUNNING4"], !.pause_source = [state.pause_source EXCEPT ![req_run] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT ![req_run] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT ![req_run] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT ![req_run] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

RunSettlePausedR1_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ (((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1)))
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.manual_origin = [state.manual_origin EXCEPT !["r1"] = FALSE], !.manual_paused = [state.manual_paused EXCEPT !["r1"] = FALSE], !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING7"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ (((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1)))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.manual_origin = [state.manual_origin EXCEPT !["r1"] = FALSE], !.manual_paused = [state.manual_paused EXCEPT !["r1"] = FALSE], !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING4"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1))))
     /\ state.manual_paused["r1"]
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_MANUAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "MANUAL"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1))))
     /\ ~(state.manual_paused["r1"])
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ (state.pause_source["r1"] = "ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED6_ESTOP"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1))))
     /\ ~(state.manual_paused["r1"])
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ ~((state.pause_source["r1"] = "ESTOP"))
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED6_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1))))
     /\ ~(state.manual_paused["r1"])
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ (state.pause_source["r1"] = "ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r1"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r1"] = (state.global_epoch + 1))))
     /\ ~(state.manual_paused["r1"])
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.pause_source["r1"] = "ESTOP"))
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR1 ==
  \/ RunSettlePausedR1_Branch0
  \/ RunSettlePausedR1_Branch1
  \/ RunSettlePausedR1_Branch2
  \/ RunSettlePausedR1_Branch3
  \/ RunSettlePausedR1_Branch4
  \/ RunSettlePausedR1_Branch5
  \/ RunSettlePausedR1_Branch6

RunSettlePausedR2_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r2"] = "PAUSING")
     /\ (((state.queued_resume_epoch["r2"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r2"] = (state.global_epoch + 1)))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.manual_origin = [state.manual_origin EXCEPT !["r2"] = FALSE], !.manual_paused = [state.manual_paused EXCEPT !["r2"] = FALSE], !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "RUNNING4"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR2_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r2"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r2"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r2"] = (state.global_epoch + 1))))
     /\ state.manual_paused["r2"]
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_MANUAL"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "MANUAL"], !.prior_outbox = [state.prior_outbox EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR2_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r2"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r2"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r2"] = (state.global_epoch + 1))))
     /\ ~(state.manual_paused["r2"])
     /\ (state.pause_source["r2"] = "ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_ESTOP"], !.prior_outbox = [state.prior_outbox EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR2_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.run_status["r2"] = "PAUSING")
     /\ ~((((state.queued_resume_epoch["r2"] # 0) /\ (state.global_mode = "NONE")) /\ (state.queued_resume_epoch["r2"] = (state.global_epoch + 1))))
     /\ ~(state.manual_paused["r2"])
     /\ ~((state.pause_source["r2"] = "ESTOP"))
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "GLOBAL"], !.prior_outbox = [state.prior_outbox EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

RunSettlePausedR2 ==
  \/ RunSettlePausedR2_Branch0
  \/ RunSettlePausedR2_Branch1
  \/ RunSettlePausedR2_Branch2
  \/ RunSettlePausedR2_Branch3

RunFinishTerminal ==
  \/ \E req_run \in Runs :
     /\ (req_run = "r1")
     /\ (state.run_status[req_run] = "RUNNING")
     /\ (state.outbox_report[req_run] = "RUNNING1")
     /\ (state.global_epoch = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT ![req_run] = ClampMaxAppliedEpoch(state.global_epoch)], !.manual_origin = [state.manual_origin EXCEPT ![req_run] = FALSE], !.manual_paused = [state.manual_paused EXCEPT ![req_run] = FALSE], !.outbox_report = [state.outbox_report EXCEPT ![req_run] = "SUCCEEDED3"], !.pause_source = [state.pause_source EXCEPT ![req_run] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT ![req_run] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT ![req_run] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT ![req_run] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT ![req_run] = "SUCCEEDED"], !.terminal_outcome = [state.terminal_outcome EXCEPT ![req_run] = "SUCCEEDED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_run \in Runs :
     /\ (req_run = "r1")
     /\ (state.run_status[req_run] = "RUNNING")
     /\ (state.outbox_report[req_run] = "RUNNING1")
     /\ ~((state.global_epoch = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT ![req_run] = ClampMaxAppliedEpoch(state.global_epoch)], !.manual_origin = [state.manual_origin EXCEPT ![req_run] = FALSE], !.manual_paused = [state.manual_paused EXCEPT ![req_run] = FALSE], !.outbox_report = [state.outbox_report EXCEPT ![req_run] = "FAILED3"], !.pause_source = [state.pause_source EXCEPT ![req_run] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT ![req_run] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT ![req_run] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT ![req_run] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT ![req_run] = "FAILED"], !.terminal_outcome = [state.terminal_outcome EXCEPT ![req_run] = "FAILED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GlobalPause ==
  \/ /\ (state.global_mode = "NONE")
     /\ (state.global_epoch < 2)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "PAUSED", !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode = "NONE")
     /\ (state.global_epoch < 2)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "PAUSED", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "PAUSE1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "PAUSE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode = "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "PAUSED", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "PAUSE1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "PAUSE"] EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode = "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "PAUSED", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "PAUSE1"] EXCEPT !["r2"] = "PAUSE1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "PAUSE"] EXCEPT !["r2"] = "PAUSE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GlobalEStop ==
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "ESTOP1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "ESTOP"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "ESTOP2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "ESTOP"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "ESTOP3"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "ESTOP"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP1"] EXCEPT !["r2"] = "ESTOP1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP1"] EXCEPT !["r2"] = "ESTOP2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP1"] EXCEPT !["r2"] = "ESTOP3"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP2"] EXCEPT !["r2"] = "ESTOP1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP2"] EXCEPT !["r2"] = "ESTOP2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP2"] EXCEPT !["r2"] = "ESTOP3"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP3"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP3"] EXCEPT !["r2"] = "ESTOP1"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ (ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP3"] EXCEPT !["r2"] = "ESTOP2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "ESTOP")
     /\ (state.global_epoch < 3)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 1))
     /\ ~((ClampMaxGlobalEpoch((state.global_epoch + 1)) = 2))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "ESTOP", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP3"] EXCEPT !["r2"] = "ESTOP3"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "ESTOP"] EXCEPT !["r2"] = "ESTOP"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GlobalResume ==
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ((state.run_status["r2"] = "PAUSED") \/ (state.run_status["r2"] = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "RESUME2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "RESUME"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~(((state.run_status["r2"] = "PAUSED") \/ (state.run_status["r2"] = "PAUSING")))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ((state.run_status["r1"] = "PAUSED") \/ (state.run_status["r1"] = "PAUSING"))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "RESUME2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "RESUME"] EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ((state.run_status["r1"] = "PAUSED") \/ (state.run_status["r1"] = "PAUSING"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ((state.run_status["r2"] = "PAUSED") \/ (state.run_status["r2"] = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "RESUME2"] EXCEPT !["r2"] = "RESUME2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "RESUME"] EXCEPT !["r2"] = "RESUME"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ((state.run_status["r1"] = "PAUSED") \/ (state.run_status["r1"] = "PAUSING"))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~(((state.run_status["r2"] = "PAUSED") \/ (state.run_status["r2"] = "PAUSING")))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "RESUME2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "RESUME"] EXCEPT !["r2"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~(((state.run_status["r1"] = "PAUSED") \/ (state.run_status["r1"] = "PAUSING")))
     /\ ((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~(((state.run_status["r1"] = "PAUSED") \/ (state.run_status["r1"] = "PAUSING")))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ((state.run_status["r2"] = "PAUSED") \/ (state.run_status["r2"] = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "RESUME2"], !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "RESUME"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_mode # "NONE")
     /\ (state.global_epoch < 2)
     /\ ~(((((((state.run_status["r1"] = "SUCCEEDED") \/ (state.run_status["r1"] = "FAILED")) \/ (state.run_status["r1"] = "QUEUED")) \/ state.manual_paused["r1"]) \/ state.manual_origin["r1"]) \/ (state.pause_source["r1"] = "MANUAL")))
     /\ ~(((state.run_status["r1"] = "PAUSED") \/ (state.run_status["r1"] = "PAUSING")))
     /\ ~(((((((state.run_status["r2"] = "SUCCEEDED") \/ (state.run_status["r2"] = "FAILED")) \/ (state.run_status["r2"] = "QUEUED")) \/ state.manual_paused["r2"]) \/ state.manual_origin["r2"]) \/ (state.pause_source["r2"] = "MANUAL")))
     /\ ~(((state.run_status["r2"] = "PAUSED") \/ (state.run_status["r2"] = "PAUSING")))
     /\ state' = CanonicalizeState([state EXCEPT !.global_epoch = ClampMaxGlobalEpoch((state.global_epoch + 1)), !.global_mode = "NONE", !.pending_intent = [[state.pending_intent EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DeliverOpToRunCmdR1_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ (((state.outbox_report["r1"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")) \/ (state.outbox_report["r1"] = "PAUSED3_MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING4"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")) \/ (state.outbox_report["r1"] = "PAUSED3_MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING7"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch((state.global_epoch + 1))]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r1"] = "RESUME2")
     /\ ~((~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ (state.outbox_report["r1"] = "RUNNING4")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED5_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ (state.outbox_report["r1"] = "RUNNING7")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED8_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "RUNNING7"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED6_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch9 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch10 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch11 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~(((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")))
     /\ (state.outbox_report["r1"] = "PAUSED5_ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED5_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch12 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~(((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ (state.outbox_report["r1"] = "PAUSED8_ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED8_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch13 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~(((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~((state.outbox_report["r1"] = "PAUSED8_ESTOP"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED6_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch14 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch15 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3"))
     /\ ~((~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch16 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ (state.outbox_report["r1"] = "RUNNING4")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSING5_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch17 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSING2_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch18 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch19 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch20 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch21 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r1"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r1"] = "ESTOP1") \/ (state.op_to_run_cmd["r1"] = "ESTOP2")) \/ (state.op_to_run_cmd["r1"] = "ESTOP3")))
     /\ ~((~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1_Branch22 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r1"] # "NONE")
     /\ ~((((((((((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME")))))
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR1 ==
  \/ DeliverOpToRunCmdR1_Branch0
  \/ DeliverOpToRunCmdR1_Branch1
  \/ DeliverOpToRunCmdR1_Branch2
  \/ DeliverOpToRunCmdR1_Branch3
  \/ DeliverOpToRunCmdR1_Branch4
  \/ DeliverOpToRunCmdR1_Branch5
  \/ DeliverOpToRunCmdR1_Branch6
  \/ DeliverOpToRunCmdR1_Branch7
  \/ DeliverOpToRunCmdR1_Branch8
  \/ DeliverOpToRunCmdR1_Branch9
  \/ DeliverOpToRunCmdR1_Branch10
  \/ DeliverOpToRunCmdR1_Branch11
  \/ DeliverOpToRunCmdR1_Branch12
  \/ DeliverOpToRunCmdR1_Branch13
  \/ DeliverOpToRunCmdR1_Branch14
  \/ DeliverOpToRunCmdR1_Branch15
  \/ DeliverOpToRunCmdR1_Branch16
  \/ DeliverOpToRunCmdR1_Branch17
  \/ DeliverOpToRunCmdR1_Branch18
  \/ DeliverOpToRunCmdR1_Branch19
  \/ DeliverOpToRunCmdR1_Branch20
  \/ DeliverOpToRunCmdR1_Branch21
  \/ DeliverOpToRunCmdR1_Branch22

DeliverOpToRunCmdR2_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r2"] = "RESUME2")
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ (state.run_status["r2"] = "PAUSED")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "RUNNING4"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r2"] = "RESUME2")
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "PAUSED"))
     /\ (state.run_status["r2"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch((state.global_epoch + 1))]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r2"] = "RESUME2")
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "PAUSED"))
     /\ ~((state.run_status["r2"] = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ (state.op_to_run_cmd["r2"] = "RESUME2")
     /\ ~((~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ (state.run_status["r2"] = "RUNNING")
     /\ (state.outbox_report["r2"] = "RUNNING4")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED5_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ (state.run_status["r2"] = "RUNNING")
     /\ ~((state.outbox_report["r2"] = "RUNNING4"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ (state.run_status["r2"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ ~((state.run_status["r2"] = "PAUSING"))
     /\ (state.run_status["r2"] = "PAUSED")
     /\ (state.outbox_report["r2"] = "PAUSED5_ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED5_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ ~((state.run_status["r2"] = "PAUSING"))
     /\ (state.run_status["r2"] = "PAUSED")
     /\ ~((state.outbox_report["r2"] = "PAUSED5_ESTOP"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch9 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ ~((state.run_status["r2"] = "PAUSING"))
     /\ ~((state.run_status["r2"] = "PAUSED"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch10 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ (((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3"))
     /\ ~((~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch11 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3")))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ (state.run_status["r2"] = "RUNNING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSING2_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r2"] = "PAUSING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch12 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3")))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ (state.run_status["r2"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pause_source = [state.pause_source EXCEPT !["r2"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r2"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch13 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3")))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ ~((state.run_status["r2"] = "PAUSING"))
     /\ (state.run_status["r2"] = "PAUSED")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r2"] = "PAUSED3_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r2"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch14 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3")))
     /\ (~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL"))
     /\ ~((state.run_status["r2"] = "RUNNING"))
     /\ ~((state.run_status["r2"] = "PAUSING"))
     /\ ~((state.run_status["r2"] = "PAUSED"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch15 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ (((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME"))))
     /\ ~((state.op_to_run_cmd["r2"] = "RESUME2"))
     /\ ~((((state.op_to_run_cmd["r2"] = "ESTOP1") \/ (state.op_to_run_cmd["r2"] = "ESTOP2")) \/ (state.op_to_run_cmd["r2"] = "ESTOP3")))
     /\ ~((~(state.manual_paused["r2"]) /\ (state.pause_source["r2"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r2"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2_Branch16 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.op_to_run_cmd["r2"] # "NONE")
     /\ ~((((((((((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "PAUSE"))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "ESTOP")))) \/ (((((state.op_to_run_cmd["r2"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r2"])) /\ (state.pending_intent["r2"] = "RESUME")))))
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DeliverOpToRunCmdR2 ==
  \/ DeliverOpToRunCmdR2_Branch0
  \/ DeliverOpToRunCmdR2_Branch1
  \/ DeliverOpToRunCmdR2_Branch2
  \/ DeliverOpToRunCmdR2_Branch3
  \/ DeliverOpToRunCmdR2_Branch4
  \/ DeliverOpToRunCmdR2_Branch5
  \/ DeliverOpToRunCmdR2_Branch6
  \/ DeliverOpToRunCmdR2_Branch7
  \/ DeliverOpToRunCmdR2_Branch8
  \/ DeliverOpToRunCmdR2_Branch9
  \/ DeliverOpToRunCmdR2_Branch10
  \/ DeliverOpToRunCmdR2_Branch11
  \/ DeliverOpToRunCmdR2_Branch12
  \/ DeliverOpToRunCmdR2_Branch13
  \/ DeliverOpToRunCmdR2_Branch14
  \/ DeliverOpToRunCmdR2_Branch15
  \/ DeliverOpToRunCmdR2_Branch16

ReplayPriorCmdR1_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.prior_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ (((state.outbox_report["r1"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")) \/ (state.outbox_report["r1"] = "PAUSED3_MANUAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING4"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.prior_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")) \/ (state.outbox_report["r1"] = "PAUSED3_MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "RUNNING7"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "NONE"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.prior_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch((state.global_epoch + 1))]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.prior_cmd["r1"] = "RESUME2")
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ (state.prior_cmd["r1"] = "RESUME2")
     /\ ~((~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ (state.outbox_report["r1"] = "RUNNING4")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED5_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ (state.outbox_report["r1"] = "RUNNING7")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED8_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "RUNNING7"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED6_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch9 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = state.outbox_report["r1"]], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSED"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch10 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch11 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~(((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")))
     /\ (state.outbox_report["r1"] = "PAUSED5_ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED5_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch12 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~(((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ (state.outbox_report["r1"] = "PAUSED8_ESTOP")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED8_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch13 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ ~(((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~((state.outbox_report["r1"] = "PAUSED8_ESTOP"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED6_ESTOP"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "ESTOP"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch14 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch15 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ (((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3"))
     /\ ~((~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch16 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ ~((((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ (state.outbox_report["r1"] = "RUNNING4")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSING5_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch17 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ ~((((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ (state.run_status["r1"] = "RUNNING")
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSING2_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)], !.run_status = [state.run_status EXCEPT !["r1"] = "PAUSING"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch18 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ ~((((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ (state.run_status["r1"] = "PAUSING")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.queued_resume_epoch = [state.queued_resume_epoch EXCEPT !["r1"] = ClampMaxQueuedResumeEpoch(0)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch19 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ ~((((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ (state.run_status["r1"] = "PAUSED")
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.outbox_report = [state.outbox_report EXCEPT !["r1"] = "PAUSED3_GLOBAL"], !.pause_source = [state.pause_source EXCEPT !["r1"] = "GLOBAL"], !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch20 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ ~((((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3")))
     /\ (~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL"))
     /\ ~((state.run_status["r1"] = "RUNNING"))
     /\ ~((state.run_status["r1"] = "PAUSING"))
     /\ ~((state.run_status["r1"] = "PAUSED"))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch21 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ (((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME"))))
     /\ ~((state.prior_cmd["r1"] = "RESUME2"))
     /\ ~((((state.prior_cmd["r1"] = "ESTOP1") \/ (state.prior_cmd["r1"] = "ESTOP2")) \/ (state.prior_cmd["r1"] = "ESTOP3")))
     /\ ~((~(state.manual_paused["r1"]) /\ (state.pause_source["r1"] # "MANUAL")))
     /\ state' = CanonicalizeState([state EXCEPT !.applied_epoch = [state.applied_epoch EXCEPT !["r1"] = ClampMaxAppliedEpoch(state.global_epoch)], !.crash_count = ClampMaxCrashCount(0), !.pending_intent = [state.pending_intent EXCEPT !["r1"] = "NONE"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1_Branch22 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_cmd["r1"] # "NONE")
     /\ ~((((((((((state.prior_cmd["r1"] = "PAUSE1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "PAUSE"))) \/ (((((state.prior_cmd["r1"] = "ESTOP1") /\ (state.global_epoch = 1)) /\ (1 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "ESTOP3") /\ (state.global_epoch = 3)) /\ (3 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "ESTOP")))) \/ (((((state.prior_cmd["r1"] = "RESUME2") /\ (state.global_epoch = 2)) /\ (2 > state.applied_epoch["r1"])) /\ (state.pending_intent["r1"] = "RESUME")))))
     /\ state' = CanonicalizeState([state EXCEPT !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReplayPriorCmdR1 ==
  \/ ReplayPriorCmdR1_Branch0
  \/ ReplayPriorCmdR1_Branch1
  \/ ReplayPriorCmdR1_Branch2
  \/ ReplayPriorCmdR1_Branch3
  \/ ReplayPriorCmdR1_Branch4
  \/ ReplayPriorCmdR1_Branch5
  \/ ReplayPriorCmdR1_Branch6
  \/ ReplayPriorCmdR1_Branch7
  \/ ReplayPriorCmdR1_Branch8
  \/ ReplayPriorCmdR1_Branch9
  \/ ReplayPriorCmdR1_Branch10
  \/ ReplayPriorCmdR1_Branch11
  \/ ReplayPriorCmdR1_Branch12
  \/ ReplayPriorCmdR1_Branch13
  \/ ReplayPriorCmdR1_Branch14
  \/ ReplayPriorCmdR1_Branch15
  \/ ReplayPriorCmdR1_Branch16
  \/ ReplayPriorCmdR1_Branch17
  \/ ReplayPriorCmdR1_Branch18
  \/ ReplayPriorCmdR1_Branch19
  \/ ReplayPriorCmdR1_Branch20
  \/ ReplayPriorCmdR1_Branch21
  \/ ReplayPriorCmdR1_Branch22

DrainRunToOpOutboxR1_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ (state.outbox_report["r1"] = "RUNNING1")
     /\ (1 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "RUNNING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(1)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ (state.outbox_report["r1"] = "RUNNING1")
     /\ ~((1 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL"))
     /\ (2 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(2)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL"))
     /\ ~((2 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ (((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP"))
     /\ (3 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE], !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(3)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ (((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP"))
     /\ ~((3 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ (state.outbox_report["r1"] = "SUCCEEDED3")
     /\ (3 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "SUCCEEDED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(3)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ (state.outbox_report["r1"] = "SUCCEEDED3")
     /\ ~((3 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ (state.outbox_report["r1"] = "FAILED3")
     /\ (3 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "FAILED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(3)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch9 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ (state.outbox_report["r1"] = "FAILED3")
     /\ ~((3 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch10 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ (state.outbox_report["r1"] = "RUNNING4")
     /\ (4 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "RUNNING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(4)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch11 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ (state.outbox_report["r1"] = "RUNNING4")
     /\ ~((4 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch12 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ (5 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(5)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch13 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ (state.outbox_report["r1"] = "PAUSING5_GLOBAL")
     /\ ~((5 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch14 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ (state.outbox_report["r1"] = "PAUSED5_ESTOP")
     /\ (5 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE], !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(5)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch15 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ (state.outbox_report["r1"] = "PAUSED5_ESTOP")
     /\ ~((5 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch16 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP"))
     /\ (6 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE], !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(6)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch17 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP"))
     /\ ~((6 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch18 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~(((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP")))
     /\ (state.outbox_report["r1"] = "RUNNING7")
     /\ (7 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "RUNNING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(7)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch19 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~(((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP")))
     /\ (state.outbox_report["r1"] = "RUNNING7")
     /\ ~((7 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch20 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~(((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "RUNNING7"))
     /\ (state.outbox_report["r1"] = "PAUSED8_ESTOP")
     /\ (8 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE], !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(8)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch21 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~(((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "RUNNING7"))
     /\ (state.outbox_report["r1"] = "PAUSED8_ESTOP")
     /\ ~((8 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r1"] = TRUE]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1_Branch22 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r1"] # "NONE")
     /\ ~((state.outbox_report["r1"] = "RUNNING1"))
     /\ ~(((state.outbox_report["r1"] = "PAUSING2_MANUAL") \/ (state.outbox_report["r1"] = "PAUSING2_GLOBAL")))
     /\ ~((((state.outbox_report["r1"] = "PAUSED3_MANUAL") \/ (state.outbox_report["r1"] = "PAUSED3_GLOBAL")) \/ (state.outbox_report["r1"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r1"] = "FAILED3"))
     /\ ~((state.outbox_report["r1"] = "RUNNING4"))
     /\ ~((state.outbox_report["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((state.outbox_report["r1"] = "PAUSED5_ESTOP"))
     /\ ~(((state.outbox_report["r1"] = "PAUSED6_GLOBAL") \/ (state.outbox_report["r1"] = "PAUSED6_ESTOP")))
     /\ ~((state.outbox_report["r1"] = "RUNNING7"))
     /\ ~((state.outbox_report["r1"] = "PAUSED8_ESTOP"))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR1 ==
  \/ DrainRunToOpOutboxR1_Branch0
  \/ DrainRunToOpOutboxR1_Branch1
  \/ DrainRunToOpOutboxR1_Branch2
  \/ DrainRunToOpOutboxR1_Branch3
  \/ DrainRunToOpOutboxR1_Branch4
  \/ DrainRunToOpOutboxR1_Branch5
  \/ DrainRunToOpOutboxR1_Branch6
  \/ DrainRunToOpOutboxR1_Branch7
  \/ DrainRunToOpOutboxR1_Branch8
  \/ DrainRunToOpOutboxR1_Branch9
  \/ DrainRunToOpOutboxR1_Branch10
  \/ DrainRunToOpOutboxR1_Branch11
  \/ DrainRunToOpOutboxR1_Branch12
  \/ DrainRunToOpOutboxR1_Branch13
  \/ DrainRunToOpOutboxR1_Branch14
  \/ DrainRunToOpOutboxR1_Branch15
  \/ DrainRunToOpOutboxR1_Branch16
  \/ DrainRunToOpOutboxR1_Branch17
  \/ DrainRunToOpOutboxR1_Branch18
  \/ DrainRunToOpOutboxR1_Branch19
  \/ DrainRunToOpOutboxR1_Branch20
  \/ DrainRunToOpOutboxR1_Branch21
  \/ DrainRunToOpOutboxR1_Branch22

DrainPriorOutboxR1_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_outbox["r1"] # "NONE")
     /\ (state.prior_outbox["r1"] = "PAUSING5_GLOBAL")
     /\ (5 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(5)], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainPriorOutboxR1_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_outbox["r1"] # "NONE")
     /\ (state.prior_outbox["r1"] = "PAUSING5_GLOBAL")
     /\ ~((5 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState([state EXCEPT !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainPriorOutboxR1_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_outbox["r1"] # "NONE")
     /\ ~((state.prior_outbox["r1"] = "PAUSING5_GLOBAL"))
     /\ (2 > state.op_index_rev["r1"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r1"] = "PAUSING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r1"] = ClampMaxOpIndexRev(2)], !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainPriorOutboxR1_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.prior_outbox["r1"] # "NONE")
     /\ ~((state.prior_outbox["r1"] = "PAUSING5_GLOBAL"))
     /\ ~((2 > state.op_index_rev["r1"]))
     /\ state' = CanonicalizeState([state EXCEPT !.prior_outbox = [state.prior_outbox EXCEPT !["r1"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainPriorOutboxR1 ==
  \/ DrainPriorOutboxR1_Branch0
  \/ DrainPriorOutboxR1_Branch1
  \/ DrainPriorOutboxR1_Branch2
  \/ DrainPriorOutboxR1_Branch3

DrainRunToOpOutboxR2_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ (state.outbox_report["r2"] = "RUNNING1")
     /\ (1 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r2"] = "RUNNING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(1)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ (state.outbox_report["r2"] = "RUNNING1")
     /\ ~((1 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ (state.outbox_report["r2"] = "PAUSING2_GLOBAL")
     /\ (2 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r2"] = "PAUSING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(2)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ (state.outbox_report["r2"] = "PAUSING2_GLOBAL")
     /\ ~((2 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP"))
     /\ (3 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r2"] = TRUE], !.op_index = [state.op_index EXCEPT !["r2"] = "PAUSED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(3)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP"))
     /\ ~((3 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r2"] = TRUE]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ (state.outbox_report["r2"] = "SUCCEEDED3")
     /\ (3 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r2"] = "SUCCEEDED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(3)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ (state.outbox_report["r2"] = "SUCCEEDED3")
     /\ ~((3 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ (state.outbox_report["r2"] = "FAILED3")
     /\ (3 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r2"] = "FAILED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(3)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch9 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ (state.outbox_report["r2"] = "FAILED3")
     /\ ~((3 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch10 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r2"] = "FAILED3"))
     /\ (state.outbox_report["r2"] = "RUNNING4")
     /\ (4 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.op_index = [state.op_index EXCEPT !["r2"] = "RUNNING"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(4)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch11 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r2"] = "FAILED3"))
     /\ (state.outbox_report["r2"] = "RUNNING4")
     /\ ~((4 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch12 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r2"] = "FAILED3"))
     /\ ~((state.outbox_report["r2"] = "RUNNING4"))
     /\ (state.outbox_report["r2"] = "PAUSED5_ESTOP")
     /\ (5 > state.op_index_rev["r2"])
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r2"] = TRUE], !.op_index = [state.op_index EXCEPT !["r2"] = "PAUSED"], !.op_index_rev = [state.op_index_rev EXCEPT !["r2"] = ClampMaxOpIndexRev(5)]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch13 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r2"] = "FAILED3"))
     /\ ~((state.outbox_report["r2"] = "RUNNING4"))
     /\ (state.outbox_report["r2"] = "PAUSED5_ESTOP")
     /\ ~((5 > state.op_index_rev["r2"]))
     /\ state' = CanonicalizeState([state EXCEPT !.index_settled = [state.index_settled EXCEPT !["r2"] = TRUE]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2_Branch14 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.outbox_report["r2"] # "NONE")
     /\ ~((state.outbox_report["r2"] = "RUNNING1"))
     /\ ~((state.outbox_report["r2"] = "PAUSING2_GLOBAL"))
     /\ ~(((state.outbox_report["r2"] = "PAUSED3_GLOBAL") \/ (state.outbox_report["r2"] = "PAUSED3_ESTOP")))
     /\ ~((state.outbox_report["r2"] = "SUCCEEDED3"))
     /\ ~((state.outbox_report["r2"] = "FAILED3"))
     /\ ~((state.outbox_report["r2"] = "RUNNING4"))
     /\ ~((state.outbox_report["r2"] = "PAUSED5_ESTOP"))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

DrainRunToOpOutboxR2 ==
  \/ DrainRunToOpOutboxR2_Branch0
  \/ DrainRunToOpOutboxR2_Branch1
  \/ DrainRunToOpOutboxR2_Branch2
  \/ DrainRunToOpOutboxR2_Branch3
  \/ DrainRunToOpOutboxR2_Branch4
  \/ DrainRunToOpOutboxR2_Branch5
  \/ DrainRunToOpOutboxR2_Branch6
  \/ DrainRunToOpOutboxR2_Branch7
  \/ DrainRunToOpOutboxR2_Branch8
  \/ DrainRunToOpOutboxR2_Branch9
  \/ DrainRunToOpOutboxR2_Branch10
  \/ DrainRunToOpOutboxR2_Branch11
  \/ DrainRunToOpOutboxR2_Branch12
  \/ DrainRunToOpOutboxR2_Branch13
  \/ DrainRunToOpOutboxR2_Branch14

CrashRestart ==
  \/ /\ (state.crash_count < 1)
     /\ state' = CanonicalizeState([state EXCEPT !.crash_count = ClampMaxCrashCount((state.crash_count + 1)), !.op_to_run_cmd = [[state.op_to_run_cmd EXCEPT !["r1"] = "NONE"] EXCEPT !["r2"] = "NONE"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReconcileRedriveR1_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r1"] # "NONE")
     /\ (~(state.manual_paused["r1"]) /\ ~(state.manual_origin["r1"]))
     /\ ((state.run_status["r1"] # "SUCCEEDED") /\ (state.run_status["r1"] # "FAILED"))
     /\ (((((state.pending_intent["r1"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r1"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r1"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r1"] = "NONE") \/ (((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (2 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (3 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "RESUME2") /\ (2 <= state.applied_epoch["r1"]))))
     /\ (state.pending_intent["r1"] = "PAUSE")
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "PAUSE1"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR1_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r1"] # "NONE")
     /\ (~(state.manual_paused["r1"]) /\ ~(state.manual_origin["r1"]))
     /\ ((state.run_status["r1"] # "SUCCEEDED") /\ (state.run_status["r1"] # "FAILED"))
     /\ (((((state.pending_intent["r1"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r1"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r1"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r1"] = "NONE") \/ (((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (2 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (3 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "RESUME2") /\ (2 <= state.applied_epoch["r1"]))))
     /\ ~((state.pending_intent["r1"] = "PAUSE"))
     /\ (state.pending_intent["r1"] = "RESUME")
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "RESUME2"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR1_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r1"] # "NONE")
     /\ (~(state.manual_paused["r1"]) /\ ~(state.manual_origin["r1"]))
     /\ ((state.run_status["r1"] # "SUCCEEDED") /\ (state.run_status["r1"] # "FAILED"))
     /\ (((((state.pending_intent["r1"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r1"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r1"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r1"] = "NONE") \/ (((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (2 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (3 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "RESUME2") /\ (2 <= state.applied_epoch["r1"]))))
     /\ ~((state.pending_intent["r1"] = "PAUSE"))
     /\ ~((state.pending_intent["r1"] = "RESUME"))
     /\ (state.global_epoch = 1)
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP1"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR1_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r1"] # "NONE")
     /\ (~(state.manual_paused["r1"]) /\ ~(state.manual_origin["r1"]))
     /\ ((state.run_status["r1"] # "SUCCEEDED") /\ (state.run_status["r1"] # "FAILED"))
     /\ (((((state.pending_intent["r1"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r1"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r1"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r1"] = "NONE") \/ (((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (2 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (3 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "RESUME2") /\ (2 <= state.applied_epoch["r1"]))))
     /\ ~((state.pending_intent["r1"] = "PAUSE"))
     /\ ~((state.pending_intent["r1"] = "RESUME"))
     /\ ~((state.global_epoch = 1))
     /\ (state.global_epoch = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP2"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR1_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r1"] # "NONE")
     /\ (~(state.manual_paused["r1"]) /\ ~(state.manual_origin["r1"]))
     /\ ((state.run_status["r1"] # "SUCCEEDED") /\ (state.run_status["r1"] # "FAILED"))
     /\ (((((state.pending_intent["r1"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r1"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r1"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r1"] = "NONE") \/ (((state.op_to_run_cmd["r1"] = "PAUSE1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP1") /\ (1 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP2") /\ (2 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "ESTOP3") /\ (3 <= state.applied_epoch["r1"])))) \/ (((state.op_to_run_cmd["r1"] = "RESUME2") /\ (2 <= state.applied_epoch["r1"]))))
     /\ ~((state.pending_intent["r1"] = "PAUSE"))
     /\ ~((state.pending_intent["r1"] = "RESUME"))
     /\ ~((state.global_epoch = 1))
     /\ ~((state.global_epoch = 2))
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r1"] = "ESTOP3"], !.prior_cmd = [state.prior_cmd EXCEPT !["r1"] = state.op_to_run_cmd["r1"]]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR1 ==
  \/ ReconcileRedriveR1_Branch0
  \/ ReconcileRedriveR1_Branch1
  \/ ReconcileRedriveR1_Branch2
  \/ ReconcileRedriveR1_Branch3
  \/ ReconcileRedriveR1_Branch4

ReconcileRedriveR2_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r2"] # "NONE")
     /\ (~(state.manual_paused["r2"]) /\ ~(state.manual_origin["r2"]))
     /\ ((state.run_status["r2"] # "SUCCEEDED") /\ (state.run_status["r2"] # "FAILED"))
     /\ (((((state.pending_intent["r2"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r2"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r2"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r2"] = "NONE") \/ (((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (2 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (3 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "RESUME2") /\ (2 <= state.applied_epoch["r2"]))))
     /\ (state.pending_intent["r2"] = "PAUSE")
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "PAUSE1"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR2_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r2"] # "NONE")
     /\ (~(state.manual_paused["r2"]) /\ ~(state.manual_origin["r2"]))
     /\ ((state.run_status["r2"] # "SUCCEEDED") /\ (state.run_status["r2"] # "FAILED"))
     /\ (((((state.pending_intent["r2"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r2"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r2"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r2"] = "NONE") \/ (((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (2 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (3 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "RESUME2") /\ (2 <= state.applied_epoch["r2"]))))
     /\ ~((state.pending_intent["r2"] = "PAUSE"))
     /\ (state.pending_intent["r2"] = "RESUME")
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "RESUME2"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR2_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r2"] # "NONE")
     /\ (~(state.manual_paused["r2"]) /\ ~(state.manual_origin["r2"]))
     /\ ((state.run_status["r2"] # "SUCCEEDED") /\ (state.run_status["r2"] # "FAILED"))
     /\ (((((state.pending_intent["r2"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r2"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r2"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r2"] = "NONE") \/ (((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (2 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (3 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "RESUME2") /\ (2 <= state.applied_epoch["r2"]))))
     /\ ~((state.pending_intent["r2"] = "PAUSE"))
     /\ ~((state.pending_intent["r2"] = "RESUME"))
     /\ (state.global_epoch = 1)
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "ESTOP1"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR2_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r2"] # "NONE")
     /\ (~(state.manual_paused["r2"]) /\ ~(state.manual_origin["r2"]))
     /\ ((state.run_status["r2"] # "SUCCEEDED") /\ (state.run_status["r2"] # "FAILED"))
     /\ (((((state.pending_intent["r2"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r2"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r2"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r2"] = "NONE") \/ (((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (2 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (3 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "RESUME2") /\ (2 <= state.applied_epoch["r2"]))))
     /\ ~((state.pending_intent["r2"] = "PAUSE"))
     /\ ~((state.pending_intent["r2"] = "RESUME"))
     /\ ~((state.global_epoch = 1))
     /\ (state.global_epoch = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "ESTOP2"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR2_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "operator-reconcile"} :
     /\ (state.pending_intent["r2"] # "NONE")
     /\ (~(state.manual_paused["r2"]) /\ ~(state.manual_origin["r2"]))
     /\ ((state.run_status["r2"] # "SUCCEEDED") /\ (state.run_status["r2"] # "FAILED"))
     /\ (((((state.pending_intent["r2"] = "PAUSE") /\ (state.global_epoch = 1))) \/ (((state.pending_intent["r2"] = "RESUME") /\ (state.global_epoch = 2)))) \/ ((((state.pending_intent["r2"] = "ESTOP") /\ (state.global_epoch >= 1)) /\ (state.global_epoch <= 3))))
     /\ ((((((state.op_to_run_cmd["r2"] = "NONE") \/ (((state.op_to_run_cmd["r2"] = "PAUSE1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP1") /\ (1 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP2") /\ (2 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "ESTOP3") /\ (3 <= state.applied_epoch["r2"])))) \/ (((state.op_to_run_cmd["r2"] = "RESUME2") /\ (2 <= state.applied_epoch["r2"]))))
     /\ ~((state.pending_intent["r2"] = "PAUSE"))
     /\ ~((state.pending_intent["r2"] = "RESUME"))
     /\ ~((state.global_epoch = 1))
     /\ ~((state.global_epoch = 2))
     /\ state' = CanonicalizeState([state EXCEPT !.op_to_run_cmd = [state.op_to_run_cmd EXCEPT !["r2"] = "ESTOP3"]], probes, (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "operator-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

ReconcileRedriveR2 ==
  \/ ReconcileRedriveR2_Branch0
  \/ ReconcileRedriveR2_Branch1
  \/ ReconcileRedriveR2_Branch2
  \/ ReconcileRedriveR2_Branch3
  \/ ReconcileRedriveR2_Branch4

Stutter ==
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
  \/ OperatorAdmitRun
  \/ RunStartDispatchR1
  \/ RunStartDispatchR2
  \/ ManualPauseRun
  \/ ManualResumeRun
  \/ RunSettlePausedR1
  \/ RunSettlePausedR2
  \/ RunFinishTerminal
  \/ GlobalPause
  \/ GlobalEStop
  \/ GlobalResume
  \/ DeliverOpToRunCmdR1
  \/ DeliverOpToRunCmdR2
  \/ ReplayPriorCmdR1
  \/ DrainRunToOpOutboxR1
  \/ DrainPriorOutboxR1
  \/ DrainRunToOpOutboxR2
  \/ CrashRestart
  \/ ReconcileRedriveR1
  \/ ReconcileRedriveR2
  \/ Stutter
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(RunStartDispatchR1) /\ WF_vars(RunStartDispatchR2) /\ WF_vars(RunSettlePausedR1) /\ WF_vars(RunSettlePausedR1_Branch0) /\ WF_vars(RunSettlePausedR1_Branch1) /\ WF_vars(RunSettlePausedR1_Branch2) /\ WF_vars(RunSettlePausedR1_Branch3) /\ WF_vars(RunSettlePausedR1_Branch4) /\ WF_vars(RunSettlePausedR1_Branch5) /\ WF_vars(RunSettlePausedR1_Branch6) /\ WF_vars(RunSettlePausedR2) /\ WF_vars(RunSettlePausedR2_Branch0) /\ WF_vars(RunSettlePausedR2_Branch1) /\ WF_vars(RunSettlePausedR2_Branch2) /\ WF_vars(RunSettlePausedR2_Branch3) /\ WF_vars(DeliverOpToRunCmdR1) /\ WF_vars(DeliverOpToRunCmdR1_Branch0) /\ WF_vars(DeliverOpToRunCmdR1_Branch1) /\ WF_vars(DeliverOpToRunCmdR1_Branch2) /\ WF_vars(DeliverOpToRunCmdR1_Branch3) /\ WF_vars(DeliverOpToRunCmdR1_Branch4) /\ WF_vars(DeliverOpToRunCmdR1_Branch5) /\ WF_vars(DeliverOpToRunCmdR1_Branch6) /\ WF_vars(DeliverOpToRunCmdR1_Branch7) /\ WF_vars(DeliverOpToRunCmdR1_Branch8) /\ WF_vars(DeliverOpToRunCmdR1_Branch9) /\ WF_vars(DeliverOpToRunCmdR1_Branch10) /\ WF_vars(DeliverOpToRunCmdR1_Branch11) /\ WF_vars(DeliverOpToRunCmdR1_Branch12) /\ WF_vars(DeliverOpToRunCmdR1_Branch13) /\ WF_vars(DeliverOpToRunCmdR1_Branch14) /\ WF_vars(DeliverOpToRunCmdR1_Branch15) /\ WF_vars(DeliverOpToRunCmdR1_Branch16) /\ WF_vars(DeliverOpToRunCmdR1_Branch17) /\ WF_vars(DeliverOpToRunCmdR1_Branch18) /\ WF_vars(DeliverOpToRunCmdR1_Branch19) /\ WF_vars(DeliverOpToRunCmdR1_Branch20) /\ WF_vars(DeliverOpToRunCmdR1_Branch21) /\ WF_vars(DeliverOpToRunCmdR1_Branch22) /\ WF_vars(DeliverOpToRunCmdR2) /\ WF_vars(DeliverOpToRunCmdR2_Branch0) /\ WF_vars(DeliverOpToRunCmdR2_Branch1) /\ WF_vars(DeliverOpToRunCmdR2_Branch2) /\ WF_vars(DeliverOpToRunCmdR2_Branch3) /\ WF_vars(DeliverOpToRunCmdR2_Branch4) /\ WF_vars(DeliverOpToRunCmdR2_Branch5) /\ WF_vars(DeliverOpToRunCmdR2_Branch6) /\ WF_vars(DeliverOpToRunCmdR2_Branch7) /\ WF_vars(DeliverOpToRunCmdR2_Branch8) /\ WF_vars(DeliverOpToRunCmdR2_Branch9) /\ WF_vars(DeliverOpToRunCmdR2_Branch10) /\ WF_vars(DeliverOpToRunCmdR2_Branch11) /\ WF_vars(DeliverOpToRunCmdR2_Branch12) /\ WF_vars(DeliverOpToRunCmdR2_Branch13) /\ WF_vars(DeliverOpToRunCmdR2_Branch14) /\ WF_vars(DeliverOpToRunCmdR2_Branch15) /\ WF_vars(DeliverOpToRunCmdR2_Branch16) /\ WF_vars(ReplayPriorCmdR1) /\ WF_vars(ReplayPriorCmdR1_Branch0) /\ WF_vars(ReplayPriorCmdR1_Branch1) /\ WF_vars(ReplayPriorCmdR1_Branch2) /\ WF_vars(ReplayPriorCmdR1_Branch3) /\ WF_vars(ReplayPriorCmdR1_Branch4) /\ WF_vars(ReplayPriorCmdR1_Branch5) /\ WF_vars(ReplayPriorCmdR1_Branch6) /\ WF_vars(ReplayPriorCmdR1_Branch7) /\ WF_vars(ReplayPriorCmdR1_Branch8) /\ WF_vars(ReplayPriorCmdR1_Branch9) /\ WF_vars(ReplayPriorCmdR1_Branch10) /\ WF_vars(ReplayPriorCmdR1_Branch11) /\ WF_vars(ReplayPriorCmdR1_Branch12) /\ WF_vars(ReplayPriorCmdR1_Branch13) /\ WF_vars(ReplayPriorCmdR1_Branch14) /\ WF_vars(ReplayPriorCmdR1_Branch15) /\ WF_vars(ReplayPriorCmdR1_Branch16) /\ WF_vars(ReplayPriorCmdR1_Branch17) /\ WF_vars(ReplayPriorCmdR1_Branch18) /\ WF_vars(ReplayPriorCmdR1_Branch19) /\ WF_vars(ReplayPriorCmdR1_Branch20) /\ WF_vars(ReplayPriorCmdR1_Branch21) /\ WF_vars(ReplayPriorCmdR1_Branch22) /\ WF_vars(DrainRunToOpOutboxR1) /\ WF_vars(DrainRunToOpOutboxR1_Branch0) /\ WF_vars(DrainRunToOpOutboxR1_Branch1) /\ WF_vars(DrainRunToOpOutboxR1_Branch2) /\ WF_vars(DrainRunToOpOutboxR1_Branch3) /\ WF_vars(DrainRunToOpOutboxR1_Branch4) /\ WF_vars(DrainRunToOpOutboxR1_Branch5) /\ WF_vars(DrainRunToOpOutboxR1_Branch6) /\ WF_vars(DrainRunToOpOutboxR1_Branch7) /\ WF_vars(DrainRunToOpOutboxR1_Branch8) /\ WF_vars(DrainRunToOpOutboxR1_Branch9) /\ WF_vars(DrainRunToOpOutboxR1_Branch10) /\ WF_vars(DrainRunToOpOutboxR1_Branch11) /\ WF_vars(DrainRunToOpOutboxR1_Branch12) /\ WF_vars(DrainRunToOpOutboxR1_Branch13) /\ WF_vars(DrainRunToOpOutboxR1_Branch14) /\ WF_vars(DrainRunToOpOutboxR1_Branch15) /\ WF_vars(DrainRunToOpOutboxR1_Branch16) /\ WF_vars(DrainRunToOpOutboxR1_Branch17) /\ WF_vars(DrainRunToOpOutboxR1_Branch18) /\ WF_vars(DrainRunToOpOutboxR1_Branch19) /\ WF_vars(DrainRunToOpOutboxR1_Branch20) /\ WF_vars(DrainRunToOpOutboxR1_Branch21) /\ WF_vars(DrainRunToOpOutboxR1_Branch22) /\ WF_vars(DrainPriorOutboxR1) /\ WF_vars(DrainPriorOutboxR1_Branch0) /\ WF_vars(DrainPriorOutboxR1_Branch1) /\ WF_vars(DrainPriorOutboxR1_Branch2) /\ WF_vars(DrainPriorOutboxR1_Branch3) /\ WF_vars(DrainRunToOpOutboxR2) /\ WF_vars(DrainRunToOpOutboxR2_Branch0) /\ WF_vars(DrainRunToOpOutboxR2_Branch1) /\ WF_vars(DrainRunToOpOutboxR2_Branch2) /\ WF_vars(DrainRunToOpOutboxR2_Branch3) /\ WF_vars(DrainRunToOpOutboxR2_Branch4) /\ WF_vars(DrainRunToOpOutboxR2_Branch5) /\ WF_vars(DrainRunToOpOutboxR2_Branch6) /\ WF_vars(DrainRunToOpOutboxR2_Branch7) /\ WF_vars(DrainRunToOpOutboxR2_Branch8) /\ WF_vars(DrainRunToOpOutboxR2_Branch9) /\ WF_vars(DrainRunToOpOutboxR2_Branch10) /\ WF_vars(DrainRunToOpOutboxR2_Branch11) /\ WF_vars(DrainRunToOpOutboxR2_Branch12) /\ WF_vars(DrainRunToOpOutboxR2_Branch13) /\ WF_vars(DrainRunToOpOutboxR2_Branch14) /\ WF_vars(ReconcileRedriveR1) /\ WF_vars(ReconcileRedriveR1_Branch0) /\ WF_vars(ReconcileRedriveR1_Branch1) /\ WF_vars(ReconcileRedriveR1_Branch2) /\ WF_vars(ReconcileRedriveR1_Branch3) /\ WF_vars(ReconcileRedriveR1_Branch4) /\ WF_vars(ReconcileRedriveR2) /\ WF_vars(ReconcileRedriveR2_Branch0) /\ WF_vars(ReconcileRedriveR2_Branch1) /\ WF_vars(ReconcileRedriveR2_Branch2) /\ WF_vars(ReconcileRedriveR2_Branch3) /\ WF_vars(ReconcileRedriveR2_Branch4)

Inv_NoAdmitOrResumeWhilePaused == (\A qKey1 \in Runs : ((((((state.global_mode # "NONE") /\ (state.run_status[qKey1] = "RUNNING")) /\ (state.pause_source[qKey1] = "NONE"))) => ((state.applied_epoch[qKey1] < state.global_epoch)))))

Inv_AdmissionFencedByRegistration == ((state.admission_violation = "NONE") /\ (\A qKey2 \in Runs : ((((state.run_status[qKey2] # "QUEUED")) => ((state.op_index[qKey2] # "NONE"))))))

Inv_ManualPausePreserved == (\A qKey3 \in Runs : (((((state.manual_paused[qKey3]) => ((((state.pause_source[qKey3] = "MANUAL") /\ (state.run_status[qKey3] # "RUNNING")) /\ (state.pending_intent[qKey3] # "RESUME")))) /\ ((state.manual_origin[qKey3]) => ((((state.manual_paused[qKey3] /\ (state.pause_source[qKey3] = "MANUAL")) /\ (state.run_status[qKey3] # "RUNNING")) /\ (state.pending_intent[qKey3] # "RESUME"))))) /\ (((state.pause_source[qKey3] = "MANUAL")) => (state.manual_paused[qKey3])))))

Inv_NoStaleQueuedResume == (\A qKey4 \in Runs : (((((state.queued_resume_epoch[qKey4] # 0)) => ((state.run_status[qKey4] = "PAUSING"))) /\ ((((state.global_mode # "NONE") /\ (state.applied_epoch[qKey4] = state.global_epoch))) => ((state.queued_resume_epoch[qKey4] = 0))))))

Inv_PendingIntentConsistent == (\A qKey5 \in Runs : (((((((state.global_mode = "NONE") /\ (state.run_status[qKey5] = "PAUSING")) /\ (state.pause_source[qKey5] = "GLOBAL"))) => (((state.queued_resume_epoch[qKey5] # 0) \/ (state.pending_intent[qKey5] = "RESUME")))) /\ (((state.pending_intent[qKey5] # "NONE")) => (((state.global_mode # "NONE") \/ (state.pending_intent[qKey5] = "RESUME")))))))

Inv_TerminalImmutable == (\A qKey6 \in Runs : (((((state.terminal_outcome[qKey6] # "NONE")) => ((state.run_status[qKey6] = state.terminal_outcome[qKey6]))) /\ ((((state.run_status[qKey6] = "SUCCEEDED") \/ (state.run_status[qKey6] = "FAILED"))) => ((((((state.pause_source[qKey6] = "NONE") /\ ~(state.manual_paused[qKey6])) /\ ~(state.manual_origin[qKey6])) /\ (state.pending_intent[qKey6] = "NONE")) /\ (state.queued_resume_epoch[qKey6] = 0)))))))

Inv_PendingIntentNotManualOrTerminal == (\A qKey7 \in Runs : ((((state.pending_intent[qKey7] # "NONE")) => (((((~(state.manual_paused[qKey7]) /\ ~(state.manual_origin[qKey7])) /\ (state.pause_source[qKey7] # "MANUAL")) /\ (state.run_status[qKey7] # "SUCCEEDED")) /\ (state.run_status[qKey7] # "FAILED"))))))

Inv_IndexMonotonic == (\A qKey8 \in Runs : (((state.index_settled[qKey8]) => ((state.op_index_rev[qKey8] >= 3)))))

Inv_OutboxCarriesSource == (\A qKey9 \in Runs : ((((((((state.outbox_report[qKey9] = "PAUSING2_MANUAL") \/ (state.outbox_report[qKey9] = "PAUSED3_MANUAL"))) => ((state.pause_source[qKey9] = "MANUAL"))) /\ ((((((state.outbox_report[qKey9] = "PAUSING2_GLOBAL") \/ (state.outbox_report[qKey9] = "PAUSING5_GLOBAL")) \/ (state.outbox_report[qKey9] = "PAUSED3_GLOBAL")) \/ (state.outbox_report[qKey9] = "PAUSED6_GLOBAL"))) => ((state.pause_source[qKey9] = "GLOBAL")))) /\ ((((((state.outbox_report[qKey9] = "PAUSED3_ESTOP") \/ (state.outbox_report[qKey9] = "PAUSED5_ESTOP")) \/ (state.outbox_report[qKey9] = "PAUSED6_ESTOP")) \/ (state.outbox_report[qKey9] = "PAUSED8_ESTOP"))) => ((state.pause_source[qKey9] = "ESTOP")))) /\ (((((((state.outbox_report[qKey9] = "RUNNING1") \/ (state.outbox_report[qKey9] = "RUNNING4")) \/ (state.outbox_report[qKey9] = "RUNNING7")) \/ (state.outbox_report[qKey9] = "SUCCEEDED3")) \/ (state.outbox_report[qKey9] = "FAILED3"))) => ((state.pause_source[qKey9] = "NONE"))))))

Live_PendingIntentConverges == (\A qKey10 \in Runs : (((((((state.run_status[qKey10] # "QUEUED") /\ (state.run_status[qKey10] # "SUCCEEDED")) /\ (state.run_status[qKey10] # "FAILED")) /\ ~(state.manual_paused[qKey10])) /\ ((((((state.global_mode # "NONE") \/ (state.pending_intent[qKey10] # "NONE")) \/ (state.queued_resume_epoch[qKey10] # 0)) \/ (state.pause_source[qKey10] = "GLOBAL")) \/ (state.pause_source[qKey10] = "ESTOP"))))) ~> (((((((state.run_status[qKey10] = "SUCCEEDED") \/ (state.run_status[qKey10] = "FAILED")) \/ state.manual_paused[qKey10]) \/ ((((state.global_mode = "PAUSED") /\ (((state.run_status[qKey10] = "PAUSING") \/ (state.run_status[qKey10] = "PAUSED")))) /\ (state.pause_source[qKey10] = "GLOBAL")))) \/ ((((state.global_mode = "ESTOP") /\ (state.run_status[qKey10] = "PAUSED")) /\ (state.pause_source[qKey10] = "ESTOP")))) \/ ((((state.global_mode = "NONE") /\ (state.run_status[qKey10] = "RUNNING")) /\ (state.pause_source[qKey10] = "NONE")))))))

Live_OpIndexConverges == (\A qKey11 \in Runs : ((((state.op_index[qKey11] # "NONE") /\ (state.op_index[qKey11] # state.run_status[qKey11]))) ~> ((state.op_index[qKey11] = state.run_status[qKey11]))))

====
