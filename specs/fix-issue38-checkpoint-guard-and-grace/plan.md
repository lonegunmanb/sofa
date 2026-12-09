# Plan: Pre-stage workspace guard, gitignore tool, and checkpoint remediation grace (Issue #38)

**Feature Directory**: `specs/fix-issue38-checkpoint-guard-and-grace/`

## Approach

1. **`internal/git/workspace_guard.go`** — new `WorkspaceLimiter` surface implemented by
   `*CLIAdapter`:
   - `ValidateWorkspaceLimits(ctx, workspaceDir)` reuses `StatusPaths` (porcelain `-uall`, no
     `--ignored`) so `.gitignore`d paths never appear. It short-circuits on `> 5,000` changed paths
     and otherwise `Lstat`s each path, skipping deleted paths, symlinks, and non-regular files.
   - `WorkspaceLimitError` carries the count/size evidence and implements
     `RemediableWorkspaceFailure() bool`, so `errors.As` survives wrapping across packages.
   - `stageAllPreservingExecutableModes` calls the guard before `git add -A`, which covers
     `CommitAllAndPush` (checkpoint) and QC boundary commits.
2. **`container_nesting` mirror** — `SyncWorktreeFiles` runs the guard on the source worktree before
   copying anything into the trusted repo.
3. **`internal/checkpoint`** — `Manager.SaveCheckpoint` type-asserts its adapter to
   `git.WorkspaceLimiter` and runs the guard before `BeginCheckpoint`, so a rejected workspace leaves
   zero `PENDING` records.
4. **`internal/worker/runner`** — `workerControlHooks.ValidateWorkspaceForHandoff` runs the guard on
   the trusted verdict directory before `StatusPaths`, so both `sofa_checkpoint` and
   `sofa_complete_work` fail with the typed limit error.
5. **`internal/git/gitignore.go`** — `.gitignore` read/add/remove on `*CLIAdapter`:
   - read/validate through `os.Root`, atomic temp+rename write, preserve existing lines/comments,
     de-duplicate `add`, exact-match `remove`.
   - after every host write record `sha256(bytes)` in a process-wide (host-memory) trust registry.
   - `FilterTrustedGitignore(unauth, workspaceDir)` removes `.gitignore` only when the on-disk digest
     is trusted; used by the worker hooks, the post-freeze verdict, rollback, and the checkpoint
     manager pre-check.
   - tracked-file warnings come from `git ls-files -i -c --exclude-standard -z`, compared before and
     after the write so only newly ignored tracked files are reported.
6. **`internal/session`**:
   - new `sofa_gitignore` tool (`read`/`add`/`remove`) mounted for Work sessions only, wired through
     a `GitignoreHost` interface implemented by `*git.CLIAdapter`.
   - `GateController` gains `consecutiveRemediableFailures` and `remediationGraceRemaining`; Gate 2
     consumes one grace call for non-handoff tools, keeps `sofa_complete_work`/terminate blocked, and
     re-locks when the budget is exhausted. `completeCheckpoint` resets both fields.
   - `checkpointHandler`/`completeWorkHandler`/custom-terminate validation failures call
     `RecordRemediableWorkspaceFailure` and append either the grace guidance or the explicit
     "stop retrying and call sofa_request_decision" instruction.
7. **Red → Green** — write the failing unit tests first (git, checkpoint, session, runner), then the
   implementation, then re-run the packages plus `go run ./scripts/check-go-quality.go`.

## Risks & mitigations

- **False positives on ignored or generated state** — the guard reads `git status --porcelain -uall`
  without `--ignored`; `.sofa/` host bookkeeping is skipped; deletions and symlinks are skipped.
- **A grace budget becoming a Gate 2 bypass** — grace only ever unlocks non-handoff tools, never
  `sofa_complete_work`/custom terminate, is capped at 10 calls, and resets only on a successful
  checkpoint.
- **`.gitignore` exemption used to hide arbitrary files** — only `.gitignore` is exempt, and only at
  an exact host-recorded SHA-256.
- **Ordering regressions** — every existing gate order (Gate 3 → Gate 2 → Gate 1 → board → barrier →
  quota) is preserved.

## Verification

- `go test ./internal/git/... ./internal/checkpoint/... ./internal/session/... ./internal/worker/runner/... -count=1`
- `go run ./scripts/check-go-quality.go`
