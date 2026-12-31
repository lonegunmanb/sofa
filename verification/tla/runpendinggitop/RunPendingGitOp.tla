-------------------------- MODULE RunPendingGitOp ---------------------------
EXTENDS Integers

CONSTANT MaxEpoch, MaxToken
VARIABLE state

(* One source worker, its downstream merge/consumer, and one Git suspension.
   RunActor commits an intent before handing it to the dispatcher. queued is
   the out-of-turn plan snapshot and sent retains tokens the remote may replay.
   A successful callback consumes pending; a later reconcile can release work.
   SHA/ref pairs are symbolic. Upstream is the published output of a different
   worker for multi-hop sources; a single-hop source starts at the merge base.
   Checkpoint validation, leases, and Git transport are abstracted to outcomes.
   The bounds limit fresh tokens and execution epochs, not replay of callbacks. *)
Upstream == [sha |-> "upstream-sha", ref |-> "upstream-ref"]
Root == [sha |-> "root-sha", ref |-> "root-ref"]
Tips == <<[sha |-> "older-tip", ref |-> "merge-ref"],
          [sha |-> "sibling-tip", ref |-> "merge-ref"]>>
Pairs == {Upstream, Root, Tips[1], Tips[2]}
Checkpoints == 1..2

Init ==
    \E multiHop \in BOOLEAN, phase \in {"Pending", "Failed", "Succeeded"} :
      \E failedRun \in (IF phase = "Failed" THEN BOOLEAN ELSE {FALSE}) :
      state = [run |-> IF failedRun THEN "Failed" ELSE "Running", phase |-> phase,
               startedFailed |-> failedRun, epoch |-> 1, multiHop |-> multiHop,
               base |-> IF multiHop THEN Upstream ELSE Root,
               reworkBase |-> IF multiHop THEN Upstream ELSE Root,
               hops |-> 0, reworkArmed |-> FALSE,
               nextToken |-> 0, pending |-> 0, queued |-> 0, sent |-> {},
               gitKind |-> "None", rejected |-> 0,
               checkpoint |-> 0, firstAcceptance |-> 0, intentWrites |-> 0,
               retried |-> FALSE, confirmedToken |-> 0, promotionFolds |-> 0,
               forceFinalized |-> FALSE, anchorConfirmed |-> FALSE,
               workerPlan |-> FALSE, workerSent |-> FALSE, pausedDispatch |-> FALSE,
               pauseMode |-> "Running", mergeSaved |-> FALSE, mergeQueued |-> FALSE,
               mergeSent |-> FALSE, mergeAdmitted |-> FALSE, pauseViolation |-> FALSE, mergeAfterFence |-> FALSE,
               fencedGitReplyDelivered |-> FALSE, replayBeforeHandoff |-> FALSE,
               leaseExpired |-> FALSE, forceIntentPreserved |-> TRUE, oldTokenIgnoredWhileT2Owns |-> FALSE]

GitRunOpen == state.run \in {"Running", "Failed"}

ForceSucceed ==
    /\ GitRunOpen /\ state.phase = "Failed" /\ state.checkpoint = 0
    /\ \E sha \in Checkpoints :
         state' = [state EXCEPT !.checkpoint = sha, !.firstAcceptance = sha, !.intentWrites = 1]

(* The RPC returns the already accepted checkpoint even while the node is FAILED. *)
ForceSucceedRetry ==
    /\ GitRunOpen /\ state.checkpoint # 0 /\ ~state.retried
    /\ state' = [state EXCEPT !.retried = TRUE, !.checkpoint = @, !.intentWrites = @,
                    !.replayBeforeHandoff = @ \/ state.pending = 0]

