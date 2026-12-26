---- MODULE TaskWorker ----
EXTENDS Naturals, Sequences, FiniteSets

Keys == {"a1", "a2"}
NewProcessIDs == {"p2"}
ProcessIDs == {"p1", "p2"}

MaxOutbox == 3
MaxActiveCount == 2
MaxCompletedOrder == 2
MaxExecCount == 2
MaxLedgerLimit == 2
MaxMaxConcurrency == 1
MaxSlotPhase == 2

ClampMaxActiveCount(v) == IF v <= MaxActiveCount THEN v ELSE MaxActiveCount
ClampMaxExecCount(v) == IF v <= MaxExecCount THEN v ELSE MaxExecCount
ClampMaxLedgerLimit(v) == IF v <= MaxLedgerLimit THEN v ELSE MaxLedgerLimit
ClampMaxMaxConcurrency(v) == IF v <= MaxMaxConcurrency THEN v ELSE MaxMaxConcurrency
ClampMaxSlotPhase(v) == IF v <= MaxSlotPhase THEN v ELSE MaxSlotPhase

MessageSet == {}

ReminderSet == [name : {}, epoch : 0..0]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [initialized : BOOLEAN, draining : BOOLEAN, current_process : {"none", "p1", "p2"}, max_concurrency : 0..MaxMaxConcurrency, active_count : 0..MaxActiveCount, slot_phase : [Keys -> 0..MaxSlotPhase], slot_owner : [Keys -> {"none", "p1", "p2"}], slot_aborted : [Keys -> BOOLEAN], slot_paused : [Keys -> BOOLEAN], drain_entry_active : [Keys -> BOOLEAN], drain_explicit_abort : [Keys -> BOOLEAN], completed : [Keys -> BOOLEAN], completed_owner : [Keys -> {"none", "p1", "p2"}], exec_count : [Keys -> 0..MaxExecCount], ledger_limit : 0..MaxLedgerLimit, completed_order : Seq(Keys)]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [initialized |-> FALSE, draining |-> FALSE, current_process |-> "none", max_concurrency |-> 0, active_count |-> 0, slot_phase |-> [k \in Keys |-> 0], slot_owner |-> [k \in Keys |-> "none"], slot_aborted |-> [k \in Keys |-> FALSE], slot_paused |-> [k \in Keys |-> FALSE], drain_entry_active |-> [k \in Keys |-> FALSE], drain_explicit_abort |-> [k \in Keys |-> FALSE], completed |-> [k \in Keys |-> FALSE], completed_owner |-> [k \in Keys |-> "none"], exec_count |-> [k \in Keys |-> 0], ledger_limit |-> 0, completed_order |-> <<>>]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

