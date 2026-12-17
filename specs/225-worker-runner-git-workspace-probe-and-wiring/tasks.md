# Tasks — Slice 225

- [x] T001 Read the Stage 12b README, anti-amnesia design, Slice 225 blueprint, and inspect the workspace probe/session contracts and existing wiring points.
- [x] T002 Author `spec.md`, `plan.md`, and `tasks.md` for Slice 225.
- [x] T003 Write failing real-Git-repository tests in `internal/worker/runner/workspace_probe_test.go` covering untracked subdirectory edits, `.gitignore`/unauthorized filtering, artifact-only progress, zero `index.lock`, and handoff details.
- [x] T004 Add failing wiring tests proving Work and QC session configs carry the probe, read-only cap, and effective context-window settings.
- [x] T005 Implement `GitWorkspaceProbe` in `internal/worker/runner/workspace_probe.go` with `--no-optional-locks`, `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, `-uall`, dual-directory fingerprinting, eligibility filtering, 5000-entry cap, and on-demand handoff details.
- [x] T006 Wire `WorkspaceProbe`, `ReadOnlyCallCap`, `ContextWindowTokens`, and `AutoCompactTokenLimit` into Work and QC session configuration in `run_attempt_helpers.go`, and verify/align the `sofa.worker.v1` bridge path.
- [x] T007 Run `go test ./internal/worker/runner/... -run "TestGitWorkspaceProbe|TestWorker" -count=1` and `go test ./internal/worker/runner/... -count=1`.
- [x] T008 Run `go run ./scripts/check-go-quality.go`, fix any quality findings, tick all tasks, and write the summary artifact.
- [x] T009 Resolve QC-001: treat `ENOTDIR` on Git-reported deleted descendants of a directory replaced by a file as deleted while preserving genuine I/O errors, and add a real-Git regression covering the replacement and a subsequent artifact write.
