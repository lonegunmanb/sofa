# Feature Specification: Pre-stage workspace guard, gitignore tool, and checkpoint remediation grace (Issue #38)

**Feature Directory**: `specs/fix-issue38-checkpoint-guard-and-grace/`

**Issue**: GitHub Issue #38 — `bug(git,checkpoint,session): pre-stage guard for oversized/excessive
files, checkpointPending remediation grace, and human escalation fallback`

## Problem

`git add -A` happily stages multi-gigabyte build outputs and tens of thousands of generated files,
which then block or blow up a checkpoint commit/push. Once Gate 2 (`checkpointPending`) is active the
Agent has no way to remediate the workspace either: every non-checkpoint tool is locked, so the
Agent dead-loops on a `sofa_checkpoint` that can never succeed. And `.gitignore` — the natural
remediation — is itself rejected whenever it is outside `writable_paths`, so the Agent cannot even
ignore the offending files.

## Scope

In scope:

- `internal/git` — pre-stage workspace guard (single file > 50 MiB, more than 5,000
  untracked/modified files), `.gitignore` read/add/remove host helpers with a host-recorded
  SHA-256 trust registry, and trusted-`.gitignore` filtering for `writable_paths` checks.
- `internal/checkpoint` — run the same guard before `BeginCheckpoint` so a rejected workspace never
  creates a `PENDING` checkpoint record.
- `internal/worker/runner` — run the guard before the `container_nesting` work→trusted mirror, in
  `ValidateWorkspaceForHandoff`, and mount the `sofa_gitignore` host tool.
- `internal/session` — `sofa_gitignore` protocol tool, unified consecutive remediable-failure
  counter, 10-call remediation grace budget while Gate 2 is pending, and the explicit
  `sofa_request_decision` escalation fallback after 3 remediable failures or any non-remediable /
  `git push` failure.
- Tests in every package above, plus this spec directory.

Out of scope (explicit non-goals from the issue):

- No atomic `git reset` rollback when `git push` fails.
- No push-specific timeout.
- No automatic silent deletion, and no host-initiated `.gitignore` mutation (the host only writes
  when the Agent calls `sofa_gitignore`).
- No changes to HCL schema, web UI, or suspended Stage 7 Track A IM types.

## Requirements

- **FR-1** Before `git add -A`, before mirroring `workDir` into `ledgerDir` (`container_nesting`),
  and before `BeginCheckpoint`, reject any untracked/modified regular file larger than `50 MiB`
  (naming the path and size) and any workspace with more than `5,000` untracked/modified files
  (short-circuiting and summarizing the count plus top directories/paths).
- **FR-2** The guard ignores gitignored paths (never `--ignored`/`-x`), never follows symlinks, and
  never reports deleted paths as oversized, so legitimate workspaces do not false-positive.
- **FR-3** `ValidateWorkspaceForHandoff` (used by both `sofa_checkpoint` and `sofa_complete_work`)
  enforces the same `50 MiB` / `5,000` limits.
- **FR-4** A `sofa_gitignore` host tool exposes `read`, `add`, and `remove`; `add` appends only new
  patterns without disturbing existing rules/comments, `remove` deletes exact pattern lines, and
  both warn when a pattern matches files Git still tracks.
- **FR-5** The host records the SHA-256 of every `.gitignore` it writes in host memory. `.gitignore`
  is exempt from `writable_paths` checks only while the on-disk SHA-256 matches a recorded digest;
  a direct rewrite via bash/edit changes the digest and is still rejected.
- **FR-6** A unified consecutive remediable-failure counter tracks `sofa_checkpoint` failures
  regardless of `checkpointPending`. For failures `1..3`, when `checkpointPending` is true, Gate 2
  grants `10` non-checkpoint tool calls (including `sofa_gitignore`) and keeps
  `sofa_complete_work`/terminate blocked; the 10th call re-locks Gate 2.
- **FR-7** On the 4th consecutive remediable failure, or on any non-remediable / `git push` failure,
  no grace calls are granted and the returned error explicitly tells the Agent to stop retrying and
  call `sofa_request_decision` (allowed by Issue #39).
- **FR-8** A successful `sofa_checkpoint` resets both the failure counter and the grace budget to 0.

## Success Criteria

- Unit tests prove the guard on real temp workspaces (oversized file, count, symlink, gitignored and
  deleted paths), the checkpoint `PENDING`-free rejection, the gitignore SHA-256 exemption and
  tamper detection, and the Gate 2 grace/escalation transitions.
- `go run ./scripts/check-go-quality.go` passes.
