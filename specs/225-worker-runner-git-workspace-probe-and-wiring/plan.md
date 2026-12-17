# Plan — Slice 225

## Technical Approach

1. Create `internal/worker/runner/workspace_probe.go` implementing
   `session.WorkspaceProbe`:
   - Split Git execution, environment scrubbing, porcelain `-z` parsing, path
     eligibility, stat fingerprinting, artifact walking, digest hashing, and handoff
     detail formatting into small helpers each well under the 80-line / gocognit 30
     gates.
   - Run Git with `--no-optional-locks` plus `GIT_OPTIONAL_LOCKS=0` and
     `GIT_TERMINAL_PROMPT=0`, using `status --porcelain=v1 -z -uall`.
   - Detect non-Git workspaces gracefully so fake-adapter runner tests keep their exact
     warning expectations while real repositories always get a non-empty digest.
   - Filter worktree statuses through `.git`/`.sofa` prefix exclusions and
     `internal/git.FindUnauthorizedPathsWithForbidden`.
   - Collect independent artifact entries with `filepath.WalkDir` and include
     `artifact:<rel>` in `ChangedFiles`.
   - Compute the SHA-256 digest from HEAD, sorted worktree status/stat entries, and
     sorted artifact entries.
   - Only when `IncludeHandoffDetails` is true, run `diff --stat`, `log -n 3 --stat
     --oneline`, and `status --short -uall` (4 KiB truncation) plus artifact listing.

2. Wire session configuration in `internal/worker/runner/run_attempt_helpers.go`:
   - In `buildWorkTurn` / `workAttemptParams`, carry the resolved `baseSHA` onto the
     Work attempt request for handoff diffs.
   - In `workBaseSession`, set `ContextWindowTokens` and `AutoCompactTokenLimit` from
     the worker config.
   - In `workAttemptPhaseConfig`, set `WorkspaceProbe` (built from the real-time
     `p.WorkspaceDir`, `p.ArtifactsDir`, `BaseSHA`, writable paths, and forbidden
     prefixes) and `ReadOnlyCallCap`.
   - Extend `qcRoundSettings` with effective `ContextWindow` / `AutoCompactTokenLimit`
     populated from `workerspec.EffectiveQCSettings`; set them on `qcRoundBaseSession`.
   - In `qcRoundPhaseConfig`, attach a read-only `GitWorkspaceProbe` for snapshot dedup.
   - Verify the `sofa.worker.v1` `SofaWorkerExecutor` path reaches the same
     `WorkerRunner` helpers, and add a compile-time/registration assertion in
     `sofa_session_bridge.go` if needed to keep the bridge contract explicit.

3. Follow Red → Green → Refactor:
   - Write `internal/worker/runner/workspace_probe_test.go` first with real temporary
     Git repositories (no mocked Git stdout) covering all five required scenarios plus
     wiring assertions, and confirm failure before implementation.
   - Implement the probe and wiring, then run targeted and package-wide tests.

## Files to Create / Modify

- Create `internal/worker/runner/workspace_probe.go`
- Create `internal/worker/runner/workspace_probe_test.go`
- Modify `internal/worker/runner/run_attempt_helpers.go`
- Modify `internal/worker/runner/sofa_session_bridge.go`

## Constitution Check

- Spec-first artifacts are authored before production code.
- `nib/session` stays Git-free and `os/exec`-free; the probe is implemented in the host
  runner package.
- No `//nolint` suppressions are introduced.
- Tests use real local temporary Git repositories rather than mocking CLI output.
