---------------------------- MODULE MergeRework -----------------------------
EXTENDS Integers

CONSTANT DefaultMaxReworks
VARIABLE state

(* L3: RunActor receives a terminal result for a QC-passed source candidate.
   Index reworks by <<merge node, source worker>> within one merge epoch.
   Each run exercises two pairs sharing either a merge or a source. SHA and
   report comparisons use one baseline and one alternative per field. Git,
   checkout preparation, and transport are abstracted away; dispatch models
   consuming the durable advance and getting a QC-passed candidate again. *)
PairSets == {{<<1, 1>>, <<1, 2>>}, {<<1, 1>>, <<2, 1>>}}
NoPair == <<0, 0>>
NoGate == <<0, 0, 0>>
GateKeys == {<<1, 1, 1>>, <<2, 1, 1>>, <<1, 2, 1>>, <<1, 1, 2>>}
Phases == {"Ready", "Rework", "Merged"}
Dispositions == {"None", "Rework", "Circuit", "Budget"}
NoReport == [pair |-> NoPair, before |-> 0, key |-> NoGate, previous |-> NoGate,
             repeat |-> FALSE, atLimit |-> FALSE]

Init ==
    \E pairs \in PairSets, budget \in 0..DefaultMaxReworks :
      state = [pairs |-> pairs, maxReworks |-> budget,
               counts |-> [p \in pairs |-> 0], history |-> [p \in pairs |-> NoGate],
               phases |-> [p \in pairs |-> "Ready"], failedMerge |-> 0,
               disposition |-> "None", report |-> NoReport, replayed |-> FALSE]

Exhausted(pair) == state.counts[pair] >= state.maxReworks
Repeated(pair, key) == key # NoGate /\ state.history[pair] = key

(* report is an independent observation of the inputs to the reducer; the
   invariants compare the disposition, phase, and counter to those inputs. *)
ApplyFailure(pair, key) ==
    LET repeated == Repeated(pair, key)
        disposition == IF repeated THEN "Circuit"
                       ELSE IF Exhausted(pair) THEN "Budget" ELSE "Rework"
    IN state' = [state EXCEPT
                  !.disposition = disposition,
                  !.report = [pair |-> pair, before |-> state.counts[pair], key |-> key,
                              previous |-> state.history[pair], repeat |-> Repeated(pair, key),
                              atLimit |-> state.counts[pair] >= state.maxReworks],
                  !.replayed = FALSE,
                  !.failedMerge = IF disposition = "Rework" THEN 0 ELSE pair[1],
                  !.counts[pair] = IF disposition = "Rework" THEN @ + 1 ELSE @,
                  !.phases[pair] = IF disposition = "Rework" THEN "Rework" ELSE @,
                  !.history[pair] = IF disposition = "Rework" THEN key ELSE @]

ReportConflict ==
    /\ state.failedMerge = 0
    /\ \E p \in state.pairs : state.phases[p] = "Ready" /\ ApplyFailure(p, NoGate)

ReportGateFailure ==
    /\ state.failedMerge = 0
    /\ \E p \in state.pairs, key \in GateKeys :
          state.phases[p] = "Ready" /\ ApplyFailure(p, key)

(* Replay of the same receipt is not a new gate outcome. *)
ReplayResult ==
    /\ state.disposition # "None" /\ ~state.replayed
    /\ state' = [state EXCEPT !.replayed = TRUE]

DispatchWorker ==
    /\ state.failedMerge = 0
    /\ \E p \in state.pairs :
          /\ state.phases[p] = "Rework"
          /\ state' = [state EXCEPT !.phases[p] = "Ready", !.report = NoReport,
                       !.disposition = "None", !.replayed = FALSE]

MergeSuccess ==
    /\ state.failedMerge = 0
    /\ \E p \in state.pairs :
          /\ state.phases[p] = "Ready"
          /\ state' = [state EXCEPT !.phases[p] = "Merged", !.history[p] = NoGate,
                       !.report = NoReport, !.disposition = "None", !.replayed = FALSE]

Next ==
    \/ ReportConflict
    \/ ReportGateFailure
    \/ ReplayResult
    \/ DispatchWorker
    \/ MergeSuccess
    \/ /\ (state.failedMerge # 0 \/ \A p \in state.pairs : state.phases[p] = "Merged")
       /\ UNCHANGED state

Spec == Init /\ [][Next]_state

TypeOK ==
    /\ state.pairs \in PairSets
    /\ state.maxReworks \in 0..DefaultMaxReworks
    /\ state.counts \in [state.pairs -> Nat]
    /\ state.history \in [state.pairs -> GateKeys \cup {NoGate}]
    /\ state.phases \in [state.pairs -> Phases]
    /\ state.failedMerge \in {0, 1, 2}
    /\ state.disposition \in Dispositions
    /\ state.report \in [pair : state.pairs \cup {NoPair}, before : Nat,
                          key : GateKeys \cup {NoGate}, previous : GateKeys \cup {NoGate},
                          repeat : BOOLEAN, atLimit : BOOLEAN]
    /\ state.replayed \in BOOLEAN

TerminalFailure(pair) == state.failedMerge = pair[1] /\ state.phases[pair] # "Rework"

BoundedMergeRework ==
    /\ \A p \in state.pairs : state.counts[p] <= state.maxReworks
    /\ (state.report.atLimit =>
          /\ TerminalFailure(state.report.pair)
          /\ state.counts[state.report.pair] = state.report.before)

RepeatedIdenticalGateFailureCircuits ==
    state.report.repeat =>
      /\ state.disposition = "Circuit"
      /\ TerminalFailure(state.report.pair)
      /\ state.counts[state.report.pair] = state.report.before

(* Negated witnesses, checked individually by the Go formal suite. *)
NoDefaultBudgetExhaustion ==
    ~(state.disposition = "Budget" /\ state.maxReworks = DefaultMaxReworks /\ state.report.key = NoGate)
NoZeroBudgetFailure == ~(state.disposition = "Budget" /\ state.maxReworks = 0)
NoGateCircuit == ~(state.disposition = "Circuit" /\ state.report.before = 1)
NoReplayAtCircuit == ~(state.disposition = "Circuit" /\ state.replayed)
NoTwoPairsReworked == ~\A p \in state.pairs : state.counts[p] > 0
NoChangedGateRetried ==
    ~(state.disposition = "Rework" /\ state.report.key # NoGate /\ state.report.previous # NoGate
        /\ state.report.key # state.report.previous)
=============================================================================
