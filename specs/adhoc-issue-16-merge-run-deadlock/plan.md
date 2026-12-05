# Implementation Plan: `adhoc-issue-16-merge-run-deadlock`

## Constitution Check

| Principle | Compliance |
|-----------|------------|
| I. Spec-First Delivery | This spec/plan/research/data-model/contracts/tasks set was authored before code. |
| II. Strict TDD | `tasks.md` lists RED test tasks before every GREEN implementation task; RED failures are recorded in the checkpoint. |
| III. Pure Core & Real Boundaries | The fix removes a cross-actor RPC from a pure in-memory notification handler; no new infrastructure coupling is introduced. |
| IV. Runtime Enforcement | Tip ownership moves to the producer (`MergeActor` persisted state), not to prompt/agent text. |
| V. Parity & Traceability | Unit fakes model the Dapr turn boundary; the actor contract is unchanged for both standalone and distributed modes. |
| VI. Research-First & Surgical Sizing | Scope is two files plus two test files; `docs/architecture-contract.md` and the frozen `bugfix-handoff-02` outbox table are reused, not redesigned. |

No deviations; no complexity tracking entries required.

## Technical Context

- Go module `github.com/lonegunmanb/sofa`; target packages `internal/actor/run` and
  `internal/actor/merge`.
- Dapr Actor runtime: each actor invocation holds a turn; nested invocations back into the caller
  deadlock until the turn lock times out.
- Frozen contracts reused verbatim: `protocol.LookupOutboxTransition`, `protocol.LookupMergeTransition`,
  `applyMergeCompletedLocked`, `applyMergeReworkLocked`, `applyMergeFailedLocked`.

## Phase 1 — RED

1. `internal/actor/run/run_test.go`
   - extend `fakeMergeController` with `getStateCalls int` and an optional `getStateHook func()`.
   - add `TestRunActor_MergeCandidateNotificationNeverCallsMergeActor` (blocking hook, 2s promptness
     guard, `Accepted`, persisted tip equals notice tip, `getStateCalls == 0`).
   - add `TestRunActor_MergeCandidateTipPrecedence` (`MergedCommitSHA` fallback; `LatestTargetSHA`
     wins).
   - rewrite `TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA` to use
     MergeActor-stamped notices and assert `getStateCalls == 0`.
2. `internal/actor/merge/merge_test.go`
   - add `seedPersistedMergeState` / `persistedMergeStateMap` helpers over `memoryStateManager`.
   - add `TestMergeActor_FlushPendingAcksStampsLatestTargetSHA`.
   - add `TestMergeActor_FlushPendingAcksClearsOnAccepted`.

Run and confirm the intended failures (see tasks.md).

## Phase 2 — GREEN

1. `internal/actor/run/run_actor.go`: delete the callback block (and its `repoURL`/`targetBranch`
   locals), derive the success tip locally with blank-check precedence, add the invariant comment.
2. `internal/actor/merge/actor.go`: in `flushPendingAcks`, build `outgoing := notice` under the mutex
   and refresh `Result.LatestTargetSHA` from `state.LatestTargetSHA` for `SUCCEEDED`, then notify with
   `outgoing`.

## Phase 3 — REFACTOR

Optional tiny helper `stampOutgoingTip(notice, state.LatestTargetSHA)` — only if it clarifies the
merge actor without changing the contract. Not required.

## Verification Gates

1. `gofmt -l .` → no output.
2. `go vet ./...`.
3. `go test -race ./internal/actor/run/ ./internal/actor/merge/ -count=1`.
4. `go test ./... -count=1`.
5. `grep -n "GetMergeState" internal/actor/run/run_actor.go` → only the `Reconcile` call site.
6. `git status --porcelain` → only allowlisted files.

## Files

- `internal/actor/run/run_actor.go`
- `internal/actor/run/run_test.go`
- `internal/actor/merge/actor.go`
- `internal/actor/merge/merge_test.go`
- `specs/adhoc-issue-16-merge-run-deadlock/**`
