# Fix Issue #58 Track 3b: Deterministic R1 Migration Start and Checkpoint Recovery

## Problem

When a merge-triggered rework advances a node's real `BaseSHA` from `B0` to `M1`, the previous
epoch's checkpoint tree is retained as read-only evidence, but the worker starts from a clean `M1`.
The net code change of the previous attempt is not carried forward. Re-running the same migration
after a crash must also produce the same starting commit, and the control plane must never let two
processes bind different migration starts for one epoch.

Checkpoint recovery currently re-registers the target branch with the checkpoint's `FinalSHA` as
its base even when the branch was already registered with the migration start. It also trusts a
remote branch tip that may have moved past the recorded checkpoint after a crash, or onto an
unrecorded commit.

## Required Behavior

### 1. Deterministic migration start `R1`

- Three-way merge the net change `SourceBaseSHA..SourceFinalSHA` onto `TargetBaseSHA = M1` using an
  isolated temporary index; never mutate or stage conflict markers in the clean target workspace.
- Filter every source-side change through `FindUnauthorizedPathsWithForbidden`; a rename is kept
  only when both its old and new paths are authorized.
- Any conflict or unmerged index entry aborts automatic migration, leaves a clean `M1`, and adds the
  read-only previous snapshot and the conflicting file list to the Work prompt context.
- A clean merge with an empty filtered diff uses `M1` directly and creates no empty commit.
- A clean merge with a non-empty filtered diff creates one commit whose only parent is `M1`, whose
  author and committer identity/dates are derived deterministically from `SourceFinalSHA`, and whose
  message is fixed. Replaying identical inputs must yield the same `R1` SHA.

### 2. Atomic first-writer-wins binding

- `NodeActor` binds the epoch's migration start SHA and registers
  `sofa/ckpt/<run>/<node>/e<epoch>` with `BaseSHA = R1` in the same `saveStateLocked` persistence
  update. The durable branch outbox row is enqueued in that same update.
- A retry for the same epoch receives the already-bound `R1`; it never replaces it with a different
  candidate.
- If an already-bound `R1` cannot be fetched on a cross-machine retry and the source final commit
  cannot be fetched to reconstruct it, the runner returns `StatusFailed` without implicitly
  advancing the epoch.

### 3. Checkpoint recovery priority and fences

- A current-baseline complete checkpoint `C1` found by normal recovery takes precedence over the
  migration path; an existing recoverable checkpoint skips `R1` construction entirely.
- Same-epoch recovery (`rec.Branch == newBranch`) does not re-register `newBranch` with
  `BaseSHA = C1`; it was already registered with the migration start. The remote branch tip must be
  exactly `C1`. A non-empty different tip `P2` fails before any agent starts.
- Cross-epoch recovery (`rec.Branch != newBranch`) may restore an ancestor `C1` when
  `BranchContainsSHA(rec.Branch, C1)` is true. Independently, the remote `newBranch` must be absent or
  already exactly at `C1`; any other tip fails fast. Absent or idempotent branches are registered and
  initialized at `C1`.

## Acceptance Scenarios

- Two independent migrations of the same source and target produce the same `R1` SHA.
- A conflicting migration leaves the workspace at the clean `M1` commit and reports the conflicting
  paths to the agent with the read-only previous reference available.
- An unauthorized file or an unauthorized rename endpoint is absent from `R1`.
- An empty filtered diff leaves the workspace at `M1` and creates no commit.
- Concurrent/serialized same-epoch bind attempts observe one immutable migration start and one
  checkpoint-branch registration row.
- Same-epoch recovery fails fast when the remote checkpoint branch tip is an unrecorded `P2`.
- Cross-epoch recovery accepts an ancestor `C1`, rejects a foreign `newBranch` tip, and initializes an
  absent/idempotent `newBranch` at `C1`.
