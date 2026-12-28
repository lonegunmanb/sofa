---- MODULE RunInterventionGit ----
EXTENDS Naturals, Sequences, FiniteSets

Nodes == {"w1", "w2", "w3"}

MaxOutbox == 3
MaxEpoch == 5
MaxNodeGen == 2
MaxNodeInputGen == 1
MaxResumeGen == 1

ClampMaxNodeGen(v) == IF v <= MaxNodeGen THEN v ELSE MaxNodeGen
ClampMaxNodeInputGen(v) == IF v <= MaxNodeInputGen THEN v ELSE MaxNodeInputGen
ClampMaxResumeGen(v) == IF v <= MaxResumeGen THEN v ELSE MaxResumeGen

MessageSet == {}

ReminderSet == [name : {"git-promotion-callback", "run-reconcile"}, epoch : 0..MaxEpoch]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [run_status : {"RUNNING", "FAILED", "PAUSED"}, global_paused : BOOLEAN, pause_used : BOOLEAN, node_status : [Nodes -> {"PENDING", "QUEUED_SLOT", "RUNNING", "SUCCEEDED", "FAILED", "PROMOTING"}], node_gen : [Nodes -> 0..MaxNodeGen], force_accepted : [Nodes -> BOOLEAN], force_attempted : [Nodes -> BOOLEAN], pending_git_op : [Nodes -> {"NONE", "PROMOTE_IN_FLIGHT"}], git_confirmed : [Nodes -> BOOLEAN], resume_state : [Nodes -> {"IDLE", "PENDING", "DISPATCHED", "CANCELLED"}], resume_gen : [Nodes -> 0..MaxResumeGen], node_input_gen : [Nodes -> 0..MaxNodeInputGen], dispatch_since_promotion : BOOLEAN, promotion_accepted_while_paused : BOOLEAN, parked_confirmation : BOOLEAN, producer_artifact_scope : {"G2_A3"}, consumer_artifact_scope : {"G1_A7"}, published_artifact_scope : {"NONE", "UNSCOPED", "G2_A3", "G1_A7"}, import_read_scope : {"NONE", "UNSCOPED", "G2_A3", "G1_A7"}, source_base_anchored : BOOLEAN, source_base_kind : {"NONE", "BASE_BRANCH", "WORK_BRANCH"}, diverged : BOOLEAN, child_base_anchored : BOOLEAN, child_anchor_kind : {"NONE", "BASE_BRANCH", "WORK_BRANCH"}]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [run_status |-> "RUNNING", global_paused |-> FALSE, pause_used |-> FALSE, node_status |-> [k \in Nodes |-> "PENDING"], node_gen |-> [k \in Nodes |-> 0], force_accepted |-> [k \in Nodes |-> FALSE], force_attempted |-> [k \in Nodes |-> FALSE], pending_git_op |-> [k \in Nodes |-> "NONE"], git_confirmed |-> [k \in Nodes |-> FALSE], resume_state |-> [k \in Nodes |-> "IDLE"], resume_gen |-> [k \in Nodes |-> 0], node_input_gen |-> [k \in Nodes |-> 0], dispatch_since_promotion |-> FALSE, promotion_accepted_while_paused |-> FALSE, parked_confirmation |-> FALSE, producer_artifact_scope |-> "G2_A3", consumer_artifact_scope |-> "G1_A7", published_artifact_scope |-> "NONE", import_read_scope |-> "NONE", source_base_anchored |-> FALSE, source_base_kind |-> "NONE", diverged |-> FALSE, child_base_anchored |-> FALSE, child_anchor_kind |-> "NONE"]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

