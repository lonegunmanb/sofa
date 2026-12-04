# Tasks: Restore Container QC Workspace Instead of Failing on Tool Caches

**Feature Directory**: `specs/issue-15-container-qc-workspace-restore/`
**Prerequisite**: `specs/issue-15-container-qc-workspace-restore/spec.md`

Legend: every story lists failing tests **before** implementation tasks (Constitution II).

## Story 1 — Host-side Git restore surface (`internal/git`)

### Tests first (RED)

- [x] T1.1 `internal/worker/runner/host_qc_test.go`:
      `TestContainerQCBoundaryAndRestorePreservesIgnoredCaches` — a real repo with
      `.gitignore` entries `web/node_modules/` and `__pycache__/`; write an ignored cache file,
      create the boundary commit, mutate the tracked file and add an untracked source file,
      restore → no error, cache survives, tracked file is committed content again, untracked file
      is gone, returned path list holds exactly the two reverted paths.
- [x] T1.2 `internal/worker/runner/host_qc_test.go`:
      `TestContainerQCBoundaryRestorePreservesUncommittedWorkState` — a dirty worktree (modified
      tracked file + untracked `src/feature.go`) **before** the boundary commit; QC junk is added
      and `src/feature.go` deleted during the round; restore → pre-round Work state intact, junk
      gone, `HEAD` equals the boundary SHA.

### Implementation

- [x] T1.3 `internal/git/adapter.go`: narrow `QCWorkspaceRestorer` interface
      (`CommitQCBoundary`, `RestoreWorkspaceToCommit`) kept out of `Adapter` so unrelated
      container-mode fakes stay untouched.
- [x] T1.4 `internal/git/cli.go`: `CommitQCBoundary` (`git add -A` without `-f`, deterministic
      `-c user.name/user.email/commit.gpgsign` author overrides, `--no-verify`, no commit when the
      tree is clean) and `RestoreWorkspaceToCommit` (`StatusPaths` → validate SHA →
      `reset --hard` → `clean -fd`, never `-x`/`-X`, sorted de-duplicated path payload).

## Story 2 — Restore-aware container guard (`internal/worker/runner/host_qc.go`)

### Tests first (RED)

- [x] T2.1 `internal/worker/runner/host_qc_test.go`:
      `TestContainerQCGuardSnapshotsOnlyArtifactsAndImports` — a `workspace` mutation passes
      verification while an `artifacts` and an `imports` mutation each return the byte-exact frozen
      tamper error.

### Implementation

- [x] T2.2 `internal/worker/runner/host_qc.go`: `qcWorkspaceRestorer` consumer-boundary interface,
      `containerQCWorkspace.{PreQCHead, Restorer, BoundaryErr}`, artifact/import-only baseline,
      `captureContainerQCGuard(..., round, restorer)` recording `PreQCHead`,
      `verify()` limited to `artifacts`/`imports`, and `restoreWorkspace` emitting C4/C7 warnings
      without ever returning an error.
- [x] T2.3 `internal/worker/runner/export_test.go`: expose the guard to the external test package so
      T2.1 can drive real directories.

## Story 3 — Non-fatal workspace mutations in container mode (`worker_runner.go`)

### Tests first (RED)

- [x] T3.1 `internal/worker/runner/node_container_test.go`: QC round writes an ignored-looking cache
      path plus an untracked source file → node succeeds, restore runs with the recorded pre-QC
      SHA, exactly one `session_warning` with the C4 text.
- [x] T3.2 `internal/worker/runner/node_container_test.go`: rewrite
      `TestWorkerRunnerContainerGatekeeperCleanTreeTamperIsRejected` into
      `TestWorkerRunnerContainerGatekeeperWorkspaceWritesAreRestored` (warning + restore, node
      continues) and add the `imports` tamper case next to the existing `artifacts` one.
- [x] T3.3 `internal/worker/runner/nesting_workspace_test.go`: update
      `TestRunnerContainerQCAuditIsInPlaceAndTamperRejected` and
      `TestRunnerContainerQCGatekeeperWritesAreTamperRejected` to assert success + restore +
      warning; extend `fakeGitAdapter` (`runner_test.go`) with the restore surface and call
      recorders without touching `statusDirs` semantics.
- [x] T3.4 `internal/worker/runner/nesting_workspace_integration_test.go` (`//go:build integration`):
      the container-QC in-place write expectation becomes the restore behaviour.

### Implementation

- [x] T3.5 `internal/worker/runner/worker_runner.go`: capture → run → restore → verify ordering for
      the per-command gatekeeper window, `runQCRound`, and the QC negotiation attempt; delete the
      `gkFail.DirtyFiles` fatal branch and route its diagnostics through the restore warning.

## Story 4 — Verification

