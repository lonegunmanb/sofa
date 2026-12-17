# Slice 225 — Worker Runner Git Workspace Probe and Wiring

## Overview

Implement the host-side `nib/session.WorkspaceProbe` in
`internal/worker/runner/workspace_probe.go` and wire it, together with the Stage 12b
context-window and read-only-call-cap settings, into Work and QC session configuration.
The probe produces a workflow-agnostic SHA-256 fingerprint over the real-time work
workspace and the artifact output directory without ever acquiring `.git/index.lock`.

## Requirements

1. **GitWorkspaceProbe configuration and dual-directory fingerprinting**
   - `GitWorkspaceProbeConfig` carries `WorkDir`, `ArtifactsDir`, `BaseSHA`,
     `WritablePaths`, and `ForbiddenPrefixes`.
   - The probe fingerprints both the real-time `workWorkspaceDir` (including the
     `container_nesting` `work-workspace`, never the lagging `trusted-repo`) and the
     independent `artifactsDir` (`/.sofa/artifacts` in containers, `.sofa/artifacts` on
     the host).
   - Artifact files contribute `A:<rel>:<size>:<mtime_ns>` digest entries and
     `artifact:<rel>` changed-file names.

2. **Read-only Git invocation and `-uall` expansion**
   - Every Git subprocess runs with `GIT_OPTIONAL_LOCKS=0` and
     `GIT_TERMINAL_PROMPT=0`, and prefixes arguments with `--no-optional-locks`.
   - Worktree status uses `status --porcelain=v1 -z -uall`, correctly skipping the
     second NUL-delimited origin path for rename/copy entries.
   - Untracked subdirectory files are expanded individually so editing an already
     untracked file changes the digest even when the parent directory mtime is unchanged.
   - A configured workspace that is not a Git repository degrades to an unavailable
     snapshot (empty digest, no error) so unrelated fake-adapter tests and non-Git
     environments do not receive spurious session warnings.

3. **Eligibility filtering**
   - Worktree scanning excludes `.git`, `.git/**`, `.sofa`, and `.sofa/**`.
   - Paths not matching `WritablePaths`, or matching `ForbiddenPrefixes`, are excluded
     from the digest and changed-file list through
     `internal/git.FindUnauthorizedPathsWithForbidden`.
   - The probe fingerprints at most `maxProbeStatEntries` (`5000`) worktree entries and
     appends a `W_OVERFLOW:<count>` digest marker when more eligible entries exist.

4. **On-demand handoff details**
   - `IncludeHandoffDetails == false` performs no `diff` or `log` commands.
   - `IncludeHandoffDetails == true` collects `diff --stat <BaseSHA>...HEAD` (or
     `diff --stat HEAD` when `BaseSHA` is empty), `log -n 3 --stat --oneline`, and
     `status --short -uall` truncated to 4 KiB plus the existing artifact list.

5. **Session wiring**
   - Work sessions receive `WorkspaceProbe`, `ReadOnlyCallCap`, `ContextWindowTokens`,
     and `AutoCompactTokenLimit` from the worker configuration.
   - QC sessions receive the effective QC `ContextWindowTokens` /
     `AutoCompactTokenLimit` resolved by `workerspec.EffectiveQCSettings`, plus a
     read-only `WorkspaceProbe` for same-snapshot repeated-read deduplication.
   - The `sofa.worker.v1` (`SofaWorkerExecutor`) path shares the same `WorkerRunner`
     session construction helpers, so it inherits the probe and window wiring.

6. **Boundary constraints**
   - `nib/session` remains 100% free of `os/exec`, `sofa/internal`, and the literal
     `"git"`; all process execution lives in `internal/worker/runner`.
   - No `//nolint` directives are used to bypass `funlen`/`gocognit` gates.

## Acceptance Scenarios

1. `TestGitWorkspaceProbe_UntrackedSubdirSecondEditChangesDigest`: creating and then
   editing an untracked file under `specs/213a/spec.md` produces two different digests.
2. `TestGitWorkspaceProbe_GitignoredCacheAndUnauthorizedPathDoNotChangeDigest`:
   writing to a `.gitignore`d cache and to an unauthorized `README.md` leaves the digest
   unchanged.
3. `TestGitWorkspaceProbe_ArtifactsDirWriteChangesDigestWithCleanWorktree`: writing
   `summary.md` under an independent artifacts directory changes the digest and adds
   `artifact:summary.md` to `ChangedFiles` while the worktree stays clean.
4. `TestGitWorkspaceProbe_NeverCreatesIndexLock`: 20 snapshots of a stat-dirty index
   never leave `.git/index.lock`; a pre-existing read-only `.git/index.lock` does not
   cause any snapshot error.
5. `TestGitWorkspaceProbe_HandoffDetailsIncludesDiffStatAndRecentCommits`: sampling with
   `IncludeHandoffDetails: true` returns accurate `DiffStat`, `RecentCommits`, and
   `StatusShort`.
6. Session wiring tests confirm Work/QC configs carry the probe, read-only cap, and
   effective context-window settings.
