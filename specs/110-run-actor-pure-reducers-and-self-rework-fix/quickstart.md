# Quickstart: Slice 110

## 1. Targeted tests

```bash
go test ./internal/actor/run/ -run 'TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState|TestRunActor_AsyncSelfRework|TestRunActor_OnNodeEventProtectsWaitingHuman|TestRunActor_NodeProgressPublishes|TestOperatorActor_RecoverActiveRuns' -count=1
```

## 2. Package gate (race)

```bash
go test ./internal/actor/run/ -count=1 -race
```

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