OnInit ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_ledger_limit \in 0..MaxLedgerLimit :
     /\ ((~(state.initialized) /\ (req_process_id # "")) /\ (req_max_concurrency > 0))
     /\ (req_ledger_limit > 0)
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount(0), !.completed_order = <<>>, !.current_process = req_process_id, !.initialized = TRUE, !.ledger_limit = ClampMaxLedgerLimit(req_ledger_limit), !.max_concurrency = ClampMaxMaxConcurrency(req_max_concurrency)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_ledger_limit \in 0..MaxLedgerLimit :
     /\ ((~(state.initialized) /\ (req_process_id # "")) /\ (req_max_concurrency > 0))
     /\ ~((req_ledger_limit > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount(0), !.completed_order = <<>>, !.current_process = req_process_id, !.initialized = TRUE, !.ledger_limit = ClampMaxLedgerLimit(4096), !.max_concurrency = ClampMaxMaxConcurrency(req_max_concurrency)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_ledger_limit \in 0..MaxLedgerLimit :
     /\ ~(((~(state.initialized) /\ (req_process_id # "")) /\ (req_max_concurrency > 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_max_concurrency \in 0..MaxMaxConcurrency :
     \E req_ledger_limit \in 0..MaxLedgerLimit :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnBeginReserve ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ (((((((state.initialized /\ ~(state.draining)) /\ (req_process_id = state.current_process)) /\ (req_key # "")) /\ (state.slot_phase[req_key] = 0)) /\ ~(state.completed[req_key])) /\ (state.exec_count[req_key] = 0)) /\ (state.active_count < state.max_concurrency))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count + 1)), !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = req_process_id], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(1)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~((((((((state.initialized /\ ~(state.draining)) /\ (req_process_id = state.current_process)) /\ (req_key # "")) /\ (state.slot_phase[req_key] = 0)) /\ ~(state.completed[req_key])) /\ (state.exec_count[req_key] = 0)) /\ (state.active_count < state.max_concurrency)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnBeginShutdown ==
  \/ /\ (state.initialized /\ ~(state.draining))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_entry_active = [k \in Keys |-> IF (state.slot_phase[k] # 0) THEN TRUE ELSE state.drain_entry_active[k]], !.draining = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ ~((state.initialized /\ ~(state.draining)))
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

OnCommitLaunch ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ (((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ ~(state.slot_aborted[req_key])) /\ ~(state.completed[req_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.exec_count = [state.exec_count EXCEPT ![req_key] = ClampMaxExecCount((state.exec_count[req_key] + 1))], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(2)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~((((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ ~(state.slot_aborted[req_key])) /\ ~(state.completed[req_key])))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ (((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ state.slot_aborted[req_key]) /\ (state.active_count > 0))
     /\ ~(state.completed[req_key])
     /\ ((Len(state.completed_order) >= state.ledger_limit) /\ (Len(state.completed_order) > 0))
     /\ Len(SelectSeq(state.completed_order, LAMBDA x : x # Head(state.completed_order))) < MaxCompletedOrder
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.completed = [[state.completed EXCEPT ![Head(state.completed_order)] = FALSE] EXCEPT ![req_key] = TRUE], !.completed_order = Append(SelectSeq(state.completed_order, LAMBDA x : x # Head(state.completed_order)), req_key), !.completed_owner = [[state.completed_owner EXCEPT ![Head(state.completed_order)] = "none"] EXCEPT ![req_key] = req_process_id], !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ (((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ state.slot_aborted[req_key]) /\ (state.active_count > 0))
     /\ ~(state.completed[req_key])
     /\ ~(((Len(state.completed_order) >= state.ledger_limit) /\ (Len(state.completed_order) > 0)))
     /\ Len(state.completed_order) < MaxCompletedOrder
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.completed = [state.completed EXCEPT ![req_key] = TRUE], !.completed_order = Append(state.completed_order, req_key), !.completed_owner = [state.completed_owner EXCEPT ![req_key] = req_process_id], !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ (((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ state.slot_aborted[req_key]) /\ (state.active_count > 0))
     /\ ~(~(state.completed[req_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.completed = [state.completed EXCEPT ![req_key] = TRUE], !.completed_owner = [state.completed_owner EXCEPT ![req_key] = req_process_id], !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~((((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ state.slot_aborted[req_key]) /\ (state.active_count > 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnRollbackReserve ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~(((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 1)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnRequestAbort ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (((req_process_id = "") \/ (req_process_id = state.current_process)))) /\ (req_key # "")) /\ (state.slot_phase[req_key] # 0)) /\ (state.slot_owner[req_key] = state.current_process))
     /\ state' = CanonicalizeState([state EXCEPT !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = TRUE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~(((((state.initialized /\ (((req_process_id = "") \/ (req_process_id = state.current_process)))) /\ (req_key # "")) /\ (state.slot_phase[req_key] # 0)) /\ (state.slot_owner[req_key] = state.current_process)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnRequestPause ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (((req_process_id = "") \/ (req_process_id = state.current_process)))) /\ (req_key # "")) /\ (state.slot_phase[req_key] # 0)) /\ (state.slot_owner[req_key] = state.current_process))
     /\ state' = CanonicalizeState([state EXCEPT !.slot_paused = [state.slot_paused EXCEPT ![req_key] = TRUE]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~(((((state.initialized /\ (((req_process_id = "") \/ (req_process_id = state.current_process)))) /\ (req_key # "")) /\ (state.slot_phase[req_key] # 0)) /\ (state.slot_owner[req_key] = state.current_process)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnSettleActive ==
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0))
     /\ ~(state.completed[req_key])
     /\ ((Len(state.completed_order) >= state.ledger_limit) /\ (Len(state.completed_order) > 0))
     /\ Len(SelectSeq(state.completed_order, LAMBDA x : x # Head(state.completed_order))) < MaxCompletedOrder
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.completed = [[state.completed EXCEPT ![Head(state.completed_order)] = FALSE] EXCEPT ![req_key] = TRUE], !.completed_order = Append(SelectSeq(state.completed_order, LAMBDA x : x # Head(state.completed_order)), req_key), !.completed_owner = [[state.completed_owner EXCEPT ![Head(state.completed_order)] = "none"] EXCEPT ![req_key] = req_process_id], !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0))
     /\ ~(state.completed[req_key])
     /\ ~(((Len(state.completed_order) >= state.ledger_limit) /\ (Len(state.completed_order) > 0)))
     /\ Len(state.completed_order) < MaxCompletedOrder
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.completed = [state.completed EXCEPT ![req_key] = TRUE], !.completed_order = Append(state.completed_order, req_key), !.completed_owner = [state.completed_owner EXCEPT ![req_key] = req_process_id], !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0))
     /\ ~(~(state.completed[req_key]))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.completed = [state.completed EXCEPT ![req_key] = TRUE], !.completed_owner = [state.completed_owner EXCEPT ![req_key] = req_process_id], !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~(((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.exec_count = [state.exec_count EXCEPT ![req_key] = ClampMaxExecCount(0)], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~(((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount((state.active_count - 1)), !.drain_entry_active = [state.drain_entry_active EXCEPT ![req_key] = FALSE], !.drain_explicit_abort = [state.drain_explicit_abort EXCEPT ![req_key] = FALSE], !.exec_count = [state.exec_count EXCEPT ![req_key] = ClampMaxExecCount(0)], !.slot_aborted = [state.slot_aborted EXCEPT ![req_key] = FALSE], !.slot_owner = [state.slot_owner EXCEPT ![req_key] = "none"], !.slot_paused = [state.slot_paused EXCEPT ![req_key] = FALSE], !.slot_phase = [state.slot_phase EXCEPT ![req_key] = ClampMaxSlotPhase(0)]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ ~(((((state.initialized /\ (req_process_id = state.current_process)) /\ (state.slot_phase[req_key] = 2)) /\ (state.slot_owner[req_key] = req_process_id)) /\ (state.active_count > 0)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_process_id \in ProcessIDs :
     \E req_key \in Keys :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnSelfFenceRotate ==
  \/ \E req_new_process_id \in NewProcessIDs :
     /\ ((state.initialized /\ (req_new_process_id # "")) /\ (req_new_process_id # state.current_process))
     /\ state' = CanonicalizeState([state EXCEPT !.active_count = ClampMaxActiveCount(0), !.completed = [k \in Keys |-> FALSE], !.completed_order = <<>>, !.completed_owner = [k \in Keys |-> "none"], !.current_process = req_new_process_id, !.drain_entry_active = [k \in Keys |-> FALSE], !.drain_explicit_abort = [k \in Keys |-> FALSE], !.exec_count = [k \in Keys |-> 0], !.slot_aborted = [k \in Keys |-> FALSE], !.slot_owner = [k \in Keys |-> "none"], !.slot_paused = [k \in Keys |-> FALSE], !.slot_phase = [k \in Keys |-> 0]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_new_process_id \in NewProcessIDs :
     /\ ~(((state.initialized /\ (req_new_process_id # "")) /\ (req_new_process_id # state.current_process)))
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_new_process_id \in NewProcessIDs :
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnCheckPing ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnRecordPauseCheckpoint ==
  \/ /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnCheckDecisionTarget ==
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
  \/ OnInit
  \/ OnBeginReserve
  \/ OnBeginShutdown
  \/ OnCommitLaunch
  \/ OnRollbackReserve
  \/ OnRequestAbort
  \/ OnRequestPause
  \/ OnSettleActive
  \/ OnSelfFenceRotate
  \/ OnCheckPing
  \/ OnRecordPauseCheckpoint
  \/ OnCheckDecisionTarget
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars

Inv_StaleProcessNeverAdmitted == ((((state.slot_phase["a1"] # 0)) => ((state.initialized /\ (state.slot_owner["a1"] = state.current_process)))) /\ (((state.slot_phase["a2"] # 0)) => ((state.initialized /\ (state.slot_owner["a2"] = state.current_process)))))

Inv_AtMostOncePerProcessAttempt == ((state.exec_count["a1"] <= 1) /\ (state.exec_count["a2"] <= 1))

Inv_CapacityNeverExceeded == (((((state.active_count <= state.max_concurrency) /\ ((((state.slot_phase["a1"] # 0) /\ (state.slot_phase["a2"] # 0))) => ((state.active_count = 2)))) /\ ((((state.slot_phase["a1"] # 0) /\ (state.slot_phase["a2"] = 0))) => ((state.active_count = 1)))) /\ ((((state.slot_phase["a1"] = 0) /\ (state.slot_phase["a2"] # 0))) => ((state.active_count = 1)))) /\ ((((state.slot_phase["a1"] = 0) /\ (state.slot_phase["a2"] = 0))) => ((state.active_count = 0))))

Inv_FencedOrRolledBackNeverCompletes == ((((~(state.initialized)) => ((((((((state.active_count = 0) /\ ~(state.completed["a1"])) /\ ~(state.completed["a2"])) /\ (state.completed_owner["a1"] = "none")) /\ (state.completed_owner["a2"] = "none")) /\ (state.exec_count["a1"] = 0)) /\ (state.exec_count["a2"] = 0)))) /\ (((state.slot_phase["a1"] = 1)) => (~(state.completed["a1"])))) /\ (((state.slot_phase["a2"] = 1)) => (~(state.completed["a2"]))))

Inv_ActiveDisjointFromCompleted == ((((state.slot_phase["a1"] # 0)) => (~(state.completed["a1"]))) /\ (((state.slot_phase["a2"] # 0)) => (~(state.completed["a2"]))))

Inv_RotatedProcessIsolated == ((((((((state.slot_phase["a1"] = 0)) => ((((state.slot_owner["a1"] = "none") /\ ~(state.slot_aborted["a1"])) /\ ~(state.slot_paused["a1"])))) /\ (((state.slot_phase["a2"] = 0)) => ((((state.slot_owner["a2"] = "none") /\ ~(state.slot_aborted["a2"])) /\ ~(state.slot_paused["a2"]))))) /\ ((state.completed["a1"]) => ((state.initialized /\ (state.completed_owner["a1"] = state.current_process))))) /\ ((~(state.completed["a1"])) => ((state.completed_owner["a1"] = "none")))) /\ ((state.completed["a2"]) => ((state.initialized /\ (state.completed_owner["a2"] = state.current_process))))) /\ ((~(state.completed["a2"])) => ((state.completed_owner["a2"] = "none"))))

Inv_CompletedRetentionBounded == (((((Len(state.completed_order) <= state.ledger_limit) /\ ((state.completed["a1"]) => ((\E i \in DOMAIN state.completed_order : state.completed_order[i] = "a1")))) /\ ((state.completed["a2"]) => ((\E i \in DOMAIN state.completed_order : state.completed_order[i] = "a2")))) /\ (((\E i \in DOMAIN state.completed_order : state.completed_order[i] = "a1")) => (state.completed["a1"]))) /\ (((\E i \in DOMAIN state.completed_order : state.completed_order[i] = "a2")) => (state.completed["a2"])))

Inv_NoNewReserveWhileDraining == ((state.draining) => ((\A qKey1 \in Keys : (((state.slot_phase[qKey1] # 1) \/ state.drain_entry_active[qKey1])))))

Inv_DrainingPreservesRunningForPause == ((state.draining) => ((\A qKey2 \in Keys : ((((state.slot_phase[qKey2] # 2) \/ ~(state.slot_aborted[qKey2])) \/ state.drain_explicit_abort[qKey2])))))

====
