# Implementation Plan: 056b-remove-merge-target-branch

**Feature Directory**: `specs/056b-remove-merge-target-branch/`

**Blueprint**: `docs/stage6/056b-remove-merge-target-branch.md`

## Constitution Check

| Principle | Status | Evidence |
|-----------|--------|----------|
| I. Spec-First Delivery | PASS | `spec.md` → `plan.md` → `tasks.md` authored before code; frozen contracts in `contracts/`. |
| II. Strict TDD | PASS | Every story lists RED test tasks before GREEN implementation tasks in `tasks.md`. |
| III. Pure Core & Real-Dependency Boundaries | PASS | `EffectiveTargetBranch` is a pure function; Tier 2 merge integration test updated. |
| IV. Runtime Enforcement Over Prompt Trust | PASS | Irreversibility is enforced by the external-merge record, not prompt text. |
| V. Single-Node & Distributed Parity | PASS | `MergeActor` / `RunActor` / daemon share the same managed-branch semantics. |
| VI. Research-First & Surgical Sizing | PASS | Single-purpose slice: remove one HCL attribute and narrow one guard. No `golden` re-implementation. |

## Complexity Tracking

| Item | Why needed | Alternative rejected |
|------|-----------|----------------------|
| _(none)_ | — | — |

## Phase 1 — HCL schema closure (`internal/merge/spec/schema.go`)

- Remove `"target_branch"` from `mergeAttributes`.
- Remove `TargetBranch *string` from `merge.Config` and its `Clone` copy.
- Delete the `target_branch` decode block and the `ExecuteDuringPlan` protected-source
  validation (`validateTargetBranchNotUnpreservedSource`).
- No deprecation/warning path: unknown arguments are rejected by `golden` block decoding.

## Phase 2 — Planner export and fixtures (`internal/planner/`)

- `export.go`: drop the `target_branch` key from `encodeMergeConfig`.
- Rewrite/delete `dynamic_worker_merge_test.go`, `module_test.go`, `preserve_test.go`,
  `action_test.go` fixtures that used `target_branch`. The old `action_test.go` rule-2 case
  is rewritten to assert "action outputs may only be read inside `after`" on a legal
  attribute (`worker.prompt`).

## Phase 3 — Apply-time evaluation (`internal/applyeval/eval.go`)

- Remove the `target_branch` evaluation branch and `MaterializedMerge.TargetBranch`.

## Phase 4 — MergeActor + daemon (`internal/actor/merge/`, `internal/worker/daemon/`)

- `EffectiveTargetBranch(runID, mergeNodeCanonicalAddr string) (string, error)` validates
  non-empty inputs then always returns `git.WorkBranchName(runID, mergeNodeCanonicalAddr)`.
- `MergeActor` always registers `git.KindMergeBranch` — delete the
  `if !ticket.SharedTargetBranch` skip.
- Remove `SharedTargetBranch` / `MergedIntoSharedBranch` / `ExplicitTarget` / `TargetBranch`
  from `EnqueueCandidateReq`, `CandidateTicket`, `MergeCandidateNotification`,
  `GetMergeStateResp`, `persistedMergeState`, and the daemon/runner request structs.
- `merge_primitive.go`: always derive the target from `git.WorkBranchName(RunID, MergeNodeAddr)`.

## Phase 5 — RunActor guard narrowing (`internal/actor/run/`, `internal/server/`)

- `types.go`: delete `ErrCodeAlreadyMergedSharedBranch`, `ErrAlreadyMergedSharedBranch`, the
  `RerunNodeResp.AlreadyMergedSharedBranch` field, the `DecodeRerunNodeError` branch, and the
  `mapRunErrorCode` case. Keep `ErrCodeConflict` / `ErrRunConflict`.
- `run_actor.go`: delete `SharedTargetBranch` / `MergedIntoSharedBranch` from
  `nodeStateRecord`, `NodeRunSummary`, `fallbackCancelMerge`, and the merge-completion helper.
  Replace `mergedIntoSharedBranch` → `externallyMerged`, `anyMergedIntoSharedBranch` →
  `anyExternallyMerged` (preserving dynamic/serialized child expansion), add
  `firstExternallyMerged` for the message. Refusal uses `ErrCodeConflict` /
  `ErrRunConflict` (409).
- `handlers.go`: delete the `ErrAlreadyMergedSharedBranch` case; `ErrRunConflict` already maps
  to 409.
- `server_test.go`: `memBackend.sharedMerged` returns `run.ErrRunConflict`; assert 409 and no
  `ALREADY_MERGED_SHARED_BRANCH` in the body.

## Phase 6 — Web types (`web/src/api/types.ts`)

- Remove `merged_into_shared_branch?: boolean` from `NodeRunSummary`; update affected Vitest
  specs.

## File-by-file change map

| File | Change |
|------|--------|
| `internal/merge/spec/schema.go` | remove `target_branch` attribute + field + validation |
| `internal/merge/spec/schema_test.go` | reject `target_branch = "main"` / `null` |
| `internal/planner/export.go` | drop `target_branch` key |
| `internal/planner/{dynamic_worker_merge,module,preserve,action}_test.go` | rewrite fixtures |
| `internal/applyeval/eval.go` | drop `TargetBranch` |
| `internal/applyeval/eval_test.go` | drop `TargetBranch` expectations |
| `internal/actor/merge/types.go` | narrow `EffectiveTargetBranch`; drop fields |
| `internal/actor/merge/actor.go` | always register `KindMergeBranch`; drop fields |
| `internal/actor/merge/{merge_test,merge_integration_test}.go` | update assertions |
| `internal/worker/daemon/daemon.go` | drop `TargetBranch` from request |
| `internal/worker/daemon/{daemon_test,delivery_ack_test}.go` | drop `TargetBranch` |
| `internal/worker/runner/{merge_primitive,types}.go` | derive managed branch |
| `internal/worker/runner/{runner_test,runner_integration_test}.go` | update assertions |
| `internal/actor/run/types.go` | delete error code + field + decode branch |
| `internal/actor/run/run_actor.go` | external-only guard; drop fields |
| `internal/actor/run/{run_test,serialized_worker_repair_test}.go` | rewrite tests |
| `internal/server/handlers.go` | delete error mapping |
| `internal/server/server_test.go` | use `ErrRunConflict` |
| `internal/git/ledger_test.go` | update comment |
| `web/src/api/types.ts` | drop `merged_into_shared_branch` |
