# Tasks: Pre-stage workspace guard, gitignore tool, and checkpoint remediation grace (Issue #38)

**Feature Directory**: `specs/fix-issue38-checkpoint-guard-and-grace/`

Legend: `[x]` complete (test + implementation + verification evidence below the task).

## Story 1 — Pre-stage workspace guard (50 MiB / 5,000 files)

- [x] T001 (Red) `internal/git/workspace_guard_test.go` covers oversized single file (path + size in
      message, `WorkspaceLimitError`, remedial class), > 5,000 changed paths (count + top directories +
      sample paths), symlinks/deletions/`.sofa` bookkeeping skipped, gitignored payload ignored,
      normal workspace accepted, non-git workspace tolerated, and guard-before-`git add -A` ordering.
- [x] T002 (Green) `internal/git/workspace_guard.go`: `MaxStagedFileBytes = 50 MiB`,
      `MaxStagedFiles = 5000`, `WorkspaceLimitError` (+`RemediableWorkspaceFailure()`),
      `WorkspaceLimiter`, `ValidateWorkspaceLimits`, `FormatBytes`, `IsRemediableWorkspaceFailure`.
- [x] T003 (Green) `stageAllPreservingExecutableModes` runs the guard before `git add -A`, covering
      `CommitAllAndPush` (checkpoint) and `CommitQCBoundary`.
- [x] T004 (Red/Green) `SyncWorktreeFiles` guards the source worktree before mirroring in
      `container_nesting` mode — `TestSyncWorktreeFilesRejectsOversizedSourceBeforeMirroring`.
- [x] T005 (Red/Green) `checkpoint.Manager.SaveCheckpoint` guards before `BeginCheckpoint` —
      `TestSaveCheckpointGuardRejectionCreatesNoPendingRecord` asserts zero PENDING records, zero
      branch registration, zero commits.
- [x] T006 (Red/Green) `workerControlHooks.ValidateWorkspaceForHandoff` enforces the same limits for
      both `sofa_checkpoint` and `sofa_complete_work` —
      `TestValidateWorkspaceForHandoffEnforcesPreStageGuard`.

## Story 2 — `sofa_gitignore` host tool with SHA-256 exemption

- [x] T007 (Red/Green) `internal/git/gitignore_test.go`: read content/patterns, add preserves comments
      and de-duplicates, remove deletes exact matches only, tracked-file warning emitted for newly
      ignored tracked files, direct tampering revokes trust, symlink and bad-pattern rejection.
- [x] T008 (Green) `internal/git/gitignore.go`: `ReadGitignore`/`UpdateGitignore` through `os.Root`
      with atomic temp+rename, mode preservation, host-memory SHA-256 trust registry,
      `GitignoreTrusted`, `FilterTrustedGitignore`.
- [x] T009 (Green) `FilterTrustedGitignore` applied in `workerControlHooks.ValidateWorkspaceForHandoff`,
      `rollbackUnauthorizedState`, the post-freeze step-2b check, and the checkpoint manager
      pre-check — `TestSaveCheckpointExemptsHostWrittenGitignoreOnly`,
      `TestValidateWorkspaceForHandoffExemptsHostWrittenGitignore`.
- [x] T010 (Red/Green) `internal/session/gitignore_test.go` +
      `internal/session/gitignore.go`: `sofa_gitignore` (`read`/`add`/`remove`) mounted for Work
      sessions only (never read-only QC), strict JSON schema, host-error surfacing.
- [x] T011 (Green) wired through `WorkProtocolOptions.GitignoreHost`/`GitignoreWorkspaceDir`,
      `WorkSessionConfig`, `RunWorkPhase`, and `gitignoreEditorFor(r.deps.GitAdapter)` (host-mode
      workspace only).

## Story 3 — Gate 2 remediation grace and human escalation

- [x] T012 (Red) `internal/session/remediation_test.go`: grace granted on a remediable rejection while
      Gate 2 is pending, 10-call budget consumed then Gate 2 re-locks, completion/terminate stay
      blocked, 4th consecutive failure escalates, non-remediable (`git push`) failure never grants
      grace, typed `WorkspaceLimitError` granted grace, counters reset on checkpoint success,
      `sofa_gitignore` callable inside the budget.
- [x] T013 (Green) `internal/session/remediation.go`: `RemediationGraceCalls = 10`,
      `maxConsecutiveRemediableWorkspaceFailures = 3`, `RemediationOutcome`,
      `RecordRemediableWorkspaceFailure`, grace consumption, escalation guidance.
- [x] T014 (Green) Gate 2 in `PreToolUse`/`WrapHostTool` consumes grace for non-handoff tools only and
      switches to the escalation denial once the budget is exhausted; `completeCheckpoint` resets the
      counters.
- [x] T015 (Green) `checkpointHandler`, `completeWorkHandler`, and `WrapCustomTerminateHandler` record
      failures and append the grace or `sofa_request_decision` guidance.

## Story 4 — Non-goals honored

- [x] T016 No atomic `git reset` rollback on `git push` failure (unchanged).
- [x] T017 No push-specific timeout (unchanged).
- [x] T018 No automatic silent deletion and no host-initiated `.gitignore` mutation: the host writes
      `.gitignore` only when the Agent calls `sofa_gitignore`.

## Verification

- [x] T019 `gofmt`/`go vet` clean for every touched package.
- [x] T020 `go test ./internal/git/ ./internal/checkpoint/ ./internal/session/ ./internal/worker/runner/ -count=1` passes.
- [x] T021 `go run ./scripts/check-go-quality.go` passes.
- [x] T022 `summary.md` written to `/.sofa/artifacts/summary.md`.