- [x] T4.1 `gofmt -l .` prints nothing.
- [x] T4.2 `go vet ./...` clean.
- [x] T4.3 `go test ./internal/git/... ./internal/worker/runner/... -count=1` green, plus
      `go test ./internal/worker/runner -run 'ContainerQC|Restore|Tamper' -count=1`.
- [x] T4.4 `go test ./... -count=1` green.
- [x] T4.5 `go vet -tags=integration ./internal/git/... ./internal/worker/runner/...` compile-clean.
- [x] T4.6 `specs/057-shared-epoch-container-and-exec-runner/spec.md` amended (contract #9, User
      Story 3, invariants/failure table) and `/.sofa/artifacts/summary.md` written.

## QC repair round 1 (blockers QC-001 … QC-006)

### Tests first (RED)

- [x] T5.1 `internal/worker/runner/host_qc_test.go`:
      `TestContainerQCBoundaryStaysOutOfCheckpointAndPublishedHistory` — real Git workspace with
      uncommitted Work plus a bare remote; after commit/restore and an unconditional
      `CommitAllAndPush`-style push the remote epoch branch and the squashed work branch contain no
      `sofa qc boundary` commit, while the pre-round Work state is what gets published (QC-001).
- [x] T5.2 `internal/worker/runner/host_qc_test.go`:
      `TestContainerQCRestoreReportsExactPathsAndRejectsLeftovers` — whitespace-bearing filenames
      survive verbatim and an untracked nested repository left by `git clean -fd` is a restore
      failure, not a silent success (QC-005).
- [x] T5.3 `internal/worker/runner/host_qc_test.go`: `TestContainerQCGuardDetectsProtectedRootMutations`
      — chmod of the `artifacts` root, type swap of an empty `imports` root and root removal all
      report the frozen C2 message with `.` (QC-004).
- [x] T5.4 `internal/worker/runner/host_qc_test.go`: `TestContainerQCGuardRestoreOutcomes` — boundary
      error, missing restorer, empty anchor and restore error each emit exactly one C7 warning and
      report `Failed`, never a C4 success (QC-002).
- [x] T5.5 `internal/worker/runner/node_container_test.go`:
      `TestWorkerRunnerContainerQCRestoreFailuresNeverFailTheNode` — the runner-level C7 paths keep
      the node's normal verdict (QC-002).
- [x] T5.6 `internal/worker/runner/node_container_test.go`:
      `TestWorkerRunnerContainerQCWorkspaceWritesAreRestored` asserts the ignored cache written
      *during* the window still exists when the warning fires (QC-006).
- [x] T5.7 `internal/worker/runner/node_container_test.go`:
      `TestWorkerRunnerContainerGatekeeperWorkspaceWritesAreRestored` with a zero gatekeeper rework
      budget: a clean-tree gatekeeper that writes the workspace still passes the node (QC-003).
- [x] T5.8 `internal/sandbox/runtime/podman_test.go`:
      `TestPodmanEngineExecGatekeeperIgnoresWorkspaceWrites` — the exec gatekeeper reports only its
      own exit-code/timeout outcome (QC-003).
- [x] T5.9 `internal/worker/runner/node_container_test.go`:
      `TestWorkerRunnerContainerQCNegotiationWorkspaceWritesAreRestored` — the negotiation window
      restores against its own anchor with exactly one warning and the node keeps its verdict
      (QC-006); driven by the new `workNegotiationScript` / `qcNegotiationScript` harness hooks in
      `nesting_workspace_test.go`.

### Implementation

- [x] T5.10 `internal/git/adapter.go`: `QCBoundary{Anchor, PreHead, Synthetic}` + `QCWorkspaceRestorer`
      restated in terms of it.
- [x] T5.11 `internal/git/cli.go`: `CommitQCBoundary` records the pre-round `HEAD`; the restore reports
      raw porcelain path bytes, keeps `clean -fd` without `-x`/`-X`, verifies the postcondition, and
      rewinds the branch pointer to `PreHead` so the synthetic anchor stays unreachable.
- [x] T5.12 `internal/worker/runner/host_qc.go`: container-only protected-root metadata comparison,
      `qcRestoreOutcome`, one C7 warning per unavailable/failed restore, C4 only on success.
- [x] T5.13 `internal/worker/runner/worker_runner.go`: remove the `DirtyFiles` fallback so a restored
      window can never also report a successful C4 restore, and restore before verify in every
      audited window.
- [x] T5.14 `internal/sandbox/runtime/podman.go`: `execGatekeeper` no longer enforces the clean-tree
      policy in existing-container mode; host-runtime gatekeepers keep it.

### Verification

- [x] T5.15 `gofmt -l internal cmd` prints nothing; `go vet ./...` clean.
- [x] T5.16 `go test ./internal/worker/runner/ ./internal/git/ ./internal/sandbox/runtime/ -count=1`
      green.
- [x] T5.17 `go run ./scripts/check-go-quality.go` green (full `go test ./...`).
