# Tasks: Windows host tool to record Git executable mode (Issue #25)

**Feature Directory**: `specs/fix-issue25-windows-git-chmod/`

All tasks completed.

## Phase 1 — Tier 1 tests first (Red)

- [x] T001 Write `internal/git/cli_exec_mode_test.go`: `SetExecutableMode` stages then records
      `--chmod=+x` (default) and `--chmod=-x`, rejects fenced paths with zero Git calls, and fails on
      empty input.
- [x] T002 Write `TestCommitAllAndPushPreservesExecutableIndexModes` and
      `TestCommitQCBoundaryPreservesExecutableIndexModes`: `update-index --chmod=+x` must run **after**
      `add -A`, and the commit must be created from the preserved index.
- [x] T003 Write `TestStageAllPreservingExecutableModesDropsDeletedPaths`: index paths that disappear
      after `add -A` are not re-applied.
- [x] T004 Write `internal/session/git_chmod_test.go`: mount matrix (Windows Work session mounts; QC,
      Linux/macOS, missing setter, missing host workspace do not), default `+x`, explicit `-x`,
      fenced-path table, `writable_paths` semantics, unknown-argument rejection, host Git failure.
- [x] T005 Confirm each new test fails for the expected reason before implementing.

## Phase 2 — Git layer (Green)

- [x] T006 Add `normalizeWorkspaceRelPaths` / `validateStrictWorkspaceRelPath` with `:`, exact
      canonical-form and per-segment case-insensitive `.git` rejection.
- [x] T007 Implement `CLIAdapter.SetExecutableMode` (`git add --` then
      `git update-index --chmod=+x|-x --`) and the `ExecutableModeSetter` interface in
      `internal/git/adapter.go`.
- [x] T008 Implement `stageAllPreservingExecutableModes` / `indexExecutablePaths` /
      `indexCachedPaths` (`ls-files --stage -z`, `ls-files --cached -z`, `core.quotepath=false`).
- [x] T009 Replace `git add -A` with the preserving stage in `CommitQCBoundary` and
      `CommitAllAndPush`.

## Phase 3 — Session gate and tool (Green)

- [x] T010 Add `isReadOnlyQCSessionRole`, `normalizeGitChmodPath`, `validateGitChmodPaths`,
      `gitChmodPathWritable` and `pathWithinRoot` to `internal/session/gates.go`.
- [x] T011 Add `internal/session/git_chmod.go`: `ToolSofaGitChmod`, `GitExecutableModeSetter`,
      `gitChmodHostOS`, `gitChmodMountable`, schema and strict-decode handler (QC and non-Windows
      rejections, `executable` default `true`, accepted JSON with `mode`).
- [x] T012 Extend `WorkProtocolOptions`/`WorkProtocolTools` and `WorkSessionConfig`/`RunWorkPhase`
      with `HostWorkspaceDir`, `SessionRole`, `HostOS`, `GitExecutableMode`.

## Phase 4 — Worker wiring

- [x] T013 Supply `hostGitWorkspaceDir` only in `p.HostMode` and wire
      `gitExecutableModeSetterFor` into `session.WorkSessionConfig`.
- [x] T014 Confirm container sessions and fake adapters leave the tool disabled.

## Phase 5 — Tier 2 real-Git integration

- [x] T015 Add `internal/git/cli_exec_mode_integration_test.go` (`//go:build integration`):
      `SetExecutableMode` yields `100755`/`100644` in `git ls-files --stage`.
- [x] T016 Assert `CommitQCBoundary` and `CommitAllAndPush` keep `100755` in `git ls-tree HEAD`.

## Phase 6 — Verification

- [x] T017 `gofmt` all touched files.
- [x] T018 `go build ./...`.
- [x] T019 `go test ./internal/git/... ./internal/session/... ./internal/worker/runner/... -count=1`.
- [x] T020 `go test -tags integration ./internal/git/ -run 'ExecutableMode|CommitsPreserve' -count=1`.
- [x] T021 `go run ./scripts/check-go-quality.go`.
- [x] T022 Write `/.sofa/artifacts/summary.md`.
