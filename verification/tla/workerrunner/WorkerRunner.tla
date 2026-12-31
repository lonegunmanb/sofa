---------------------------- MODULE WorkerRunner ----------------------------
EXTENDS Integers, FiniteSets

CONSTANT MaxQCRounds
VARIABLE state

(* One node, two immutable commits, one decision card, no writable scope
   reset. checked is independent gatekeeper history; credentials is usable
   evidence. checkpoint abstracts the latest valid durable record (including
   its same-SHA lineage); an unsaved Work change does not replace that record.
   The new-blocker delta means one blocker admitted by the Go ledger, after
   its delta and quota filters. Nits and failed tool calls are abstracted away. *)
Commits == {1, 2}
Changes == SUBSET {"new blocker", "repair hint", "summary"}
Decisions == {"none", "pending", "answered"}
Phases == {"Work", "Gatekeeper", "QC", "ReviseTriage", "ResolveRevise",
           "QCNegotiation", "DecisionPaused", "Approved", "Failed", "Exhausted", "Published", "Rejected"}
Terminal == {"Approved", "Published", "Rejected"}

Init ==
    \E budget \in 1..MaxQCRounds :
      state = [phase |-> "Work", active |-> 1, checkpoint |-> 0, checkpointAtFirstPass |-> 0, published |-> 0,
               checked |-> {}, credentials |-> {}, budget |-> budget, round |-> 1,
               changes |-> {}, triaged |-> FALSE, openBlockers |-> 0,
               allDowngraded |-> FALSE, decision |-> "none", override |-> FALSE]

EditWork ==
    /\ state.phase = "Work" /\ state.active = 1
    /\ state' = [state EXCEPT !.active = 2]

SaveCheckpoint ==
    /\ state.phase = "Work" /\ state.checkpoint # state.active
    /\ state' = [state EXCEPT !.checkpoint = state.active]

Work ==
    /\ state.phase = "Work"
    /\ state' = [state EXCEPT !.phase = "Gatekeeper"]

ResumeWorkFails ==
    /\ state.phase = "Work" /\ state.decision = "answered"
    /\ state' = [state EXCEPT !.phase = "Failed"]

GatekeeperPass ==
    /\ state.phase = "Gatekeeper"
    /\ state' = [state EXCEPT !.phase = "QC", !.checked = @ \cup {state.active},
                  !.credentials = @ \cup {state.active},
                  !.checkpointAtFirstPass = IF state.round = 1 THEN state.checkpoint ELSE @]

GatekeeperFail ==
    /\ state.phase = "Gatekeeper"
    /\ state' = [state EXCEPT !.phase = "Failed"]

(* Atomically resolve any remaining blockers and submit a valid pass. *)
QCApprove ==
    /\ state.phase = "QC"
    /\ state' = [state EXCEPT !.phase = "Approved", !.openBlockers = 0]

(* Default freeze-after round is max(1, budget - 1). Frozen rounds reject
   new blockers and hint edits, and ignore a change to only the summary. *)
Frozen == state.round > (IF state.budget = 1 THEN 1 ELSE state.budget - 1)
TriageEligible(delta) == ~Frozen /\ delta # {}

QCRevise ==
    /\ state.phase = "QC"
    /\ \E delta \in Changes :
         /\ state.round = 1 => delta = {"new blocker"}
         /\ Frozen => delta \subseteq {"summary"}
         /\ state' = [state EXCEPT !.changes = delta,
                       !.openBlockers = IF "new blocker" \in delta THEN @ + 1 ELSE @,
                       !.phase = IF TriageEligible(delta) THEN "ReviseTriage" ELSE "ResolveRevise"]

ReviseTriage ==
    /\ state.phase = "ReviseTriage"
    /\ \E remaining \in 0..state.openBlockers :
         state' = [state EXCEPT !.phase = "ResolveRevise", !.triaged = TRUE,
                   !.openBlockers = remaining, !.allDowngraded = (remaining = 0)]

FinishRevise ==
    /\ state.phase = "ResolveRevise"
    /\ IF state.openBlockers = 0
          THEN state' = [state EXCEPT !.phase = "Approved"]
          ELSE IF state.round = state.budget
                  THEN state' = [state EXCEPT !.phase = "Exhausted"]
                  ELSE state' = [state EXCEPT !.phase = "QCNegotiation"]

NextRound ==
    /\ state.phase = "QCNegotiation"
    /\ state' = [state EXCEPT !.phase = "Work", !.round = @ + 1,
                  !.changes = {}, !.triaged = FALSE]

