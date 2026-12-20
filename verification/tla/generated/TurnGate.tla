---- MODULE TurnGate ----
EXTENDS Naturals, Sequences, FiniteSets

Decisions == {"ALLOW", "DENY"}
ToolCalls == {"call-par-a", "call-par-b"}

MaxOutbox == 3
MaxActiveReservations == 2
MaxApprovedSteps == 2
MaxInFlightNonHost == 2
MaxModelStepSeq == 2
MaxPendingHostTools == 2
MaxQuotaCharges == 2
MaxSlots == 4

ClampMaxActiveReservations(v) == IF v <= MaxActiveReservations THEN v ELSE MaxActiveReservations
ClampMaxApprovedSteps(v) == IF v <= MaxApprovedSteps THEN v ELSE MaxApprovedSteps
ClampMaxInFlightNonHost(v) == IF v <= MaxInFlightNonHost THEN v ELSE MaxInFlightNonHost
ClampMaxModelStepSeq(v) == IF v <= MaxModelStepSeq THEN v ELSE MaxModelStepSeq
ClampMaxQuotaCharges(v) == IF v <= MaxQuotaCharges THEN v ELSE MaxQuotaCharges
ClampMaxSlots(v) == IF v <= MaxSlots THEN v ELSE MaxSlots

MessageSet == {}

ReminderSet == [name : {}, epoch : 0..0]

VARIABLES state, outbox, network, reminders, probes, sf_flush_host_barrier_pc, sf_flush_host_barrier_wake, sf_flush_host_barrier_arg, sf_run_host_tool_pc, sf_run_host_tool_wake, sf_run_host_tool_arg

vars == <<state, outbox, network, reminders, probes, sf_flush_host_barrier_pc, sf_flush_host_barrier_wake, sf_flush_host_barrier_arg, sf_run_host_tool_pc, sf_run_host_tool_wake, sf_run_host_tool_arg>>

StateSet == [model_step_seq : 0..MaxModelStepSeq, host_phase : {"IDLE", "NEED_FLUSH", "READY_TO_EXEC"}, pending_host_tools : Seq(ToolCalls), drain_required : [ToolCalls -> BOOLEAN], slots : [ToolCalls -> 0..MaxSlots], accounted : [ToolCalls -> BOOLEAN], approved_steps : [ToolCalls -> 0..MaxApprovedSteps], expects_stream : [ToolCalls -> BOOLEAN], stream_started : [ToolCalls -> BOOLEAN], decision : {"ALLOW", "DENY"}, deny_seen : BOOLEAN, active_reservations : 0..MaxActiveReservations, quota_charges : 0..MaxQuotaCharges, flushed : BOOLEAN, host_executed : BOOLEAN, handoff_checkpoint_ready : BOOLEAN, handoff_preempted : BOOLEAN, in_flight_non_host : 0..MaxInFlightNonHost]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}
  /\ sf_flush_host_barrier_pc \in {"IDLE", "WAIT_1"}
  /\ sf_flush_host_barrier_wake \in BOOLEAN
  /\ sf_flush_host_barrier_arg \in {"none"}
  /\ sf_run_host_tool_pc \in {"IDLE", "WAIT_1"}
  /\ sf_run_host_tool_wake \in BOOLEAN
  /\ sf_run_host_tool_arg \in {"none"}

Init ==
  /\ state = [model_step_seq |-> 0, host_phase |-> "IDLE", pending_host_tools |-> <<>>, drain_required |-> [k \in ToolCalls |-> FALSE], slots |-> [k \in ToolCalls |-> 0], accounted |-> [k \in ToolCalls |-> FALSE], approved_steps |-> [k \in ToolCalls |-> 0], expects_stream |-> [k \in ToolCalls |-> FALSE], stream_started |-> [k \in ToolCalls |-> FALSE], decision |-> "ALLOW", deny_seen |-> FALSE, active_reservations |-> 0, quota_charges |-> 0, flushed |-> FALSE, host_executed |-> FALSE, handoff_checkpoint_ready |-> FALSE, handoff_preempted |-> FALSE, in_flight_non_host |-> 0]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}
  /\ sf_flush_host_barrier_pc = "IDLE"
  /\ sf_flush_host_barrier_wake = FALSE
  /\ sf_flush_host_barrier_arg = "none"
  /\ sf_run_host_tool_pc = "IDLE"
  /\ sf_run_host_tool_wake = FALSE
  /\ sf_run_host_tool_arg = "none"

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

