# Slice 225 Summary — Worker Runner Git Workspace Probe and Wiring

## Changes

- Added `internal/worker/runner/workspace_probe.go` with `GitWorkspaceProbe` implementing
  `nib/session.WorkspaceProbe`:
  - Fingerprints the real-time `WorkDir` (`workWorkspaceDir`, including container-nesting
    `work-workspace`) plus an independent `ArtifactsDir`.
  - Runs every Git command with `--no-optional-locks`, `GIT_OPTIONAL_LOCKS=0`, and
    `GIT_TERMINAL_PROMPT=0`, using `status --porcelain=v1 -z -uall` so untracked
    subdirectory files are expanded individually and no `.git/index.lock` is created.
  - Excludes `.git/**` and `.sofa/**`, and filters out unauthorized paths through
    `git.FindUnauthorizedPathsWithForbidden` using writable paths and forbidden prefixes.
  - Caps worktree stat probing at 5000 entries with a `W_OVERFLOW:<count>` marker, and
    collects up to 5000 regular artifact files as `A:<rel>:<size>:<mtime_ns>` plus
    `artifact:<rel>` changed-file names.
  - Computes a SHA-256 digest over HEAD, sorted worktree entries, and sorted artifact
    entries. Non-Git workspaces degrade to an empty snapshot without warning.
  - Treats `ENOTDIR` on a Git-reported deleted descendant (for example after a tracked
    directory is replaced by a regular file) as deleted instead of aborting the snapshot;
    non-deletion `ENOTDIR` and other I/O errors still fail distinctly.
  - When `IncludeHandoffDetails` is true, collects `diff --stat <BaseSHA>...HEAD` (or
    `diff --stat HEAD`), `log -n 3 --stat --oneline`, and `status --short -uall`
    truncated to 4 KiB plus the existing artifact list.
- Wired session configuration in `internal/worker/runner/run_attempt_helpers.go`:
  - Work `SessionConfig` receives `ContextWindowTokens`, `AutoCompactTokenLimit`,
    `WorkspaceProbe`, and `ReadOnlyCallCap`; Work attempts carry the resolved `BaseSHA`
    for handoff diffs.
  - QC `SessionConfig` receives `ContextWindowTokens` and `AutoCompactTokenLimit` from
    `workerspec.EffectiveQCSettings` (preserving heterogeneous-model isolation) and a
    read-only `WorkspaceProbe` for same-snapshot dedup.
- Added shared probe constructors in `internal/worker/runner/sofa_session_bridge.go`,
  covering both direct `WorkerRunner` execution and the `sofa.worker.v1`
  `SofaWorkerExecutor` bridge path.
- Added `internal/worker/runner/workspace_probe_test.go` with real temporary Git
  repository tests for all five required probe scenarios, a directory-replaced-by-file
  regression with subsequent artifact progress, plus Work/QC wiring.
- Added Spec-First artifacts under
  `specs/225-worker-runner-git-workspace-probe-and-wiring/`.

## Verification

- `go test ./internal/worker/runner/... -run "TestGitWorkspaceProbe|TestWorker" -count=1` — PASS
- `go test -tags integration ./internal/worker/runner -run "TestGitWorkspaceProbe|TestWorkerSessionConfigWiresGitWorkspaceProbeAndWindowSettings|TestWorkerQCSessionConfigWiresGitWorkspaceProbeAndEffectiveWindowSettings" -count=1` — PASS
- `go test ./internal/worker/runner/... -count=1` — PASS
- `golangci-lint run --allow-parallel-runners ./internal/worker/runner/...` — 0 issues
- `go run ./scripts/check-go-quality.go` — PASS (gofmt, go vet, golangci-lint,
  nibboundary, and `go test ./... -count=1`)

No `//nolint` suppressions were introduced, and `nib/session` remains free of
`os/exec`, `sofa/internal`, and Git command literals.
