# Quickstart: Slice 110

## 1. Targeted tests

```bash
go test ./internal/actor/run/ -run 'TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState|TestRunActor_AsyncSelfRework|TestRunActor_OnNodeEventProtectsWaitingHuman|TestRunActor_NodeProgressPublishes|TestOperatorActor_RecoverActiveRuns' -count=1
```

## 2. Package gate (race)

```bash
go test ./internal/actor/run/ -count=1 -race
```

## 2b. QC round-1 blocker regressions

```bash
go test ./internal/actor/run/ -count=1 -run \
  'TestRunActor_AsyncTerminalNodeDeliveryDefersReminderTeardown|TestRunActor_PayloadOnlyAfterStepProgressPublishesRunProjection|TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget|TestRunActor_ArmedAfterChainHostRejectsLateSameEpochProgress|TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending|TestOperatorActor_RecoverActiveRunsKeepsIndependentWakeContexts|TestRunActor_AsyncInvalidTrapAnswerIsAbsorbedAsPoisonPill|TestRunActor_DuplicateTrapCardReplayPreservesReworkBudget|TestRunActor_ProjectionPublishHoldsNoActorLock'
```

## 2c. QC round-2 blocker regressions

```bash
go test ./internal/actor/run/ -count=1 -run \
  'TestRunActor_CommitTipOnlyProgressPublishesRunProjection|TestRunActor_LegacyAdvanceFailureDoesNotRepeatSuffixResets|TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish|TestRunActor_AsyncTrapAbortDefersReminderTeardown|TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending|TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard'
```

`TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish` waits out the real 5s
`DefaultFastActorRPCTimeout` (the publisher blocks until its own context expires), so that single test
accounts for most of the package runtime and is the only timing-shaped cost in the suite: it does not
assert a wall-clock budget, it forces the deadline the recovery path is required to survive.

## 3. Full Tier 1

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```

## 4. Static contract checks

```bash
# 110 must leave zero production GetMergeState call sites in the RunActor package.
grep -rn "GetMergeState" internal/actor/run/*.go

# Async reducers must never invoke these on the actor turn.
grep -rn "wakeReconcileAsync\|publishRunProjectionEvent\|isSupersededSameEpochProgressEvent" internal/actor/run/run_actor.go
```

## 5. Manual reasoning checklist

1. `Reconcile` completed-ticket branch derives the tip from the ticket fields only.
2. After a human-trap rework or a `trap_pr_closed` `continue_rework`, `GetRunState` shows the trigger
   record with `FallbackAdvancing != nil` before any NodeActor call happens.
3. Replaying the same `CardID` does not change `TrapReworkCounts`.
4. `sofa.run.events` frames appear for child progress while `OperatorActor` upsert counts stay flat.
5. With only `ReminderScheduler` configured (no relay publisher) the async wake still registers a
   reconcile reminder.
6. A terminal node/merge delivery in async mode performs no reminder RPC; the woken `Reconcile` does.
7. One source of a multi-source merge completing (merge still `RUNNING`) still publishes a run frame,
   and the operator upsert count stays flat.
8. An armed host (`RUNNING` + `AfterChainArmed`) rejects a late same-epoch `QUEUED_SLOT`/`RUNNING`, and
   a never-dispatched `QUEUED_SLOT` host still accepts its first `RUNNING`.
9. A partially failing suffix reset leaves the guard armed with only the failed address pending, and
   the retry resets exactly that address.
10. `RecoverActiveRuns` hands the publish and the reminder fallback two distinct, both-live contexts.
