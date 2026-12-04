# Feature Specification: `merge` block `strategy` = `"rebase" | "merge" | "squash"`

**Feature Directory**: `specs/060f-merge-strategy-option/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/060f-merge-strategy-option.md` (verbatim authority)

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Choose how a finished candidate lands on the integration branch (Priority: P1)

As a workflow author, I can declare `strategy` on a `merge` block so the deterministic
integration worker knows whether the candidate history must be replayed linearly, joined
with a real two-parent merge commit, or collapsed into a single squashed commit.

**Why this priority**: Teams have different history policies. A `rebase`-only merge block
forces every downstream repository to accept rewritten candidate history.

**Independent Test**: Decode/plan `merge` blocks with `strategy = "rebase"`, `"merge"`,
`"squash"`, and omitted; then execute `ExecuteMergeCandidate` against a scripted Git
adapter for each strategy.

**Acceptance Scenarios**:

1. **Given** `strategy = "rebase"`, **When** the plan is produced, **Then** the exported
   merge config carries `strategy = "rebase"` and the candidate commits replay linearly
   onto the target tip (single-parent HEAD).
2. **Given** `strategy = "merge"`, **When** integration succeeds, **Then** the integration
   branch HEAD is a two-parent merge commit produced by `git merge --no-ff`.
3. **Given** `strategy = "squash"`, **When** the candidate has three commits, **Then** the
   integration branch gains exactly one new single-parent commit whose tree equals the
   candidate tree.
4. **Given** `strategy` is omitted (or an older `.sofaplan` has an empty value), **When**
   the merge is planned and applied, **Then** the effective strategy is `"rebase"` and all
   existing behavior is unchanged.

### User Story 2 - Reject unknown strategies at Plan time (Priority: P1)

As an operator, a typo such as `strategy = "fast-forward"` must fail during `Plan` with a
precise, actionable message instead of silently degrading at Apply time.

**Acceptance Scenarios**:

1. **Given** `strategy = "fast-forward"`, **When** the HCL block is decoded, **Then** the
   error contains `strategy must be one of "rebase", "merge", or "squash"`.

### User Story 3 - Identical safety envelope for every strategy (Priority: P1)

As a platform owner, conflicts, gatekeeper failures, and branch advancement must behave
identically regardless of strategy so no strategy can bypass verification or the
lease-protected push.

**Acceptance Scenarios**:

1. **Given** any strategy and a conflicting candidate, **When** integration runs, **Then**
   the result status is `rework_source`, `ConflictFiles` is non-empty, and the temporary
   worktree is clean with no `.git` rebase/merge state left behind.
2. **Given** any strategy and configured gatekeepers, **When** integration succeeds,
   **Then** gatekeepers run on the integrated worktree before `PushCommit` with
   `--force-with-lease` semantics.
3. **Given** any strategy and a gatekeeper failure, **When** integration runs, **Then** the
   result status is `rework_source` and nothing is pushed.

### User Story 4 - End-to-end propagation (Priority: P2)

The chosen strategy must reach `ExecuteMergeCandidate` unchanged through the Run actor,
the Merge actor, and the Worker daemon.

**Acceptance Scenarios**:

1. **Given** a merge node with `strategy = "squash"`, **When** the Run actor enqueues a
   candidate, **Then** `EnqueueCandidateReq.Strategy` is `"squash"`.
2. **Given** an enqueued ticket, **When** the Merge actor dispatches it, **Then**
   `RunMergeCandidateRequest.Strategy` equals the normalized ticket strategy and the runner
   receives the same value.

## Requirements *(mandatory)*

- **FR-1**: `merge.strategy` accepts exactly `"rebase"` (default), `"merge"`, `"squash"`.
- **FR-2**: Unknown values fail at Plan with
  `strategy must be one of "rebase", "merge", or "squash"`.
- **FR-3**: Empty/omitted strategy normalizes to `"rebase"` at every boundary (plan export,
  apply eval, actor, daemon, runner).
- **FR-4**: `"rebase"` keeps the existing linear replay behavior, including conflict
  collection + `git rebase --abort`.
- **FR-5**: `"merge"` produces a `--no-ff` two-parent merge commit; conflicts are collected
  then `git merge --abort`ed with a clean worktree.
- **FR-6**: `"squash"` creates at most one commit; when there is no net diff no empty
  commit is created and the target tip is returned unchanged. Conflicts are collected then
  cleared with `git reset --merge`.
- **FR-7**: Gatekeeper verification and lease-protected `PushCommit` are unchanged and run
  for every strategy.
- **FR-8**: `docs/hcl-contract.md` documents the three values and their semantics.

## Key Entities

- **MergeStrategy**: normalized enum `rebase | merge | squash`.
- **RebaseOutcome / integration outcome**: `{Conflicted, TargetSHA, RebasedSHA, ConflictFiles, Details}`.
- **CandidateTicket.Strategy / EnqueueCandidateReq.Strategy / RunMergeCandidateRequest.Strategy /
  MergeCandidateRequest.Strategy**: propagated string, normalized to `rebase` when empty.

## Out of Scope

- Custom merge messages, fast-forward-only strategies, or per-source strategy overrides.
- Changing the managed `sofa/work/<run>/<merge>` branch model (056b) or the Gatekeeper contract.