Kick ==
  \/ /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Reconcile_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ ((req.epoch = 0) /\ (state.node_status["w1"] = "PENDING"))
     /\ (((((state.resume_state["w1"] = "PENDING") /\ (state.resume_gen["w1"] = state.node_gen["w1"])) /\ (state.node_gen["w1"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = TRUE, !.git_confirmed = [state.git_confirmed EXCEPT !["w1"] = FALSE], !.node_status = [state.node_status EXCEPT !["w1"] = "RUNNING"], !.resume_state = [state.resume_state EXCEPT !["w1"] = "DISPATCHED"]], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ ((req.epoch = 0) /\ (state.node_status["w1"] = "PENDING"))
     /\ ~((((((state.resume_state["w1"] = "PENDING") /\ (state.resume_gen["w1"] = state.node_gen["w1"])) /\ (state.node_gen["w1"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE)))
     /\ ((state.run_status = "RUNNING") /\ (state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = TRUE, !.git_confirmed = [state.git_confirmed EXCEPT !["w1"] = FALSE], !.node_status = [state.node_status EXCEPT !["w1"] = "RUNNING"]], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ ((req.epoch = 0) /\ (state.node_status["w1"] = "PENDING"))
     /\ ~((((((state.resume_state["w1"] = "PENDING") /\ (state.resume_gen["w1"] = state.node_gen["w1"])) /\ (state.node_gen["w1"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE)))
     /\ ~(((state.run_status = "RUNNING") /\ (state.global_paused = FALSE)))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ (((req.epoch = 1) /\ (state.node_status["w2"] = "PENDING")) /\ (state.node_status["w1"] = "SUCCEEDED"))
     /\ (((((state.resume_state["w2"] = "PENDING") /\ (state.resume_gen["w2"] = state.node_gen["w2"])) /\ (state.node_gen["w2"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = TRUE, !.git_confirmed = [state.git_confirmed EXCEPT !["w2"] = FALSE], !.node_input_gen = [state.node_input_gen EXCEPT !["w2"] = ClampMaxNodeInputGen(state.node_gen["w1"])], !.node_status = [state.node_status EXCEPT !["w2"] = "RUNNING"], !.resume_state = [state.resume_state EXCEPT !["w2"] = "DISPATCHED"]], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ (((req.epoch = 1) /\ (state.node_status["w2"] = "PENDING")) /\ (state.node_status["w1"] = "SUCCEEDED"))
     /\ ~((((((state.resume_state["w2"] = "PENDING") /\ (state.resume_gen["w2"] = state.node_gen["w2"])) /\ (state.node_gen["w2"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE)))
     /\ ((state.run_status = "RUNNING") /\ (state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = TRUE, !.git_confirmed = [state.git_confirmed EXCEPT !["w2"] = FALSE], !.node_input_gen = [state.node_input_gen EXCEPT !["w2"] = ClampMaxNodeInputGen(state.node_gen["w1"])], !.node_status = [state.node_status EXCEPT !["w2"] = "RUNNING"]], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ (((req.epoch = 1) /\ (state.node_status["w2"] = "PENDING")) /\ (state.node_status["w1"] = "SUCCEEDED"))
     /\ ~((((((state.resume_state["w2"] = "PENDING") /\ (state.resume_gen["w2"] = state.node_gen["w2"])) /\ (state.node_gen["w2"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE)))
     /\ ~(((state.run_status = "RUNNING") /\ (state.global_paused = FALSE)))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ ((req.epoch = 2) /\ (state.node_status["w3"] = "PENDING"))
     /\ (((((state.resume_state["w3"] = "PENDING") /\ (state.resume_gen["w3"] = state.node_gen["w3"])) /\ (state.node_gen["w3"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = TRUE, !.git_confirmed = [state.git_confirmed EXCEPT !["w3"] = FALSE], !.node_status = [state.node_status EXCEPT !["w3"] = "RUNNING"], !.resume_state = [state.resume_state EXCEPT !["w3"] = "DISPATCHED"]], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ ((req.epoch = 2) /\ (state.node_status["w3"] = "PENDING"))
     /\ ~((((((state.resume_state["w3"] = "PENDING") /\ (state.resume_gen["w3"] = state.node_gen["w3"])) /\ (state.node_gen["w3"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE)))
     /\ ((state.run_status = "RUNNING") /\ (state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = TRUE, !.git_confirmed = [state.git_confirmed EXCEPT !["w3"] = FALSE], !.node_status = [state.node_status EXCEPT !["w3"] = "RUNNING"]], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "run-reconcile"} :
     /\ ((req.epoch = 2) /\ (state.node_status["w3"] = "PENDING"))
     /\ ~((((((state.resume_state["w3"] = "PENDING") /\ (state.resume_gen["w3"] = state.node_gen["w3"])) /\ (state.node_gen["w3"] > 0)) /\ (state.run_status = "RUNNING")) /\ (state.global_paused = FALSE)))
     /\ ~(((state.run_status = "RUNNING") /\ (state.global_paused = FALSE)))
     /\ state' = CanonicalizeState(state, probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

Reconcile ==
  \/ Reconcile_Branch0
  \/ Reconcile_Branch1
  \/ Reconcile_Branch2
  \/ Reconcile_Branch3
  \/ Reconcile_Branch4
  \/ Reconcile_Branch5
  \/ Reconcile_Branch6
  \/ Reconcile_Branch7
  \/ Reconcile_Branch8

NodeFail ==
  \/ \E req_node \in Nodes :
     /\ (state.node_status[req_node] = "RUNNING")
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = FALSE, !.git_confirmed = [state.git_confirmed EXCEPT ![req_node] = FALSE], !.node_status = [state.node_status EXCEPT ![req_node] = "FAILED"], !.run_status = "FAILED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

NormalComplete ==
  \/ \E req_node \in Nodes :
     /\ (state.published_artifact_scope = "NONE")
     /\ (state.run_status = "RUNNING")
     /\ (state.node_status[req_node] = "RUNNING")
     /\ state' = CanonicalizeState([state EXCEPT !.published_artifact_scope = state.producer_artifact_scope], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ResumeFailed ==
  \/ \E req_node \in Nodes :
     /\ (state.run_status = "FAILED")
     /\ (state.global_paused = FALSE)
     /\ (state.node_status[req_node] = "FAILED")
     /\ (state.pending_git_op[req_node] = "NONE")
     /\ (((state.node_status["w1"] # "PROMOTING") /\ (state.node_status["w2"] # "PROMOTING")) /\ (state.node_status["w3"] # "PROMOTING"))
     /\ (state.node_gen[req_node] = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = FALSE, !.force_accepted = [state.force_accepted EXCEPT ![req_node] = FALSE], !.force_attempted = [state.force_attempted EXCEPT ![req_node] = FALSE], !.git_confirmed = [state.git_confirmed EXCEPT ![req_node] = FALSE], !.node_gen = [state.node_gen EXCEPT ![req_node] = ClampMaxNodeGen((state.node_gen[req_node] + 1))], !.node_status = [state.node_status EXCEPT ![req_node] = "PENDING"], !.resume_gen = [state.resume_gen EXCEPT ![req_node] = ClampMaxResumeGen((state.node_gen[req_node] + 1))], !.resume_state = [state.resume_state EXCEPT ![req_node] = "PENDING"], !.run_status = "RUNNING"], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ForceSucceed ==
  \/ \E req_node \in Nodes :
     /\ (state.run_status = "FAILED")
     /\ (state.global_paused = FALSE)
     /\ (state.node_status[req_node] = "FAILED")
     /\ (state.pending_git_op[req_node] = "NONE")
     /\ (state.force_attempted[req_node] = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = FALSE, !.force_accepted = [state.force_accepted EXCEPT ![req_node] = TRUE], !.force_attempted = [state.force_attempted EXCEPT ![req_node] = TRUE], !.git_confirmed = [state.git_confirmed EXCEPT ![req_node] = FALSE], !.node_status = [state.node_status EXCEPT ![req_node] = "PROMOTING"], !.pending_git_op = [state.pending_git_op EXCEPT ![req_node] = "PROMOTE_IN_FLIGHT"], !.promotion_accepted_while_paused = state.global_paused, !.published_artifact_scope = state.producer_artifact_scope, !.source_base_anchored = TRUE, !.source_base_kind = "BASE_BRANCH"], probes, (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2], [name |-> "git-promotion-callback", epoch |-> 0], [name |-> "git-promotion-callback", epoch |-> 1], [name |-> "git-promotion-callback", epoch |-> 2], [name |-> "git-promotion-callback", epoch |-> 3], [name |-> "git-promotion-callback", epoch |-> 4], [name |-> "git-promotion-callback", epoch |-> 5]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-reconcile", epoch |-> 0], [name |-> "run-reconcile", epoch |-> 1], [name |-> "run-reconcile", epoch |-> 2], [name |-> "git-promotion-callback", epoch |-> 0], [name |-> "git-promotion-callback", epoch |-> 1], [name |-> "git-promotion-callback", epoch |-> 2], [name |-> "git-promotion-callback", epoch |-> 3], [name |-> "git-promotion-callback", epoch |-> 4], [name |-> "git-promotion-callback", epoch |-> 5]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GitPromotionCallback_Branch0 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ ((((req.epoch = 0) /\ (state.node_status["w1"] = "PROMOTING")) /\ (state.pending_git_op["w1"] = "PROMOTE_IN_FLIGHT")) /\ (state.published_artifact_scope = state.producer_artifact_scope))
     /\ (state.global_paused = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.git_confirmed = [state.git_confirmed EXCEPT !["w1"] = TRUE], !.node_status = [state.node_status EXCEPT !["w1"] = "SUCCEEDED"], !.parked_confirmation = FALSE, !.pending_git_op = [state.pending_git_op EXCEPT !["w1"] = "NONE"], !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch1 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ ((((req.epoch = 0) /\ (state.node_status["w1"] = "PROMOTING")) /\ (state.pending_git_op["w1"] = "PROMOTE_IN_FLIGHT")) /\ (state.published_artifact_scope = state.producer_artifact_scope))
     /\ ~((state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.git_confirmed = [state.git_confirmed EXCEPT !["w1"] = TRUE], !.node_status = [state.node_status EXCEPT !["w1"] = "SUCCEEDED"], !.parked_confirmation = TRUE, !.pending_git_op = [state.pending_git_op EXCEPT !["w1"] = "NONE"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch2 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 1) /\ (state.node_status["w1"] = "PROMOTING")) /\ (state.pending_git_op["w1"] = "PROMOTE_IN_FLIGHT"))
     /\ state' = CanonicalizeState([state EXCEPT !.force_accepted = [state.force_accepted EXCEPT !["w1"] = FALSE], !.git_confirmed = [state.git_confirmed EXCEPT !["w1"] = FALSE], !.node_status = [state.node_status EXCEPT !["w1"] = "FAILED"], !.pending_git_op = [state.pending_git_op EXCEPT !["w1"] = "NONE"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch3 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 2) /\ (state.node_status["w2"] = "PROMOTING")) /\ (state.pending_git_op["w2"] = "PROMOTE_IN_FLIGHT"))
     /\ (state.global_paused = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.git_confirmed = [state.git_confirmed EXCEPT !["w2"] = TRUE], !.node_status = [state.node_status EXCEPT !["w2"] = "SUCCEEDED"], !.parked_confirmation = FALSE, !.pending_git_op = [state.pending_git_op EXCEPT !["w2"] = "NONE"], !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch4 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 2) /\ (state.node_status["w2"] = "PROMOTING")) /\ (state.pending_git_op["w2"] = "PROMOTE_IN_FLIGHT"))
     /\ ~((state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.git_confirmed = [state.git_confirmed EXCEPT !["w2"] = TRUE], !.node_status = [state.node_status EXCEPT !["w2"] = "SUCCEEDED"], !.parked_confirmation = TRUE, !.pending_git_op = [state.pending_git_op EXCEPT !["w2"] = "NONE"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch5 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 3) /\ (state.node_status["w2"] = "PROMOTING")) /\ (state.pending_git_op["w2"] = "PROMOTE_IN_FLIGHT"))
     /\ state' = CanonicalizeState([state EXCEPT !.force_accepted = [state.force_accepted EXCEPT !["w2"] = FALSE], !.git_confirmed = [state.git_confirmed EXCEPT !["w2"] = FALSE], !.node_status = [state.node_status EXCEPT !["w2"] = "FAILED"], !.pending_git_op = [state.pending_git_op EXCEPT !["w2"] = "NONE"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch6 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 4) /\ (state.node_status["w3"] = "PROMOTING")) /\ (state.pending_git_op["w3"] = "PROMOTE_IN_FLIGHT"))
     /\ (state.global_paused = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.git_confirmed = [state.git_confirmed EXCEPT !["w3"] = TRUE], !.node_status = [state.node_status EXCEPT !["w3"] = "SUCCEEDED"], !.parked_confirmation = FALSE, !.pending_git_op = [state.pending_git_op EXCEPT !["w3"] = "NONE"], !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch7 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 4) /\ (state.node_status["w3"] = "PROMOTING")) /\ (state.pending_git_op["w3"] = "PROMOTE_IN_FLIGHT"))
     /\ ~((state.global_paused = FALSE))
     /\ state' = CanonicalizeState([state EXCEPT !.git_confirmed = [state.git_confirmed EXCEPT !["w3"] = TRUE], !.node_status = [state.node_status EXCEPT !["w3"] = "SUCCEEDED"], !.parked_confirmation = TRUE, !.pending_git_op = [state.pending_git_op EXCEPT !["w3"] = "NONE"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback_Branch8 ==
  \/ \E req \in {r \in reminders : r.name = "git-promotion-callback"} :
     /\ (((req.epoch = 5) /\ (state.node_status["w3"] = "PROMOTING")) /\ (state.pending_git_op["w3"] = "PROMOTE_IN_FLIGHT"))
     /\ state' = CanonicalizeState([state EXCEPT !.force_accepted = [state.force_accepted EXCEPT !["w3"] = FALSE], !.git_confirmed = [state.git_confirmed EXCEPT !["w3"] = FALSE], !.node_status = [state.node_status EXCEPT !["w3"] = "FAILED"], !.pending_git_op = [state.pending_git_op EXCEPT !["w3"] = "NONE"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ FALSE

GitPromotionCallback ==
  \/ GitPromotionCallback_Branch0
  \/ GitPromotionCallback_Branch1
  \/ GitPromotionCallback_Branch2
  \/ GitPromotionCallback_Branch3
  \/ GitPromotionCallback_Branch4
  \/ GitPromotionCallback_Branch5
  \/ GitPromotionCallback_Branch6
  \/ GitPromotionCallback_Branch7
  \/ GitPromotionCallback_Branch8

Diverge ==
  \/ /\ state.force_accepted["w1"]
     /\ (state.published_artifact_scope = state.producer_artifact_scope)
     /\ (state.source_base_anchored = TRUE)
     /\ (state.source_base_kind = "BASE_BRANCH")
     /\ (state.diverged = FALSE)
     /\ state' = CanonicalizeState([state EXCEPT !.child_anchor_kind = "BASE_BRANCH", !.child_base_anchored = TRUE, !.diverged = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DeleteRun ==
  \/ /\ (state.diverged = TRUE)
     /\ (state.source_base_anchored = TRUE)
     /\ state' = CanonicalizeState([state EXCEPT !.source_base_anchored = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ImportArtifact ==
  \/ /\ (state.node_status["w1"] = "SUCCEEDED")
     /\ state.git_confirmed["w1"]
     /\ (state.published_artifact_scope = state.producer_artifact_scope)
     /\ (state.import_read_scope = "NONE")
     /\ state' = CanonicalizeState([state EXCEPT !.import_read_scope = state.producer_artifact_scope], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Rerun ==
  \/ \E req_node \in Nodes :
     /\ (state.global_paused = FALSE)
     /\ (state.node_status[req_node] # "PENDING")
     /\ (state.node_status[req_node] # "PROMOTING")
     /\ (state.pending_git_op[req_node] = "NONE")
     /\ (state.node_gen[req_node] = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.dispatch_since_promotion = FALSE, !.force_accepted = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN FALSE ELSE state.force_accepted[k]], !.force_attempted = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN FALSE ELSE state.force_attempted[k]], !.git_confirmed = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN FALSE ELSE state.git_confirmed[k]], !.node_gen = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN ClampMaxNodeGen((state.node_gen[k] + 1)) ELSE state.node_gen[k]], !.node_input_gen = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN ClampMaxNodeInputGen(0) ELSE state.node_input_gen[k]], !.node_status = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN "PENDING" ELSE state.node_status[k]], !.pending_git_op = [k \in Nodes |-> IF ((k = req_node) \/ (((req_node = "w1") /\ (k = "w2")))) THEN "NONE" ELSE state.pending_git_op[k]], !.resume_gen = [k \in Nodes |-> IF ((((k = req_node) \/ (((req_node = "w1") /\ (k = "w2"))))) /\ (state.resume_state[k] # "PENDING")) THEN ClampMaxResumeGen(0) ELSE state.resume_gen[k]], !.resume_state = [k \in Nodes |-> IF (~(((((k = req_node) \/ (((req_node = "w1") /\ (k = "w2"))))) /\ (state.resume_state[k] = "PENDING"))) /\ ((((k = req_node) \/ (((req_node = "w1") /\ (k = "w2"))))) /\ (state.resume_state[k] = "DISPATCHED"))) THEN "IDLE" ELSE IF ((((k = req_node) \/ (((req_node = "w1") /\ (k = "w2"))))) /\ (state.resume_state[k] = "PENDING")) THEN "CANCELLED" ELSE state.resume_state[k]], !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

GlobalPause ==
  \/ /\ (state.global_paused = FALSE)
     /\ (state.pause_used = FALSE)
     /\ (state.run_status = "RUNNING")
     /\ state' = CanonicalizeState([state EXCEPT !.global_paused = TRUE, !.pause_used = TRUE, !.run_status = "PAUSED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_paused = FALSE)
     /\ (state.pause_used = FALSE)
     /\ ~((state.run_status = "RUNNING"))
     /\ state' = CanonicalizeState([state EXCEPT !.global_paused = TRUE, !.pause_used = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

SystemResume ==
  \/ /\ (state.global_paused = TRUE)
     /\ ((state.run_status = "PAUSED") \/ state.parked_confirmation)
     /\ state' = CanonicalizeState([state EXCEPT !.global_paused = FALSE, !.parked_confirmation = FALSE, !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.global_paused = TRUE)
     /\ ~(((state.run_status = "PAUSED") \/ state.parked_confirmation))
     /\ state' = CanonicalizeState([state EXCEPT !.global_paused = FALSE, !.parked_confirmation = FALSE], probes, reminders)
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
  \/ Kick
  \/ Reconcile
  \/ NodeFail
  \/ NormalComplete
  \/ ResumeFailed
  \/ ForceSucceed
  \/ GitPromotionCallback
  \/ Diverge
  \/ DeleteRun
  \/ ImportArtifact
  \/ Rerun
  \/ GlobalPause
  \/ SystemResume
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile) /\ WF_vars(Reconcile_Branch0) /\ WF_vars(Reconcile_Branch1) /\ WF_vars(Reconcile_Branch2) /\ WF_vars(Reconcile_Branch3) /\ WF_vars(Reconcile_Branch4) /\ WF_vars(Reconcile_Branch5) /\ WF_vars(Reconcile_Branch6) /\ WF_vars(Reconcile_Branch7) /\ WF_vars(Reconcile_Branch8) /\ WF_vars(GitPromotionCallback) /\ WF_vars(GitPromotionCallback_Branch0) /\ WF_vars(GitPromotionCallback_Branch1) /\ WF_vars(GitPromotionCallback_Branch2) /\ WF_vars(GitPromotionCallback_Branch3) /\ WF_vars(GitPromotionCallback_Branch4) /\ WF_vars(GitPromotionCallback_Branch5) /\ WF_vars(GitPromotionCallback_Branch6) /\ WF_vars(GitPromotionCallback_Branch7) /\ WF_vars(GitPromotionCallback_Branch8)

Inv_NoSucceededBeforeGitConfirmed == (((((state.node_status["w1"] = "SUCCEEDED")) => (state.git_confirmed["w1"])) /\ (((state.node_status["w2"] = "SUCCEEDED")) => (state.git_confirmed["w2"]))) /\ (((state.node_status["w3"] = "SUCCEEDED")) => (state.git_confirmed["w3"])))

Inv_NoUnrelatedDispatchWhilePromoting == ((((state.run_status = "FAILED") /\ ((((state.node_status["w1"] = "PROMOTING") \/ (state.node_status["w2"] = "PROMOTING")) \/ (state.node_status["w3"] = "PROMOTING"))))) => ((state.dispatch_since_promotion = FALSE)))

Inv_NoReviveUnderGlobalPause == ((state.global_paused) => (((state.run_status # "RUNNING") /\ (state.promotion_accepted_while_paused = FALSE))))

Inv_RerunClearsForceAccepted == ((((state.force_accepted["w1"]) => (((state.node_status["w1"] = "PROMOTING") \/ (state.node_status["w1"] = "SUCCEEDED")))) /\ ((state.force_accepted["w2"]) => (((state.node_status["w2"] = "PROMOTING") \/ (state.node_status["w2"] = "SUCCEEDED"))))) /\ ((state.force_accepted["w3"]) => (((state.node_status["w3"] = "PROMOTING") \/ (state.node_status["w3"] = "SUCCEEDED")))))

Inv_ResumeObligationPreserved == ((((((state.resume_state["w1"] = "PENDING") \/ (state.resume_state["w1"] = "DISPATCHED"))) => (((state.resume_gen["w1"] = state.node_gen["w1"]) /\ (state.resume_gen["w1"] > 0)))) /\ ((((state.resume_state["w2"] = "PENDING") \/ (state.resume_state["w2"] = "DISPATCHED"))) => (((state.resume_gen["w2"] = state.node_gen["w2"]) /\ (state.resume_gen["w2"] > 0))))) /\ ((((state.resume_state["w3"] = "PENDING") \/ (state.resume_state["w3"] = "DISPATCHED"))) => (((state.resume_gen["w3"] = state.node_gen["w3"]) /\ (state.resume_gen["w3"] > 0)))))

Inv_ResumeObligationConserved == (((((((state.node_status["w1"] = "PENDING") /\ (state.node_gen["w1"] > 0)) /\ (state.resume_gen["w1"] > 0))) => (((state.resume_state["w1"] = "PENDING") \/ (state.resume_state["w1"] = "CANCELLED")))) /\ (((((state.node_status["w2"] = "PENDING") /\ (state.node_gen["w2"] > 0)) /\ (state.resume_gen["w2"] > 0))) => (((state.resume_state["w2"] = "PENDING") \/ (state.resume_state["w2"] = "CANCELLED"))))) /\ (((((state.node_status["w3"] = "PENDING") /\ (state.node_gen["w3"] > 0)) /\ (state.resume_gen["w3"] > 0))) => (((state.resume_state["w3"] = "PENDING") \/ (state.resume_state["w3"] = "CANCELLED")))))

Inv_CancelledResumeSuperseded == (((((state.resume_state["w1"] = "CANCELLED")) => (((state.resume_gen["w1"] > 0) /\ (state.node_gen["w1"] > state.resume_gen["w1"])))) /\ (((state.resume_state["w2"] = "CANCELLED")) => (((state.resume_gen["w2"] > 0) /\ (state.node_gen["w2"] > state.resume_gen["w2"]))))) /\ (((state.resume_state["w3"] = "CANCELLED")) => (((state.resume_gen["w3"] > 0) /\ (state.node_gen["w3"] > state.resume_gen["w3"])))))

Inv_DownstreamInputGenerationFresh == (((state.node_status["w2"] # "PENDING")) => ((state.node_input_gen["w2"] = state.node_gen["w1"])))

Inv_ParkedConfirmationRequiresPause == ((state.parked_confirmation) => (state.global_paused))

Inv_ForceAcceptedArtifactUsesProducerScope == ((((state.force_accepted["w1"]) => ((state.published_artifact_scope = state.producer_artifact_scope))) /\ ((((state.node_status["w1"] = "SUCCEEDED") /\ state.git_confirmed["w1"])) => ((state.published_artifact_scope = state.producer_artifact_scope)))) /\ (((state.import_read_scope # "NONE")) => ((((state.import_read_scope = state.producer_artifact_scope) /\ (state.published_artifact_scope = state.producer_artifact_scope)) /\ (state.consumer_artifact_scope # state.producer_artifact_scope)))))

Inv_DivergedBaseAnchorSurvivesSourceDelete == ((state.diverged) => ((((state.source_base_kind = "BASE_BRANCH") /\ state.child_base_anchored) /\ (state.child_anchor_kind = "BASE_BRANCH"))))

Live_ResumeFailedDispatches == (([]((((state.resume_state["w1"] = "PENDING")) => (<>((((state.resume_state["w1"] = "DISPATCHED") \/ (state.resume_state["w1"] = "CANCELLED")) \/ [](((state.run_status # "RUNNING") \/ state.global_paused))))))) /\ []((((state.resume_state["w2"] = "PENDING")) => (<>((((state.resume_state["w2"] = "DISPATCHED") \/ (state.resume_state["w2"] = "CANCELLED")) \/ [](((state.run_status # "RUNNING") \/ state.global_paused)))))))) /\ []((((state.resume_state["w3"] = "PENDING")) => (<>((((state.resume_state["w3"] = "DISPATCHED") \/ (state.resume_state["w3"] = "CANCELLED")) \/ [](((state.run_status # "RUNNING") \/ state.global_paused))))))))

Live_PromotionEventuallySettles == ((((state.pending_git_op["w1"] = "PROMOTE_IN_FLIGHT") \/ (state.pending_git_op["w2"] = "PROMOTE_IN_FLIGHT")) \/ (state.pending_git_op["w3"] = "PROMOTE_IN_FLIGHT"))) ~> ((((state.pending_git_op["w1"] = "NONE") /\ (state.pending_git_op["w2"] = "NONE")) /\ (state.pending_git_op["w3"] = "NONE")))

====