PlanGitTask ==
    /\ GitRunOpen /\ state.pauseMode \in {"Running", "Cooperative"} /\ state.pending = 0 /\ state.queued = 0
    /\ state.nextToken < MaxToken
    /\ LET kind == IF state.phase = "Failed" /\ state.checkpoint # 0 /\ state.confirmedToken = 0
                   THEN "Promote"
                   ELSE IF state.run = "Running" /\ state.phase = "Pending" /\ ~state.anchorConfirmed
                        THEN "Anchor" ELSE "None"
       IN /\ kind # "None"
          /\ state' = [state EXCEPT !.nextToken = @ + 1, !.pending = state.nextToken + 1,
                       !.queued = state.nextToken + 1, !.gitKind = kind]

GitHandoffCurrent == GitRunOpen /\ state.pauseMode \in {"Running", "Cooperative"} /\ state.queued = state.pending

ExpirePromotionLease ==
    /\ state.pending # 0 /\ state.pending \in state.sent /\ state.queued = 0
    /\ state.nextToken < MaxToken /\ state.gitKind = "Promote" /\ ~state.leaseExpired
    /\ state' = [state EXCEPT !.nextToken = @ + 1, !.pending = @ + 1,
                   !.queued = state.pending + 1, !.leaseExpired = TRUE,
                   !.forceIntentPreserved = @ /\ state.checkpoint = state.firstAcceptance]

HandoffGitTask ==
    /\ state.queued # 0 /\ GitHandoffCurrent
    /\ state' = [state EXCEPT !.queued = 0, !.sent = @ \cup {state.queued},
                 !.pausedDispatch = @ \/ state.pauseMode \in {"Forced", "Parked"}]

DropStaleHandoff ==
    /\ state.queued # 0 /\ state.queued # state.pending
    /\ state' = [state EXCEPT !.queued = 0]

OnGitTaskResult ==
    /\ GitRunOpen /\ state.pending \in state.sent
    /\ \E success \in BOOLEAN :
         LET promoted == success /\ state.gitKind = "Promote" IN
         state' = [state EXCEPT !.pending = 0, !.gitKind = "None",
                    !.confirmedToken = IF promoted THEN state.pending ELSE @,
                    !.promotionFolds = IF promoted THEN @ + 1 ELSE @,
                    !.anchorConfirmed = @ \/ (success /\ state.gitKind = "Anchor")]

IgnoreStaleGitTaskResult ==
    \E token \in state.sent \ {state.pending} :
      /\ token # state.rejected
      /\ state' = [state EXCEPT !.rejected = token,
                     !.fencedGitReplyDelivered = @ \/ state.pauseMode \in {"Forced", "Parked"},
                     !.oldTokenIgnoredWhileT2Owns = @ \/ (state.leaseExpired /\ token < state.pending /\ state.confirmedToken = 0)]

FinalizeForceSucceed ==
    /\ GitRunOpen /\ state.phase = "Failed" /\ state.confirmedToken # 0
    /\ state' = [state EXCEPT !.run = "Running", !.phase = "Succeeded", !.forceFinalized = TRUE]

PlanWorkerDispatch ==
    /\ state.run = "Running" /\ state.pauseMode \in {"Running", "Cooperative"} /\ ~state.workerPlan /\ ~state.workerSent
    /\ ((state.phase = "Pending" /\ state.anchorConfirmed) \/ state.forceFinalized)
    /\ state' = [state EXCEPT !.workerPlan = TRUE]

DispatchWorker ==
    /\ state.run = "Running" /\ state.pauseMode \in {"Running", "Cooperative"} /\ state.workerPlan
    /\ state' = [state EXCEPT !.workerPlan = FALSE, !.workerSent = TRUE,
                 !.pausedDispatch = @ \/ state.pauseMode \in {"Forced", "Parked"}]

CompleteWorker ==
    /\ state.run = "Running" /\ state.phase = "Pending" /\ state.workerSent
    /\ state' = [state EXCEPT !.phase = "Succeeded"]

(* The parked transition clears ownership, leaving old messages deliverable.
   Cooperative PAUSING before that transition is outside this abstraction. *)
PauseRun ==
    /\ state.run = "Running" /\ state.pauseMode = "Running"
    /\ state' = [state EXCEPT !.run = "Running", !.pauseMode = "Cooperative"]

