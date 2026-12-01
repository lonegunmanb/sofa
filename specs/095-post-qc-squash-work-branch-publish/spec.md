# Feature Specification: Post-QC Squashed `work_branch` Publication

**Feature Branch**: `095-post-qc-squash-work-branch-publish`
**Created**: 2026-12-01
**Status**: Implemented
**Input**: Stage 5 P0 blueprint `docs/stage5/bugfix-post-qc-squash-work-branch.md` (part 2 of 2).

## Context

A worker node writes one checkpoint commit per `sofa_checkpoint` call plus a final verified
checkpoint, so the private checkpoint branch `sofa/ckpt/<run>/<node>/e<epoch>` accumulates a
long chain of `sofa(ckpt): ...` commits. Today `handleApprovalAndPublish` pushes that raw
`baseSHA..finalCommitSHA` chain to `work_branch`, forcing `merge.integrate` (rebase) to replay
every intermediate commit and exposing checkpoint noise to `merge` / `preserve` / `github_pr`.

## User Stories

### US-1 — Clean atomic history for downstream consumers (P0)

As a run operator, after QC passes and the final checkpoint is pushed (and `human_approval`,
when required, is satisfied), the `work_branch` must receive exactly **one** deterministic
commit on top of `baseSHA`, whose tree is byte-for-byte identical to the final checkpoint tree,
so that `merge` (rebase), `preserve`, and `github_pr` see a single clean slice commit.

**Acceptance scenarios**

1. **Given** a worker whose three checkpoints produced `shaCkpt1..shaCkpt3` on top of
   `baseSHA`, and **given** QC passed, **when** the node publishes, **then**
   `git rev-list --count baseSHA..<outcome.CommitSHA> == 1` and the published tree equals
   `shaCkpt3^{tree}`.
2. **Given** the same worker, **then** `NodeOutcome.CommitSHA`, the `PushCommit` argument, and
   `BranchContainsSHA` all use the single squashed `publishSHA` — never the raw final
   checkpoint SHA.
3. **Given** the squash commit, **then** its message is the deterministic
   `sofa: <nodeAddr>` block containing `Run-ID`, `Node`, `Epoch`, `Base-SHA`, and
   `Source-Head-SHA` (audit reverse lookup), with no wall-clock time, randomness, or
   `sofa(ckpt):` prefix.

### US-2 — Immutable audit checkpoints (P0)

As an auditor, I must be able to recover the exact intermediate checkpoint chain after the run.

**Acceptance scenarios**

1. **Given** a successful publish, **then** `sofa/ckpt/<run>/<node>/e<epoch>` still exists and
   still contains the full multi-commit chain (`git rev-list --count baseSHA..ckpt > 1`).
2. **Given** a crash between squash and push, **when** the node resumes with the same
   `(baseSHA, finalCommitSHA, message)`, **then** the recomputed squash SHA is identical, so
   the idempotent `existingTip == publishSHA` check prevents a duplicate push.

### US-3 — Zero-change workers keep read-only behavior (P1)

As a run operator, a worker that changed nothing must not gain an empty commit.

**Acceptance scenarios**

1. **Given** `finalCommitSHA == baseSHA`, **when** the node publishes, **then** it returns
   `(baseSHA, false)` from the squash boundary, publishes `baseSHA`, and
   `NodeOutcome.CommitSHA == baseSHA` with no synthetic commit.

### US-4 — Approval version binding is unchanged (P0)

As a reviewer, my approval must still bind to the checkpoint I reviewed.

**Acceptance scenarios**

1. **Given** `human_approval = "required"` and a pending approval anchored to
   `shaCkpt3`, **when** the run pauses, **then** `PendingApproval.CommitSHA` and the persisted
   `PendingPublication.CommitSHA` remain `shaCkpt3`.
2. **Given** the approval matches `shaCkpt3`, **when** the node publishes, **then** the squash
   runs strictly after the approval gate and the published SHA is the squash result.

## Failure & Recovery

- **FR-1 (fail-closed)**: if the squash boundary returns an error, the node returns
  `StatusFailed` and **must not** call `RegisterWorkBranch`, `BranchContainsSHA`, or
  `PushCommit`, and must not clear a pending publication.
- **FR-2 (no worktree mutation)**: the squash must use commit plumbing only; it must never
  `reset`, `checkout`, or otherwise disturb `workspaceDir`'s worktree, index, or `HEAD`
  (including the `container_nesting` trusted repo).
- **FR-3 (no semantic drift)**: HCL decoding, checkpoint semantics, merge/rebase logic, APIs,
  and UI are unchanged; only `handleApprovalAndPublish` publication behavior changes.

## Out of Scope

- Changing checkpoint commit messages or their count.
- Changing approval gating, fallbacks, or `PendingPublication` semantics.
- Deleting or rewriting checkpoint branches.
