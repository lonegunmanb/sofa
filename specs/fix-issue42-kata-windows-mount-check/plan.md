# Implementation Plan: Plan-time Kata Windows host-mount entry check (Issue #42)

**Feature Directory**: `specs/fix-issue42-kata-windows-mount-check/`

## Approach

Add one pure package-level inspector next to the existing sandbox mount-budget estimator, then
call it from the planner's existing post-plan validation path. `SofaConfig.RunPlan` already runs
`validateMountBudgets()` after `golden.BaseConfig.RunPlan()` returns, when every block is decoded
and each `sandbox` block exposes its evaluated `runtime` and `mount` list. The new check visits
the planned sandbox vertices in sorted address order, so it does not depend on which worker binds
the sandbox.

The inspector never touches Dapr, containers, or the apply path. Filesystem access is limited to
`os.ReadDir` on the configured mount sources, and only after the host OS is known to be Windows
and the runtime `katacontainer`, so Linux/macOS plans pay no filesystem cost.

## Files

- `internal/sandbox/spec/kata_host_mounts.go` (new)
  - `KataWindowsHostMountEntryLimit = 500`.
  - `HostDirEntry{Name, IsDir}` and `HostDirectoryReader func(dir string) ([]HostDirEntry, error)`:
    the injectable seam. `ReadHostDirectory` adapts `os.ReadDir` and reports `IsDir` from the real
    entry type (symlinks are not followed).
  - `KataWindowsHostMountCheck{HostOS string, DirectoryLimit int, ReadDir HostDirectoryReader}`:
    the injectable host OS and entry counter/reader. An empty `DirectoryLimit` defaults to the
    safe limit and a nil `ReadDir` defaults to `ReadHostDirectory`; an empty/other `HostOS` is
    treated as non-Windows (the planner supplies `runtime.GOOS` in production).
  - `ValidateKataWindowsHostMounts(runtime, mounts, check) error`: no-op unless the host OS is
    Windows and the runtime is `katacontainer`. Deduplicates sources, walks each source
    breadth-first, counts direct entries per directory, and returns
    `*KataWindowsHostMountError` for the first directory at or above the limit.
  - `KataWindowsHostMountError` renders the actionable diagnostic (runtime, source, target,
    offending directory, entry count, limit, `readdir` truncation, omit `go_mod_cache_dir`, use a
    WSL2-native ext4 path).
- `internal/sandbox/spec/kata_host_mounts_test.go` (new): validator Tier 1 tests with an in-memory
  directory tree (no real filesystem, no host-OS dependence).
- `internal/planner/kata_windows_host_mounts.go` (new): deterministic walk over `GetVertices()`
  visiting every `*sandboxspec.SandboxBlock` in sorted address order, calling the inspector with
  the config's `hostOS` and `kataHostDirReader`; wraps errors with the sandbox address.
- `internal/planner/config.go`: `SofaConfig` gains `hostOS` (default `runtime.GOOS`) and
  `kataHostDirReader` (default nil → `os.ReadDir`); `NewSofaConfig` initializes `hostOS`;
  `RunPlan` calls `validateKataWindowsHostMounts()` after `validateMountBudgets()`.
- `internal/planner/module.go`: child module configs inherit `hostOS` and `kataHostDirReader` so
  nested workflows keep the same deterministic plan behavior.
- `internal/planner/kata_windows_host_mounts_test.go` (new): real `RunPlan` tests with injected
  Windows host OS and fake directory reader — under-limit passes, over-limit fails with the
  diagnostic (naming the sandbox address), non-Windows and non-`katacontainer` plans unaffected.

## Walker semantics

- Only direct children are counted; the child list is what virtiofsd must return.
- Directory entries are queued for inspection; symlinked directories are not followed, matching
  `filepath.WalkDir` semantics and avoiding cycles.
- `os.ReadDir` errors (missing source, permission denied, path is a file) are skipped: the source
  may be materialized only at apply time, and apply already reports those failures.
- The walk stops at the first offending directory, so a module-cache mount fails fast at the
  overflowing level instead of walking the whole tree.

## Testing (Red → Green → Refactor)

1. Red: write `kata_host_mounts_test.go` (sandbox) and `kata_windows_host_mounts_test.go`
   (planner). The sandbox tests fail to compile until the inspector exists; the planner tests fail
   because `RunPlan` accepts a 500-entry Windows Kata mount.
2. Green: add the inspector constants/types, default reader, walker, and error; wire the planner.
3. Refactor: keep the limit, walker, and diagnostic in one file; reuse the existing worker/sandbox
   enumeration instead of duplicating block traversal.

## Risks

- The entry limit is a conservative compatibility guard calibrated to the reported ~533-entry
  truncation, not a kernel constant; `>= 500` leaves headroom.
- A mount source that is absent at Plan time cannot be inspected; the check is best-effort and
  never turns a previously successful plan into a new failure for missing paths.
- Walking a very large module cache can be slow, but the walk aborts at the first overflowing
  directory, and the check only runs on Windows for `katacontainer`.