ForcePause ==
    /\ state.pauseMode = "Cooperative" /\ state.run = "Running"
    /\ state' = [state EXCEPT !.pauseMode = "Forced", !.pending = 0,
                   !.gitKind = "None"]

ParkPause ==
    /\ state.pauseMode \in {"Forced", "Cooperative"}
    /\ state' = [state EXCEPT !.pauseMode = "Parked", !.run = "Paused",
                   !.pending = 0, !.gitKind = "None"]

PlanMergeRecovery ==
    /\ state.pauseMode = "Cooperative" /\ ~state.mergeSaved
    /\ state' = [state EXCEPT !.mergeSaved = TRUE, !.mergeQueued = TRUE]

HandoffMergeRecovery ==
    /\ state.mergeQueued /\ state.pauseMode \in {"Running", "Cooperative"}
    /\ state' = [state EXCEPT !.mergeQueued = FALSE, !.mergeSent = TRUE,
                   !.mergeAdmitted = TRUE,
                   !.mergeAfterFence = @ \/ state.pauseMode \in {"Forced", "Parked"}]

DropFencedMergeRecovery ==
    /\ state.mergeQueued /\ state.pauseMode \in {"Forced", "Parked"}
    /\ state' = [state EXCEPT !.mergeQueued = FALSE,
                   !.pauseViolation = @ \/ state.mergeAdmitted]

ResumeRun ==
    /\ state.run = "Paused"
    /\ state' = [state EXCEPT !.run = "Running", !.workerPlan = FALSE]

ResetExecution(s) ==
    [s EXCEPT !.epoch = @ + 1, !.phase = "Pending", !.pending = 0, !.gitKind = "None",
              !.checkpoint = 0, !.firstAcceptance = 0, !.intentWrites = 0, !.retried = FALSE,
              !.confirmedToken = 0, !.promotionFolds = 0, !.forceFinalized = FALSE, !.anchorConfirmed = FALSE,
              !.workerPlan = FALSE, !.workerSent = FALSE]

RerunNode ==
    /\ state.epoch < MaxEpoch
    /\ state' = [ResetExecution(state) EXCEPT !.run = "Running", !.hops = 0, !.reworkArmed = FALSE,
                   !.base = IF state.multiHop THEN Upstream ELSE Root,
                   !.reworkBase = IF state.multiHop THEN Upstream ELSE Root]

MergeRework ==
    /\ state.run = "Running" /\ state.phase = "Succeeded" /\ ~state.reworkArmed
    /\ state.epoch < MaxEpoch /\ state.hops < 2
    /\ state' = [state EXCEPT !.reworkArmed = TRUE,
                 !.reworkBase = IF state.multiHop THEN state.base ELSE Tips[state.hops + 1]]

ApplyMergeRework ==
    /\ state.run = "Running" /\ state.reworkArmed
    /\ state' = [ResetExecution(state) EXCEPT !.hops = @ + 1, !.reworkArmed = FALSE, !.base = state.reworkBase]

Next ==
    \/ ForceSucceed \/ ForceSucceedRetry \/ PlanGitTask \/ HandoffGitTask \/ DropStaleHandoff
    \/ OnGitTaskResult \/ IgnoreStaleGitTaskResult \/ FinalizeForceSucceed \/ ExpirePromotionLease
    \/ PlanWorkerDispatch \/ DispatchWorker \/ CompleteWorker
    \/ PauseRun \/ ForcePause \/ ParkPause \/ PlanMergeRecovery \/ HandoffMergeRecovery \/ DropFencedMergeRecovery
    \/ ResumeRun \/ RerunNode \/ MergeRework \/ ApplyMergeRework

Spec == Init /\ [][Next]_state

