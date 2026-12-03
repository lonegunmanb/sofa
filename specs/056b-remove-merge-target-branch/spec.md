# Feature Specification: Remove `merge.target_branch` and Narrow the External-PR Irreversibility Guard

**Feature Directory**: `specs/056b-remove-merge-target-branch/`

**Created**: 2026-12-03

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/056b-remove-merge-target-branch.md` (verbatim authority, refined by
the human decision recorded in §1 of the slice brief)

## Goal

Delete the `target_branch` attribute from the `merge` block schema and from every downstream
artifact so that every `merge` node always integrates onto the Run-exclusive managed branch
`git.WorkBranchName(runID, mergeNodeCanonicalAddr)` (`sofa/work/<run_id>/<merge_key>`).
Promotion to a shared trunk is expressed exclusively through `after = [action.github_pr...]`
or `preserve` + an external process.

At the same time, **narrow** the irreversibility guard: the old
`ALREADY_MERGED_SHARED_BRANCH` / `ErrAlreadyMergedSharedBranch` code path is deleted, and only
a *confirmed external pull-request merge* (a `trap github_pr` / `after_step` that observed a
human actually merging the PR — QC-004) still blocks `rerun` / `fallback` / `rework` / `trap`
cascades. That refusal reuses the **generic** `CONFLICT` contract (`ErrCodeConflict` /
`ErrRunConflict`, HTTP 409) — no new error code is introduced.

### Why the two facts are split

`mergedIntoSharedBranch()` today fuses two unrelated facts:

- `MergedIntoSharedBranch` — producible **only** by `merge.target_branch`. Once
  `target_branch` is gone this signal is structurally impossible, so the field is deleted
  entirely (no compatibility shim).
- `ExternalMergedBranch` / `ExternalMergedSHA` — set by `internal/actor/run/after_chain.go`
  when a `trap github_pr` / `after_step` observes that a human actually merged the PR. This is
  independent of `merge.target_branch` and still possible, so it must keep blocking
  `rerun` / `fallback` / `rework` / `trap` cascades: the commit is already published on the
  external branch and diverging from it silently overwrites released work — irreversible,
  unlike a Run-exclusive managed branch where `MergeEpoch++` is safe.

## Non-Goals

- No `.sofaplan` backward-compat migration for old `target_branch` plans — unknown arguments
  are hard-rejected by `golden` block decoding.
- No change to `preserve` runtime behaviour, `merge` conflict-resolution semantics, or
  `git.Ledger` ownership rules beyond the unconditional `KindMergeBranch` registration.
- No new dedicated error code (the whole point is the generic `CONFLICT`).
- No shared-epoch container / `exec` runner (slice `057`) and no `qc.sandbox` work (slice
  `056`, already landed).
- No re-implementation of any `golden` capability: block registration, unknown-attribute
  rejection, meta-attribute filtering, and DAG traversal stay delegated to `golden`.

## Frozen Contracts

1. **HCL rejection**: `merge "integrate" { target_branch = "main" }` and
   `merge "integrate" { target_branch = null }` both fail at plan time with
   `unsupported argument "target_branch" in merge block`.
2. **Single managed target**: `EffectiveTargetBranch(runID, mergeNodeCanonicalAddr)` validates
   non-empty inputs then always returns `git.WorkBranchName(runID, mergeNodeCanonicalAddr)`.
   `MergeActor` always registers `git.KindMergeBranch` ownership in the Run's `git.Ledger`
   before dispatching the merge (no `SharedTargetBranch` skip).
3. **Rerun/fallback/rework/trap cascade**: for downstream `merge` nodes the cascade always
   `CancelByRun` + `resetMergeRecordForCascade` (`MergeEpoch++`), so a rerun under the same
   `SourceEpoch` or a new `Epoch` is never swallowed by stale-ticket idempotency.
4. **External-PR refusal shape**: `RerunNodeResp{Accepted:false, ErrorCode:"CONFLICT",
   ErrorMessage:"node <addr> was merged externally into <branch> @ <sha> and is irreversible"}`;
   `DecodeRerunNodeError` maps it to `ErrRunConflict`; HTTP status stays **409**.
5. **`preserve` unchanged**: `preserve` still protects `upstream = worker.<x> | merge.<y>` or
   `branch = "..."` from `DeleteRun` cleanup.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - `target_branch` is rejected at plan time (Priority: P1)

As a workflow author, writing `target_branch` inside a `merge` block must fail at plan time so
no workflow can silently target a shared branch.

**Acceptance Scenarios**:

1. **Given** `merge "integrate" { target_branch = "main" ... }`, **When** the plan runs,
   **Then** it fails with `unsupported argument "target_branch" in merge block`.
2. **Given** `merge "integrate" { target_branch = null ... }`, **When** the plan runs,
   **Then** it fails with the same message (no compatibility escape hatch).

### User Story 2 - Every `merge` node targets the Run-exclusive managed branch (Priority: P1)

As the control plane, a `merge` node must always integrate onto
`sofa/work/<run_id>/<merge_key>` and register `KindMergeBranch` ownership before dispatch.

**Acceptance Scenarios**:

1. **Given** `EffectiveTargetBranch("run-1", "merge.integrate")`, **Then** it returns
   `git.WorkBranchName("run-1", "merge.integrate")`.
2. **Given** a dispatched merge ticket, **Then** `git.KindMergeBranch` is registered in the
   Run ledger with the ticket's `MergeEpoch`.

### User Story 3 - Rerun of a worker merged into the exclusive branch is accepted (Priority: P1)

As an operator, rerunning a worker whose commit was merged into the Run-exclusive branch must
be accepted, cancel/reset the downstream `merge` node (`MergeEpoch++`), bump the worker epoch,
and converge to a fresh integration commit.

**Acceptance Scenarios**:

1. **Given** `worker.w1` merged into `merge.integrate` (Run-exclusive), **When**
   `RerunNode("worker.w1")` is called, **Then** `Accepted:true`, the merge ticket is
   cancelled, `MergeEpoch` increments, and the worker epoch increments.

### User Story 4 - Rerun covering an externally merged commit is refused with generic `CONFLICT` (Priority: P1)

As an operator, rerunning a worker whose commit was confirmed merged into an external branch
by a `github_pr` trap must be refused with the generic `CONFLICT` contract, and the merged
slice's `CommitSHA` must be unchanged.

**Acceptance Scenarios**:

1. **Given** a `serialized_worker` slice whose `github_pr` trap observed a real merge,
   **When** `RerunNode(slice-0)` is called, **Then** `Accepted:false`,
   `ErrorCode:"CONFLICT"`, `DecodeRerunNodeError` → `ErrRunConflict`, and the slice
   `CommitSHA` is unchanged.
2. **Given** an exclusive (non-external) merge slice, **When** `RerunNode` is called,
   **Then** it is accepted and rebuilds the integration commit.

### User Story 5 - `preserve` semantics are unchanged (Priority: P2)

As an operator, `preserve` still protects the declared branches from `DeleteRun` cleanup.

**Acceptance Scenarios**:

1. **Given** `preserve "keep" { branch = "main" }`, **When** the Run is deleted, **Then**
   `main` is not deleted.

## Requirements *(mandatory)*

- **FR-001**: The `merge` HCL schema MUST NOT accept `target_branch`.
- **FR-002**: `merge.Config` MUST NOT expose `TargetBranch`.
- **FR-003**: The exported `.sofaplan` `merge` object MUST NOT carry `target_branch`.
- **FR-004**: `applyeval` MUST NOT decode `target_branch` into `MaterializedMerge`.
- **FR-005**: `EffectiveTargetBranch` MUST always return the Run-exclusive managed branch.
- **FR-006**: `MergeActor` MUST always register `git.KindMergeBranch` before dispatch.
- **FR-007**: `SharedTargetBranch` / `MergedIntoSharedBranch` MUST be removed from every
  request, ticket, notification, and persisted record.
- **FR-008**: `ErrCodeAlreadyMergedSharedBranch` / `ErrAlreadyMergedSharedBranch` and the
  `ALREADY_MERGED_SHARED_BRANCH` HTTP mapping MUST be deleted.
- **FR-009**: The external-PR refusal MUST use `ErrCodeConflict` / `ErrRunConflict` (HTTP 409).
- **FR-010**: The web `NodeRunSummary` type MUST NOT expose `merged_into_shared_branch`.

## Key Entities

- **`merge.Config`** — decoded merge block (drops `TargetBranch`).
- **`CandidateTicket`** — persistent FIFO ticket (drops `SharedTargetBranch`, `ExplicitTarget`).
- **`nodeStateRecord`** — persisted per-node state (drops `SharedTargetBranch`,
  `MergedIntoSharedBranch`; keeps `ExternalMergedBranch` / `ExternalMergedSHA`).
- **`RerunNodeResp`** — rerun response (drops `AlreadyMergedSharedBranch`).

## Success Criteria *(mandatory)*

- **SC-001**: `gofmt -l .` produces no output.
- **SC-002**: `go vet ./...` is clean.
- **SC-003**: `go test ./... -count=1` is 100% green.
- **SC-004**: Residual greps for `ALREADY_MERGED_SHARED_BRANCH`,
  `ErrAlreadyMergedSharedBranch`, `anyMergedIntoSharedBranch`, `MergedIntoSharedBranch`,
  `SharedTargetBranch`, and `target_branch` are empty in `internal pkg cmd web`.
- **SC-005**: Web `npm run typecheck` and `npm run test` pass.