DecisionPause ==
    /\ state.phase = "QCNegotiation" /\ state.decision = "none"
    /\ state' = [state EXCEPT !.phase = "DecisionPaused", !.decision = "pending",
                  !.checkpoint = state.active]

DecisionResume ==
    /\ state.phase = "DecisionPaused"
    /\ state' = [state EXCEPT !.phase = "Work", !.decision = "answered",
                  !.changes = {}, !.triaged = FALSE,
                  !.round = @ + 1, !.credentials = @]

ForceSucceed ==
    /\ state.phase \in {"Failed", "Exhausted"}
    /\ \E allow \in BOOLEAN :
         LET publish == state.checkpoint # 0 /\ (allow \/ state.checkpoint \in state.credentials)
         IN state' = [state EXCEPT !.override = allow,
                      !.phase = IF publish THEN "Published" ELSE "Rejected",
                      !.published = IF publish THEN state.checkpoint ELSE 0]

Next ==
    \/ EditWork \/ SaveCheckpoint \/ Work \/ ResumeWorkFails \/ GatekeeperPass \/ GatekeeperFail
    \/ QCApprove \/ QCRevise \/ ReviseTriage \/ FinishRevise \/ NextRound \/ DecisionPause \/ DecisionResume \/ ForceSucceed
    \/ /\ state.phase \in Terminal
       /\ UNCHANGED state

Spec == Init /\ [][Next]_state

TypeOK ==
    /\ state \in [phase : Phases, active : Commits, checkpoint : Commits \cup {0},
                   checkpointAtFirstPass : Commits \cup {0}, published : Commits \cup {0}, checked : SUBSET Commits, credentials : SUBSET Commits,
                   budget : 1..MaxQCRounds, round : 1..MaxQCRounds, changes : Changes, triaged : BOOLEAN,
                   openBlockers : 0..MaxQCRounds, allDowngraded : BOOLEAN, decision : Decisions, override : BOOLEAN]
    /\ state.round <= state.budget

GatekeeperVerifiedStickyPerCommit == state.checked \subseteq state.credentials

EveryChangedRationaleTriaged ==
    (TriageEligible(state.changes) /\ state.phase # "ReviseTriage") => state.triaged

AllDowngradedNeverExhausts ==
    state.allDowngraded => state.phase \in {"ResolveRevise", "Approved"}

ForceSucceedNeverPublishesUncheckedDiff ==
    state.phase = "Published" =>
      /\ state.published = state.checkpoint
      /\ ~state.override => state.published \in state.checked

(* TLC checks each witness's negation and returns a trace to the reachable state. *)
NoSameCommitForceAfterResume ==
    ~(state.phase = "Published" /\ state.published = 1 /\ state.active = 1
      /\ state.decision = "answered" /\ state.round = 2 /\ state.checked = {1} /\ ~state.override)
NoNewBlockerTriage ==
    ~(state.round = 2 /\ state.phase = "ResolveRevise" /\ state.changes = {"new blocker"} /\ state.triaged)
NoRepairHintTriage ==
    ~(state.round = 2 /\ state.phase = "ResolveRevise" /\ state.changes = {"repair hint"} /\ state.triaged)
NoChangedSummaryTriage ==
    ~(state.round = 2 /\ state.phase = "ResolveRevise" /\ state.changes = {"summary"} /\ state.triaged)
NoFrozenChangedSummaryExhausted ==
    ~(state.phase = "Exhausted" /\ state.budget = 2 /\ state.round = 2 /\ state.decision = "answered"
      /\ state.changes = {"summary"} /\ ~state.triaged)
NoUnchangedReviseExhausted ==
    ~(state.phase = "Exhausted" /\ state.round > 1 /\ state.changes = {} /\ ~state.triaged)
NoFinalRoundDowngradeApproval ==
    ~(state.phase = "Approved" /\ state.round = state.budget /\ state.allDowngraded)
NoUncheckpointedDiffPublishesA ==
    ~(state.phase = "Published" /\ state.active = 2 /\ state.published = 1 /\ state.checked = {1}
      /\ state.decision = "none" /\ state.checkpointAtFirstPass = 1 /\ ~state.override)
NoCheckpointedDiffRejected ==
    ~(state.phase = "Rejected" /\ state.checkpoint = 2 /\ state.checked = {1}
      /\ state.checkpointAtFirstPass = 1 /\ ~state.override)
NoCheckpointedDiffOverridden ==
    ~(state.phase = "Published" /\ state.published = 2 /\ state.checked = {1}
      /\ state.checkpointAtFirstPass = 1 /\ state.override)
=============================================================================