TypeOK ==
    /\ state.run \in {"Running", "Paused", "Failed"} /\ state.phase \in {"Pending", "Failed", "Succeeded"}
    /\ state.epoch \in 1..MaxEpoch /\ state.multiHop \in BOOLEAN /\ state.startedFailed \in BOOLEAN
    /\ state.base \in Pairs /\ state.reworkBase \in Pairs
    /\ state.hops \in 0..2 /\ state.reworkArmed \in BOOLEAN
    /\ state.nextToken \in 0..MaxToken /\ state.pending \in 0..state.nextToken
    /\ state.queued \in 0..state.nextToken /\ state.sent \subseteq 1..state.nextToken
    /\ state.gitKind \in {"None", "Promote", "Anchor"} /\ state.rejected \in 0..state.nextToken
    /\ state.checkpoint \in 0..2 /\ state.firstAcceptance \in 0..2 /\ state.intentWrites \in 0..2
    /\ state.retried \in BOOLEAN /\ state.confirmedToken \in 0..state.nextToken
    /\ state.promotionFolds \in 0..2
    /\ state.forceFinalized \in BOOLEAN /\ state.anchorConfirmed \in BOOLEAN
    /\ state.workerPlan \in BOOLEAN /\ state.workerSent \in BOOLEAN /\ state.pausedDispatch \in BOOLEAN
    /\ state.pauseMode \in {"Running", "Cooperative", "Forced", "Parked"}
    /\ state.mergeSaved \in BOOLEAN /\ state.mergeQueued \in BOOLEAN
    /\ state.mergeSent \in BOOLEAN /\ state.mergeAdmitted \in BOOLEAN
    /\ state.pauseViolation \in BOOLEAN /\ state.fencedGitReplyDelivered \in BOOLEAN /\ state.mergeAfterFence \in BOOLEAN
    /\ state.replayBeforeHandoff \in BOOLEAN /\ state.leaseExpired \in BOOLEAN
    /\ state.forceIntentPreserved \in BOOLEAN /\ state.oldTokenIgnoredWhileT2Owns \in BOOLEAN

BaseSHALineagePreservedAcrossMergeRework ==
    /\ state.multiHop => state.base = Upstream /\ state.reworkBase = Upstream
    /\ (~state.multiHop /\ state.hops > 0) => state.base = Tips[state.hops]

ForceSucceedPendingGitOpIdempotent ==
    /\ state.intentWrites <= 1 /\ state.checkpoint = state.firstAcceptance /\ state.forceIntentPreserved
    /\ state.promotionFolds <= 1
    /\ state.forceFinalized => state.confirmedToken # 0

PausedNeverDispatchesAfterPendingGitOp == ~state.pausedDispatch /\ ~state.pauseViolation /\ ~state.mergeAfterFence

(* These negated witnesses are enabled individually by the Go test harness. *)
NoTwoMultiHopReworks == ~(state.multiHop /\ state.hops = 2)
NoRetriedForceSucceedCompletes == ~(state.startedFailed /\ state.retried /\ state.forceFinalized /\ state.workerSent)
NoPromotionCallbackReplay == ~(state.confirmedToken # 0 /\ state.rejected = state.confirmedToken)
NoStaleReplyWhilePaused == ~(state.fencedGitReplyDelivered)
NoPausedWorkerHandoff == ~(state.run = "Paused" /\ state.workerPlan /\ state.anchorConfirmed)
NoRetokenedRerun == ~(state.epoch = 2 /\ state.pending # 0 /\ state.rejected # 0 /\ state.rejected < state.pending)
NoMergeRecoveryAfterForce == ~(state.mergeQueued /\ state.pauseMode = "Forced")
NoSameEpochRecoveryLoss == ~(state.leaseExpired /\ state.rejected # 0 /\ state.rejected < state.pending)
NoRetokenedPromotionCompletes == ~(state.oldTokenIgnoredWhileT2Owns /\ state.confirmedToken # 0 /\ state.pending = 0 /\ state.promotionFolds = 1)
NoReplayBeforeFirstHandoff == ~(state.replayBeforeHandoff /\ state.forceFinalized /\ state.workerSent)
=============================================================================
