# Feature Specification: Restore Container QC Workspace Instead of Failing on Tool Caches

**Feature Directory**: `specs/issue-15-container-qc-workspace-restore/`
**Issue**: GitHub Issue #15
**Supersedes (workspace handling only)**: `specs/057-shared-epoch-container-and-exec-runner/spec.md`

## Problem

A container-mode node audits QC **in place**: the shared epoch container has exactly one workspace
mount, so `containerQCWorkspace` / `captureContainerQCGuard` (`internal/worker/runner/host_qc.go`)
snapshots `workspace`, `artifacts` **and** `imports` before a gatekeeper command or read-only QC
round and fails the node on any difference with

`worker runner: qc workspace tampered during read-only QC round <n>: <label>: <path>`

Real QC tooling legitimately writes build and test caches that the repository already
`.gitignore`s (`web/node_modules/.vite/vitest/...`, `__pycache__/`, `target/`, coverage files).
Those writes are not measurement tampering, yet they kill healthy nodes. The read-only audit
conflates "the workspace changed" with "the audited artifacts/imports were forged".

## User Stories / Acceptance Scenarios

### User Story 1 - Ignored tool caches no longer fail a healthy node (Priority: P1)

As an operator running container-sandboxed QC, a test command that writes an ignored cache must
not fail my node.

1. **Given** a container-mode QC round writes `web/node_modules/.vite/vitest/results.json`
   (ignored by `.gitignore`), **When** the round completes, **Then** the node is **not** failed,
   no `session_warning` is emitted for it, and the cache file still exists after the round.

### User Story 2 - Real workspace edits are reverted, not fatal (Priority: P1)

As an operator, I want a QC round that edits tracked sources or creates untracked non-ignored
files to be rolled back deterministically, so the audited state is the Work state again, and the
node continues with its normal verdict.

1. **Given** a container-mode QC round modifies a tracked file or creates an untracked
   non-ignored source file, **When** the round completes, **Then** the host restores the workspace
   (`git reset --hard <preQCHead>` + `git clean -fd`), emits exactly one `session_warning` listing
   the reverted paths, and the node continues with its normal verdict.

### User Story 3 - Forged artifacts/imports still fail the node (Priority: P1)

As an operator, I must still be protected from a QC session that fabricates the measurements the
verdict is derived from.

1. **Given** a container-mode QC round mutates `artifacts` or `imports`, **When** the round
   completes, **Then** the node fails with the frozen error
   `worker runner: qc workspace tampered during read-only QC round <n>: <artifacts|imports>: <path>`
   (`<path>` is `.` for a mutated/missing/mode-changed root).

### User Story 4 - Uncommitted Work survives the restore (Priority: P1)

As an agent, the edits I made before QC but never committed (because `complete_work` does not
commit) must still be in the worktree after the QC round is restored.

1. **Given** the agent has uncommitted Work changes before the QC round (no `complete_work` commit
   exists yet), **When** the round's workspace is restored, **Then** those Work changes and new
   files are still present afterwards (the round is restored to the exact pre-round worktree, not
   to the last commit).

## Frozen Contracts

- **C1** Workspace restore is non-fatal in container mode: no code path may fail a node solely
  because the workspace (or an ignored cache inside it) changed during an audited round.
- **C2** `artifacts` / `imports` tamper stays fatal with the byte-exact message
  `worker runner: qc workspace tampered during read-only QC round <n>: <label>: <path>`
  (`<label>` is `artifacts` or `imports`; `<path>` is `.` for a missing/mutated root, otherwise
  the lexicographically smallest offending relative path).
- **C3** Restore uses `git clean -fd` only; `-x` and `-X` are forbidden so ignored caches are
  preserved, and status collection must never pass `--ignored`. Because `git clean -fd` deliberately
  skips an untracked nested repository, the restore verifies its own postcondition: any path that
  survives the reset is a restore failure, never a reported revert.
- **C4** Restore warning text:
  `worker runner: container qc round <n> restored workspace changes: <path>` with paths joined by
  `, ` and sorted lexicographically (byte-exact prefix/suffix, exactly one warning per restore).
  Reported paths are the raw `git status --porcelain -z` path bytes: filenames are never trimmed,
  so distinct identities cannot collapse. The warning is emitted only when the restore actually
  succeeded.
- **C5** The pre-round worktree is materialized as a local **QC boundary commit** before the round
  so the reset target preserves uncommitted Work. The restore rewinds the branch pointer back to the
  pre-round `HEAD` (`reset --soft`), leaving the boundary commit unreachable, so neither the
  unconditional checkpoint push (`HEAD:<epoch checkpoint branch>`) nor the final work-branch squash
  can ever publish it.
- **C6** Host-runtime QC behaviour is unchanged (`hostQCWorkspace` source baseline, the
  `qc mutated the work workspace` message, and the per-round `qc-workspace-r<n>` clone).
- **C7** Wrong-epoch, failed or unavailable restores must never fail the node: emit exactly one
  `session_warning` (`worker runner: container qc round <n>: restore workspace failed: <err>`) and
  continue. Every unavailable or failed path reports: an adapter without restore support, an empty
  anchor, a failed boundary commit, and a restore error (including surviving leftovers). A failed
  restore is never also reported as a successful one.

## Non-Goals

- Changing host-runtime QC parity (host keeps its strict snapshot tamper detection).
- Committing on behalf of the agent: the boundary commit is an internal reset anchor and is never
  published (publication still squashes onto `BaseSHA`, and the anchor is rewound out of history).
- Cleaning ignored caches (`-x`), or any change to `git status` semantics.
- Changing the host QC tamper text or the `qc mutated the work workspace` message.
- Enforcing a clean-tree policy for container gatekeepers: a gatekeeper that only writes the
  workspace keeps its own exit-code/timeout verdict, and the write is restored and warned about.
