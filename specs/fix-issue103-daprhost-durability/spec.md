# Feature Specification: Dapr host durability, log persistence, and child supervision

**Feature Directory**: `specs/fix-issue103-daprhost-durability/`

**Issue**: GitHub Issue #103 — `fix(nib/daprhost): prevent nr(sqlite/v1) 60m self-eviction, persist daprd/scheduler logs to disk, supervise unexpected child exits, and set SQLite busyTimeout`

**Status**: Implementing

## Problem

An embedded `daprd` running with `nameresolution.sqlite` self-evicts one hour after startup. The captured production failure is:

```text
level=error msg="Failed to update host registration: context deadline exceeded" component="nr (sqlite/v1)"
level=info  msg="Removed 1 expired rows" component="nr (sqlite/v1)"
level=error msg="Failed to update host registration: host registration lost" component="nr (sqlite/v1)"
level=fatal msg="Host registration lost" component="nr (sqlite/v1)"
```

Investigation of the pinned `github.com/dapr/dapr v1.19.0` / `components-contrib v1.19.0` sources found three contributing defects:

1. **Inverted name-resolution cleanup predicate**: `nameresolution/sqlite` runs `DELETE FROM hosts WHERE unixepoch(CURRENT_TIMESTAMP) - last_update < <updateInterval>`, which deletes *fresh* host rows and keeps expired rows. At the first hourly cleanup sweep, the live host row is removed; the next renewal updates zero rows and triggers fatal `Host registration lost`. Upstream fix PR `dapr/components-contrib#4752` is still open, so configuration must avoid the defective sweep (`cleanupInterval: "0s"`). `ResolveID` already filters hosts by `last_update`, and `Close` deregisters cleanly, so disabling the sweep does not leave live lookups reading stale rows.
2. **Tight default SQLite contention settings**: `nameresolution.sqlite` defaults to `timeout=1s` and `busyTimeout=800ms` (and `updateInterval=5s`). Sibling `state.sqlite` defaults to `timeout=20s` and `busyTimeout=2s`. Transient CPU/SQLite write contention can exceed one second and make a registration renewal fail with `context deadline exceeded`.
3. **No durable child logs or exit supervision**: `daprd` and `scheduler` receive no `--log-file` flags, so Dapr's native structured logs are only written to stdout/stderr, which are currently copied through an in-memory pipe into a bounded buffer that is discarded after startup. Raw Go runtime panics/fatals bypass Dapr's structured logger and are also lost. If a child exits after startup, `sofa server --dev` (and `cmd/nib`) keeps running as a zombie returning `connection refused` to callers.

## Requirements

### FR-1 — Durable SQLite metadata on both components

- `state.sqlite` (`components/statestore.yaml`) MUST keep its existing `connectionString`, `actorStateStore`, `primaryEncryptionKey`, and `secretStore` wiring, and add:
  - `timeout: "10s"`
  - `busyTimeout: "5s"`
- `nameresolution.sqlite` (`dapr-config.yaml`) MUST keep its existing `connectionString` and add:
  - `timeout: "10s"`
  - `busyTimeout: "5s"`
  - `updateInterval: "30s"` (whole seconds and `updateInterval - timeout >= 1s`, matching Dapr validation)
  - `cleanupInterval: "0s"` (disable the Dapr v1.19 inverted cleanup sweep that causes the 60-minute self-eviction)

### FR-2 — Persistent native logs and bounded/rotated raw stdout/stderr capture

- Both child processes MUST receive Dapr's native rotation flags (using the manager's state directory, which production callers populate with `<project-state>/dapr/`):
  - `daprd`: `--log-file=<stateDir>/daprd.log`
  - `scheduler`: `--log-file=<stateDir>/scheduler.log`
  - Both: `--log-file-max-size=20`, `--log-file-max-backups=3`, `--log-file-max-age=7`
- Raw `cmd.Stdout` and `cmd.Stderr` MUST be teed into separate bounded/rotated files `<stateDir>/daprd.stderr.log` and `<stateDir>/scheduler.stderr.log`, never into Dapr's native `--log-file` path, so Go runtime `panic:` / `fatal error:` stack traces are retained without unbounded disk growth.
- Raw capture retention policy: at most 20 MiB per file, 3 backups, and 7-day maximum backup age. Rotations MUST preserve the newest stdout/stderr markers in the active `.stderr.log`, and sustained output MUST keep total retained bytes within `20 MiB * (3 + 1)` per child.
- Native and raw log files MUST be created/appended with `0600` permissions (and restricted on Windows through the existing `restrictKeyFile` helper), so prior logs survive restarts. Paths containing spaces MUST work without shell splitting.
- Startup failure messages and supervision errors MUST still include a bounded tail (64 KiB) read from the raw capture, falling back to the native log when raw capture is empty.
- Raw capture file handles MUST be closed exactly once on `Stop()` and when a child exits; child output copying MUST be complete before exit is reported.

### FR-3 — Unexpected child exit supervision

- `Manager.Watch() <-chan error` MUST emit an error immediately if `daprd` or `scheduler` exits after `Start()` succeeded.
- The error MUST identify the child, include its exit code, and include the tail of its log file.
- `Watch()` MUST NOT emit on an intentional `Stop()`.
- `sofa server --dev`, managed `cmd/nib` server, and managed `cmd/nib` worker MUST consume `Watch()` and shut down cleanly with a clear error instead of running indefinitely after a child death.

### Non-Goals / Boundaries

- No new CLI flags.
- No public package imports from `internal/`, `cmd/`, or `tools/` inside `nib/**` (`[NIB001]`/`[NIB002]`).
- No changes to unrelated actors, scheduler, or Dapr component types.

## Acceptance Criteria

1. Generated `statestore.yaml` contains `timeout: 10s` and `busyTimeout: 5s` while preserving all existing metadata and auth.
2. Generated `dapr-config.yaml` contains `timeout: 10s`, `busyTimeout: 5s`, `updateInterval: 30s`, and `cleanupInterval: 0s`, satisfying Dapr's duration constraints.
3. Both `daprd` and `scheduler` command lines include `--log-file=<stateDir>/<role>.log`, `--log-file-max-size=20`, `--log-file-max-backups=3`, and `--log-file-max-age=7`, including when `stateDir` contains spaces.
4. Raw `daprd` / `scheduler` stdout and stderr are captured in `<stateDir>/{daprd,scheduler}.stderr.log` with `0600` permissions, bounded by the 20 MiB / 3 backups / 7-day policy, and final stdout/stderr markers survive sustained output past the threshold.
5. Startup errors still report a bounded tail of child output.
6. An unexpected child exit after `Start()` produces exactly one `Watch()` error containing the child name, exit code, native and raw log paths, and bounded tail; intentional `Stop()` emits nothing.
7. `sofa server --dev` and managed `cmd/nib` server/worker exit cleanly with a fatal child-exit message when a child dies.

## Backward Compatibility

- Existing exported `daprhost` APIs (`NewManager`, `Start`, `Stop`, `Client`, token/address/port accessors, `WriteComponents`, `WriteComponentsWithOptions`, `WriteNameResolutionConfig`) keep their signatures.
- Existing `Options`, component names, metadata keys, auth wiring, and all CLI flags remain unchanged.
- Startup diagnostics continue to include `output:` plus bounded child output.
