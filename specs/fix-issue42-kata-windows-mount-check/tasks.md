# Tasks: Plan-time Kata Windows host-mount entry check (Issue #42)

**Feature Directory**: `specs/fix-issue42-kata-windows-mount-check/`

## Phase 1 — Red: Tier 1 tests first

- [x] T001 `internal/sandbox/spec/kata_host_mounts_test.go`: fail-first inspector tests —
      499 direct entries pass, 500 fail, an over-limit subdirectory is reported by path, duplicate
      sources are inspected once, missing/unreadable sources are skipped, non-Windows hosts and
      non-`katacontainer` runtimes are untouched, and the diagnostic names the runtime, source,
      target, directory, entry count, limit, `readdir` truncation, `go_mod_cache_dir`, and the
      WSL2-native ext4 recommendation (FR-1–FR-7).
- [x] T002 `internal/planner/kata_windows_host_mounts_test.go`: real `RunPlan` tests — a Windows
      `katacontainer` sandbox with a 500-entry mount source fails with the diagnostic naming the
      sandbox address; a 10-entry source, a Linux host, and Windows `nerdctl`/`docker`/`podman`
      sandboxes all pass (FR-4–FR-6).

## Phase 2 — Green: implementation

- [x] T003 `internal/sandbox/spec/kata_host_mounts.go`: `KataWindowsHostMountEntryLimit`,
      `HostDirEntry`, `HostDirectoryReader`, `ReadHostDirectory`,
      `KataWindowsHostMountCheck`, `KataWindowsHostMountError`, and
      `ValidateKataWindowsHostMounts` with the bounded breadth-first walker.
- [x] T004 `internal/planner/kata_windows_host_mounts.go`: deterministic post-plan walk over
      `GetVertices()` visiting every `*sandboxspec.SandboxBlock` in sorted address order and
      wrapping errors with the sandbox address.
- [x] T005 `internal/planner/config.go`: `SofaConfig.hostOS` defaulted from `runtime.GOOS`,
      `SofaConfig.kataHostDirReader`, and `RunPlan` invoking `validateKataWindowsHostMounts()`.
- [x] T006 `internal/planner/module.go`: child module configs inherit `hostOS` and
      `kataHostDirReader`.

## Phase 3 — Refactor & verify

- [x] T007 `gofmt -l internal/sandbox/spec internal/planner`, `go vet ./...`,
      `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go` all pass.
- [x] T008 Write `/.sofa/artifacts/summary.md` with the change summary and verification evidence;
      tick every task in this file.

## Verification evidence

- `go test ./internal/sandbox/spec ./internal/planner -run 'KataWindowsHostMount|ReadHostDirectory|KataHostMount' -count=1` → both packages `ok`.
- `go test ./internal/sandbox/spec ./internal/planner -count=1` → both packages `ok`.
- `gofmt -l internal/sandbox/spec internal/planner` → no output (enforced by the quality gate).
- `go run ./scripts/check-go-quality.go` → exit 0: gofmt check clean, `go vet ./...` clean, and every package including
  `internal/sandbox/spec`, `internal/planner`, `internal/worker/runner`, and `internal/cli` passes `go test ./... -count=1`.
- Boundary behavior: 499 direct entries pass, 500 fail with `KataWindowsHostMountError`; a 533-entry nested directory is
  reported by its full path. Linux/darwin hosts and `docker`/`podman`/`nerdctl`/`kirk`/`host` runtimes never error.