OnObservePre ==
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ (state.decision # "DENY")
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ (state.decision # "DENY")
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ (state.decision # "DENY")
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ (state.decision # "DENY")
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ (state.decision # "DENY")
     /\ ~((([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ ("ALLOW" = "ALLOW")))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.decision = "ALLOW", !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ ~((state.decision # "DENY"))
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ ~((state.decision # "DENY"))
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ ~((state.decision # "DENY"))
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ ~((state.decision # "DENY"))
     /\ (([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.slots = [[state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)] EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 0)
     /\ ~((state.decision # "DENY"))
     /\ ~((([state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)][req_tool_call] = 1) /\ (state.decision = "ALLOW")))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = TRUE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host + 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ (state.decision # "DENY")
     /\ ((state.slots[req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ (state.decision # "DENY")
     /\ ((state.slots[req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ (state.decision # "DENY")
     /\ ((state.slots[req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ (state.decision # "DENY")
     /\ ((state.slots[req_tool_call] = 1) /\ ("ALLOW" = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.decision = "ALLOW", !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ (state.decision # "DENY")
     /\ ~(((state.slots[req_tool_call] = 1) /\ ("ALLOW" = "ALLOW")))
     /\ state' = CanonicalizeState([state EXCEPT !.decision = "ALLOW"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ ~((state.decision # "DENY"))
     /\ ((state.slots[req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ ~((state.decision # "DENY"))
     /\ ((state.slots[req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ (state.active_reservations = 0)
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.active_reservations = ClampMaxActiveReservations((state.active_reservations + 1)), !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ ~((state.decision # "DENY"))
     /\ ((state.slots[req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ (state.quota_charges = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.quota_charges = ClampMaxQuotaCharges((state.quota_charges + 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ ~((state.decision # "DENY"))
     /\ ((state.slots[req_tool_call] = 1) /\ (state.decision = "ALLOW"))
     /\ ~((state.active_reservations = 0))
     /\ ~((state.quota_charges = 0))
     /\ state' = CanonicalizeState([state EXCEPT !.approved_steps = [state.approved_steps EXCEPT ![req_tool_call] = ClampMaxApprovedSteps(state.model_step_seq)], !.expects_stream = [state.expects_stream EXCEPT ![req_tool_call] = TRUE], !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 0))
     /\ ~((state.decision # "DENY"))
     /\ ~(((state.slots[req_tool_call] = 1) /\ (state.decision = "ALLOW")))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ state.accounted[req_tool_call]
     /\ (state.in_flight_non_host > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = FALSE], !.active_reservations = ClampMaxActiveReservations(0), !.decision = "DENY", !.deny_seen = TRUE, !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host - 1)), !.quota_charges = ClampMaxQuotaCharges(0), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ state.accounted[req_tool_call]
     /\ ~((state.in_flight_non_host > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = FALSE], !.active_reservations = ClampMaxActiveReservations(0), !.decision = "DENY", !.deny_seen = TRUE, !.quota_charges = ClampMaxQuotaCharges(0), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~(state.accounted[req_tool_call])
     /\ state' = CanonicalizeState([state EXCEPT !.active_reservations = ClampMaxActiveReservations(0), !.decision = "DENY", !.deny_seen = TRUE, !.quota_charges = ClampMaxQuotaCharges(0), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

OnObserveStreamStart ==
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 2)
     /\ state' = CanonicalizeState([state EXCEPT !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(3)], !.stream_started = [state.stream_started EXCEPT ![req_tool_call] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 2))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

OnObserveStreamComplete ==
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 3)
     /\ state' = CanonicalizeState([state EXCEPT !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 3))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

OnObservePost ==
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 3)
     /\ state.accounted[req_tool_call]
     /\ (state.in_flight_non_host > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = FALSE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host - 1)), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 3)
     /\ state.accounted[req_tool_call]
     /\ ~((state.in_flight_non_host > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = FALSE], !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ (state.slots[req_tool_call] = 3)
     /\ ~(state.accounted[req_tool_call])
     /\ state' = CanonicalizeState([state EXCEPT !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 3))
     /\ state.accounted[req_tool_call]
     /\ (state.in_flight_non_host > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = FALSE], !.in_flight_non_host = ClampMaxInFlightNonHost((state.in_flight_non_host - 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 3))
     /\ state.accounted[req_tool_call]
     /\ ~((state.in_flight_non_host > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [state.accounted EXCEPT ![req_tool_call] = FALSE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     /\ ~((state.slots[req_tool_call] = 3))
     /\ ~(state.accounted[req_tool_call])
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

OnObserveModelStep ==
  \/ /\ (state.model_step_seq < 2)
     /\ (ClampMaxModelStepSeq((state.model_step_seq + 1)) >= 1)
     /\ state' = CanonicalizeState([state EXCEPT !.handoff_checkpoint_ready = TRUE, !.model_step_seq = ClampMaxModelStepSeq((state.model_step_seq + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ /\ (state.model_step_seq < 2)
     /\ ~((ClampMaxModelStepSeq((state.model_step_seq + 1)) >= 1))
     /\ state' = CanonicalizeState([state EXCEPT !.model_step_seq = ClampMaxModelStepSeq((state.model_step_seq + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

OnTurnResult ==
  \/ /\ (Len(state.pending_host_tools) = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [call \in ToolCalls |-> IF state.accounted[call] THEN FALSE ELSE state.accounted[call]], !.active_reservations = ClampMaxActiveReservations(0), !.host_phase = "IDLE", !.in_flight_non_host = ClampMaxInFlightNonHost(0), !.slots = [call \in ToolCalls |-> IF (state.slots[call] # 0) THEN ClampMaxSlots(4) ELSE state.slots[call]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

OnAdmitHostTool ==
  \/ \E req_tool_call \in ToolCalls :
     \E req_requires_drain \in BOOLEAN :
     /\ (Len(state.pending_host_tools) < 2)
     /\ (state.slots[req_tool_call] = 0)
     /\ Len(state.pending_host_tools) < MaxPendingHostTools
     /\ (Len(Append(state.pending_host_tools, req_tool_call)) = 1)
     /\ req_requires_drain
     /\ state' = CanonicalizeState([state EXCEPT !.drain_required = [state.drain_required EXCEPT ![req_tool_call] = req_requires_drain], !.host_phase = "NEED_FLUSH", !.pending_host_tools = Append(state.pending_host_tools, req_tool_call), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ sf_flush_host_barrier_wake' = TRUE
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     \E req_requires_drain \in BOOLEAN :
     /\ (Len(state.pending_host_tools) < 2)
     /\ (state.slots[req_tool_call] = 0)
     /\ Len(state.pending_host_tools) < MaxPendingHostTools
     /\ (Len(Append(state.pending_host_tools, req_tool_call)) = 1)
     /\ ~(req_requires_drain)
     /\ state' = CanonicalizeState([state EXCEPT !.drain_required = [state.drain_required EXCEPT ![req_tool_call] = req_requires_drain], !.flushed = TRUE, !.host_phase = "READY_TO_EXEC", !.pending_host_tools = Append(state.pending_host_tools, req_tool_call), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ sf_run_host_tool_wake' = TRUE
     /\ UNCHANGED sf_run_host_tool_arg
  \/ \E req_tool_call \in ToolCalls :
     \E req_requires_drain \in BOOLEAN :
     /\ (Len(state.pending_host_tools) < 2)
     /\ (state.slots[req_tool_call] = 0)
     /\ Len(state.pending_host_tools) < MaxPendingHostTools
     /\ ~((Len(Append(state.pending_host_tools, req_tool_call)) = 1))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_required = [state.drain_required EXCEPT ![req_tool_call] = req_requires_drain], !.pending_host_tools = Append(state.pending_host_tools, req_tool_call), !.slots = [state.slots EXCEPT ![req_tool_call] = ClampMaxSlots(1)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg

Stage0_OnFlushHostBarrier ==
  /\ sf_flush_host_barrier_pc = "IDLE"
  /\ sf_flush_host_barrier_wake = TRUE
  /\ (state.host_phase = "NEED_FLUSH")
  /\ (Len(state.pending_host_tools) > 0)
  /\ sf_flush_host_barrier_arg' = "none"
  /\ sf_flush_host_barrier_wake' = FALSE
  /\ sf_flush_host_barrier_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_run_host_tool_pc
  /\ UNCHANGED sf_run_host_tool_wake
  /\ UNCHANGED sf_run_host_tool_arg

OnFlushHostBarrier_Resume ==
  \/ /\ (ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})) > 0)
     /\ (Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0)
     /\ state.drain_required[Head(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)))]
     /\ sf_flush_host_barrier_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]], !.flushed = TRUE, !.host_phase = "NEED_FLUSH", !.in_flight_non_host = ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})), !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [call \in ToolCalls |-> IF (((((state.slots[call] = 2) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) /\ (Head(state.pending_host_tools) # call)) THEN ClampMaxSlots(0) ELSE state.slots[call]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_flush_host_barrier_pc' = "IDLE"
     /\ sf_flush_host_barrier_wake' = TRUE
     /\ sf_flush_host_barrier_arg' = "none"
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ /\ (ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})) > 0)
     /\ (Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0)
     /\ ~(state.drain_required[Head(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)))])
     /\ sf_flush_host_barrier_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]], !.flushed = TRUE, !.host_phase = "READY_TO_EXEC", !.in_flight_non_host = ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})), !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [call \in ToolCalls |-> IF (((((state.slots[call] = 2) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) /\ (Head(state.pending_host_tools) # call)) THEN ClampMaxSlots(0) ELSE state.slots[call]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_flush_host_barrier_pc' = "IDLE"
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ sf_flush_host_barrier_arg' = "none"
     /\ UNCHANGED sf_run_host_tool_pc
     /\ sf_run_host_tool_wake' = TRUE
     /\ UNCHANGED sf_run_host_tool_arg
  \/ /\ (ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})) > 0)
     /\ ~((Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0))
     /\ sf_flush_host_barrier_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]], !.flushed = TRUE, !.host_phase = "IDLE", !.in_flight_non_host = ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})), !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [call \in ToolCalls |-> IF (((((state.slots[call] = 2) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) /\ (Head(state.pending_host_tools) # call)) THEN ClampMaxSlots(0) ELSE state.slots[call]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_flush_host_barrier_pc' = "IDLE"
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ sf_flush_host_barrier_arg' = "none"
     /\ UNCHANGED sf_run_host_tool_pc
     /\ UNCHANGED sf_run_host_tool_wake
     /\ UNCHANGED sf_run_host_tool_arg
  \/ /\ ~((ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})) > 0))
     /\ sf_flush_host_barrier_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.accounted = [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]], !.flushed = TRUE, !.host_phase = "READY_TO_EXEC", !.in_flight_non_host = ClampMaxInFlightNonHost(Cardinality({tlaTrueKey \in ToolCalls : [call \in ToolCalls |-> IF ((((state.accounted[call] /\ (state.slots[call] = 2)) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) THEN FALSE ELSE state.accounted[call]][tlaTrueKey]})), !.slots = [call \in ToolCalls |-> IF (((((state.slots[call] = 2) /\ state.expects_stream[call]) /\ ~(state.stream_started[call])) /\ (state.approved_steps[call] < state.model_step_seq)) /\ (Head(state.pending_host_tools) # call)) THEN ClampMaxSlots(0) ELSE state.slots[call]]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_flush_host_barrier_pc' = "IDLE"
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ sf_flush_host_barrier_arg' = "none"
     /\ UNCHANGED sf_run_host_tool_pc
     /\ sf_run_host_tool_wake' = TRUE
     /\ UNCHANGED sf_run_host_tool_arg

Stage0_OnRunHostTool ==
  /\ sf_run_host_tool_pc = "IDLE"
  /\ sf_run_host_tool_wake = TRUE
  /\ (state.host_phase = "READY_TO_EXEC")
  /\ (Len(state.pending_host_tools) > 0)
  /\ sf_run_host_tool_arg' = "none"
  /\ sf_run_host_tool_wake' = FALSE
  /\ sf_run_host_tool_pc' = "WAIT_1"
  /\ state' = CanonicalizeState(state, probes, reminders)
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_flush_host_barrier_pc
  /\ UNCHANGED sf_flush_host_barrier_wake
  /\ UNCHANGED sf_flush_host_barrier_arg

OnRunHostTool_Resume ==
  \/ /\ (state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0))
     /\ (Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0)
     /\ state.drain_required[Head(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)))]
     /\ sf_run_host_tool_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.handoff_preempted = TRUE, !.host_executed = TRUE, !.host_phase = "NEED_FLUSH", !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [state.slots EXCEPT ![Head(state.pending_host_tools)] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_run_host_tool_pc' = "IDLE"
     /\ UNCHANGED sf_run_host_tool_wake
     /\ sf_run_host_tool_arg' = "none"
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ sf_flush_host_barrier_wake' = TRUE
     /\ UNCHANGED sf_flush_host_barrier_arg
  \/ /\ (state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0))
     /\ (Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0)
     /\ ~(state.drain_required[Head(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)))])
     /\ sf_run_host_tool_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.handoff_preempted = TRUE, !.host_executed = TRUE, !.host_phase = "READY_TO_EXEC", !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [state.slots EXCEPT ![Head(state.pending_host_tools)] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_run_host_tool_pc' = "IDLE"
     /\ sf_run_host_tool_wake' = TRUE
     /\ sf_run_host_tool_arg' = "none"
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
  \/ /\ (state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0))
     /\ ~((Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0))
     /\ sf_run_host_tool_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.handoff_preempted = TRUE, !.host_executed = TRUE, !.host_phase = "IDLE", !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [state.slots EXCEPT ![Head(state.pending_host_tools)] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_run_host_tool_pc' = "IDLE"
     /\ UNCHANGED sf_run_host_tool_wake
     /\ sf_run_host_tool_arg' = "none"
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
  \/ /\ ~((state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0)))
     /\ (Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0)
     /\ state.drain_required[Head(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)))]
     /\ sf_run_host_tool_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.host_executed = TRUE, !.host_phase = "NEED_FLUSH", !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [state.slots EXCEPT ![Head(state.pending_host_tools)] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_run_host_tool_pc' = "IDLE"
     /\ UNCHANGED sf_run_host_tool_wake
     /\ sf_run_host_tool_arg' = "none"
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ sf_flush_host_barrier_wake' = TRUE
     /\ UNCHANGED sf_flush_host_barrier_arg
  \/ /\ ~((state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0)))
     /\ (Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0)
     /\ ~(state.drain_required[Head(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)))])
     /\ sf_run_host_tool_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.host_executed = TRUE, !.host_phase = "READY_TO_EXEC", !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [state.slots EXCEPT ![Head(state.pending_host_tools)] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_run_host_tool_pc' = "IDLE"
     /\ sf_run_host_tool_wake' = TRUE
     /\ sf_run_host_tool_arg' = "none"
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg
  \/ /\ ~((state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0)))
     /\ ~((Len(SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools))) > 0))
     /\ sf_run_host_tool_pc = "WAIT_1"
     /\ state' = CanonicalizeState([state EXCEPT !.host_executed = TRUE, !.host_phase = "IDLE", !.pending_host_tools = SelectSeq(state.pending_host_tools, LAMBDA x : x # Head(state.pending_host_tools)), !.slots = [state.slots EXCEPT ![Head(state.pending_host_tools)] = ClampMaxSlots(4)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
     /\ sf_run_host_tool_pc' = "IDLE"
     /\ UNCHANGED sf_run_host_tool_wake
     /\ sf_run_host_tool_arg' = "none"
     /\ UNCHANGED sf_flush_host_barrier_pc
     /\ UNCHANGED sf_flush_host_barrier_wake
     /\ UNCHANGED sf_flush_host_barrier_arg

PublishHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \notin network
  /\ network' = network \cup {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_flush_host_barrier_pc
  /\ UNCHANGED sf_flush_host_barrier_wake
  /\ UNCHANGED sf_flush_host_barrier_arg
  /\ UNCHANGED sf_run_host_tool_pc
  /\ UNCHANGED sf_run_host_tool_wake
  /\ UNCHANGED sf_run_host_tool_arg

SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)
     \/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_flush_host_barrier_pc
  /\ UNCHANGED sf_flush_host_barrier_wake
  /\ UNCHANGED sf_flush_host_barrier_arg
  /\ UNCHANGED sf_run_host_tool_pc
  /\ UNCHANGED sf_run_host_tool_wake
  /\ UNCHANGED sf_run_host_tool_arg

RetryHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \in network
  /\ network' = {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
  /\ UNCHANGED sf_flush_host_barrier_pc
  /\ UNCHANGED sf_flush_host_barrier_wake
  /\ UNCHANGED sf_flush_host_barrier_arg
  /\ UNCHANGED sf_run_host_tool_pc
  /\ UNCHANGED sf_run_host_tool_wake
  /\ UNCHANGED sf_run_host_tool_arg

Next ==
  \/ OnObservePre
  \/ OnObserveStreamStart
  \/ OnObserveStreamComplete
  \/ OnObservePost
  \/ OnObserveModelStep
  \/ OnTurnResult
  \/ OnAdmitHostTool
  \/ Stage0_OnFlushHostBarrier
  \/ OnFlushHostBarrier_Resume
  \/ Stage0_OnRunHostTool
  \/ OnRunHostTool_Resume
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_OnFlushHostBarrier) /\ WF_vars(OnFlushHostBarrier_Resume) /\ WF_vars(Stage0_OnRunHostTool) /\ WF_vars(OnRunHostTool_Resume)

Inv_NoReservationStealing == (state.active_reservations <= 1)

Inv_InFlightAccounting == ((((((state.accounted["call-par-a"] /\ state.accounted["call-par-b"])) => ((state.in_flight_non_host = 2))) /\ (((state.accounted["call-par-a"] /\ ~(state.accounted["call-par-b"]))) => ((state.in_flight_non_host = 1)))) /\ (((~(state.accounted["call-par-a"]) /\ state.accounted["call-par-b"])) => ((state.in_flight_non_host = 1)))) /\ (((~(state.accounted["call-par-a"]) /\ ~(state.accounted["call-par-b"]))) => ((state.in_flight_non_host = 0))))

Inv_DualObserverMonotonicDeny == ((state.deny_seen) => ((state.decision = "DENY")))

Inv_AtMostOnceQuotaCharge == (state.quota_charges <= 1)

Inv_HostToolCausalBarrier == ((state.host_executed) => (state.flushed))

Live_OrphanReclaimAndHandoffProgress == (([]((((((state.handoff_checkpoint_ready /\ (state.in_flight_non_host = 0)) /\ (state.host_phase = "READY_TO_EXEC")) /\ (Len(state.pending_host_tools) > 0))) => (<>((state.handoff_preempted \/ (state.in_flight_non_host # 0)))))) /\ []((((((((((state.host_phase = "NEED_FLUSH") /\ (Len(state.pending_host_tools) > 0)) /\ (state.slots["call-par-a"] = 2)) /\ state.expects_stream["call-par-a"]) /\ ~(state.stream_started["call-par-a"])) /\ (state.approved_steps["call-par-a"] < state.model_step_seq)) /\ (Head(state.pending_host_tools) # "call-par-a"))) => (<>((state.slots["call-par-a"] # 2)))))) /\ []((((((((((state.host_phase = "NEED_FLUSH") /\ (Len(state.pending_host_tools) > 0)) /\ (state.slots["call-par-b"] = 2)) /\ state.expects_stream["call-par-b"]) /\ ~(state.stream_started["call-par-b"])) /\ (state.approved_steps["call-par-b"] < state.model_step_seq)) /\ (Head(state.pending_host_tools) # "call-par-b"))) => (<>((state.slots["call-par-b"] # 2))))))

Live_FlushHostBarrierProgress ==
  []((((state.host_phase = "NEED_FLUSH") /\ (Len(state.pending_host_tools) > 0)) /\ sf_flush_host_barrier_pc = "IDLE") => <>(sf_flush_host_barrier_pc # "IDLE" \/ ~((state.host_phase = "NEED_FLUSH") /\ (Len(state.pending_host_tools) > 0))))

Live_RunHostToolProgress ==
  []((((state.host_phase = "READY_TO_EXEC") /\ (Len(state.pending_host_tools) > 0)) /\ sf_run_host_tool_pc = "IDLE") => <>(sf_run_host_tool_pc # "IDLE" \/ ~((state.host_phase = "READY_TO_EXEC") /\ (Len(state.pending_host_tools) > 0))))

====
