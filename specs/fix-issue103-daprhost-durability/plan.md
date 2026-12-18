# Implementation Plan: Dapr host durability, log persistence, and child supervision

**Feature**: `specs/fix-issue103-daprhost-durability/`

## Constitution Check

| Principle | Check | Result |
| --- | --- | --- |
| I. Spec-First Delivery | `spec.md`, `plan.md`, `tasks.md` authored before production edits | PASS |
| II. Strict TDD | Negative/compat/supervision tests written and observed RED before implementation | PASS |
| III. Pure Core & Real Boundaries | Component rendering stays pure; process supervision exercised with real fake child binaries and real files | PASS |
| IV. Isolation & Security | Log files `0600`; `nib/` imports no `internal`/`cmd`/`tools`; no new secrets in logs beyond existing child output | PASS |
| V. Backward Compatibility | No CLI flag, response field, exported signature, or existing component metadata field is dropped | PASS |
| VI. Quality Gates | `funlen <= 80`, `gocognit <= 30`, `errorlint`, `noctx`, `nolintlint`; `go test -race`, `golangci-lint`, `nibboundary` | PASS |

## Old-Path Parity Table

Every replaced or extended component/caller/field is mapped before editing production code:

| Old flag / caller / field | Old behavior | New destination | Parity guarantee |
| --- | --- | --- | --- |
| `state.sqlite` metadata: `connectionString`, `actorStateStore`, `primaryEncryptionKey`, `secretStore` | Rendered in `stateStoreManifest` | Same fields in `stateStoreManifest`, plus `timeout: 10s`, `busyTimeout: 5s` | Existing keys, auth, and component name preserved verbatim |
| `nameresolution.sqlite` metadata: `connectionString` | Rendered in `WriteNameResolutionConfig` | Same `connectionString` in `WriteNameResolutionConfig`, plus `timeout: 10s`, `busyTimeout: 5s`, `updateInterval: 30s`, `cleanupInterval: 0s` | Config path, component name/version, and connection string preserved |
| `WriteComponents`, `WriteComponentsWithOptions`, `WriteNameResolutionConfig` callers | Exported signatures | Signatures unchanged; rendered YAML extended | No caller changes required |
| `managedProc.output` (`*boundedBuffer`) | `cmd.Stdout`/`cmd.Stderr` via in-memory pipe + 64 KiB buffer | `cmd.Stdout`/`cmd.Stderr` tee to `rotatingLogFile` at `<stateDir>/{daprd,scheduler}.stderr.log`; bounded tail reads raw capture, falling back to native `{daprd,scheduler}.log` | Startup errors still include `output:\n<tail>`; raw panics survive; retention bounded to 20 MiB / 3 backups / 7 days |
| `startManagedProcess(bin, args, env)` | Internal helper with one raw log path | Internal helper extended with both `nativeLogPath` (`--log-file`) and `rawLogPath` (`.stderr.log`), still used by scheduler and daprd | Both children use one path; native logs delegated to Dapr, raw streams captured separately |
| `buildDaprdArgs` / scheduler args | `--log-level=info` only | Both append `--log-file=<stateDir>/<role>.log`, `--log-file-max-size=20`, `--log-file-max-backups=3`, `--log-file-max-age=7` via shared helper | Existing args preserved; exact Issue #103 flags present for both children and paths with spaces |
| `Manager.Start` / `Manager.Stop` lifecycle | Start waits readiness; Stop stops children | Same plus per-run supervision wired after `m.started = true`; `Stop` suppresses Watch via stopping flag/stop channel | Existing callers unchanged; `Stop` idempotent |
| `daprhost.Manager` public API | `Client`, addresses/ports, tokens, `Start`, `Stop` | Same API plus `Watch() <-chan error` | Additive only |
| `internal/cli/server_cmd.go` `--dev` run loop | Waits only on `ctx.Done()` | Selects on `ctx.Done()` and `mgr.Watch()`; logs fatal child exit with tail and returns cleanly | All CLI flags and startup sequence unchanged |
| `cmd/nib/server_cmd.go` `runManagedServer` | Waits only on `ctx.Done()` | Selects on `ctx.Done()` and `mgr.Watch()`; returns error after graceful stop | All flags and API behavior unchanged |
| `cmd/nib/worker_cmd.go` `runManagedWorker` | Awaits `serveWorker` only | Supervises `mgr.Watch()` concurrently and returns fatal child error after graceful stop | Existing worker shutdown/error join preserved |
| Log files/rotation | No persistent child logs | Dapr native rotation to `<stateDir>/{daprd,scheduler}.log` (`--log-file*`); bounded/rotated raw capture at `<stateDir>/{daprd,scheduler}.stderr.log` (20 MiB, 3 backups, 7 days, `0600`); handles closed on child exit and `Stop` | No CLI flag added; fresh or existing state dirs work; paths with spaces supported |

## Technical Design

### 1. Component manifests (`nib/daprhost/components.go`)

- Introduce constants for the Dapr SQLite tuning values (`sqliteTimeout = "10s"`, `sqliteBusyTimeout = "5s"`, `nameResolutionUpdateInterval = "30s"`, `nameResolutionCleanupInterval = "0s"`).
- Append `timeout` and `busyTimeout` to `stateStoreManifest`.
- Append `timeout`, `busyTimeout`, `updateInterval`, and `cleanupInterval` to `WriteNameResolutionConfig`'s configuration map. `cleanupInterval: "0s"` is deliberate: Dapr v1.19's cleanup predicate is inverted and deletes live rows at the one-hour sweep; `ResolveID` already excludes stale rows by `lastUpdate`, and `Close` deregisters the current host.
- Verify Dapr v1.19 validation constraints: `timeout >= 1s`, `updateInterval` whole seconds, and `updateInterval - timeout >= 1s` (`30s - 10s = 20s`).

### 2. Native Dapr rotation and bounded raw stdout/stderr capture (`nib/daprhost/manager.go`, `nib/daprhost/log_rotation.go`)

- Add a shared `nativeLogArgs(logPath)` helper returning `--log-file=<logPath>`, `--log-file-max-size=20`, `--log-file-max-backups=3`, and `--log-file-max-age=7`. Append it to both `buildDaprdArgs` (`<stateDir>/daprd.log`) and the scheduler argument list (`<stateDir>/scheduler.log`).
- Keep Dapr's native `{daprd,scheduler}.log` owned by the child processes so Dapr's existing lumberjack rotation is used; the parent never holds a handle on those files and only stats their prior size for bounded diagnostics.
- Implement `rotatingLogFile` with policy 20 MiB per file, 3 timestamped backups, and 7-day max age. Open the active file `0600` with `O_APPEND` (survives reruns), call `restrictKeyFile`, rotate before exceeding the size bound, prune backups by count and age on open/rotate, and close idempotently.
- In `startManagedProcess`, create one `rotatingLogFile` at `<stateDir>/{daprd,scheduler}.stderr.log`, assign the same writer to both `cmd.Stdout` and `cmd.Stderr` (so `os/exec` uses a single pipe goroutine and ordering is preserved), and let `cmd.Wait()` finish draining output before closing the raw log and closing `proc.done`.
- `managedProc.outputString()` returns the last 64 KiB from the raw capture across active/backups, falling back to the native log tail (bounded by the native file's start offset recorded before launch). Keep the startup error format (`...\noutput:\n<tail>`) compatible.
- Supervision errors include both the raw capture path and the native log path plus the exit code and bounded tail. `Stop()` waits for child exit (which closes the raw handle) and idempotently closes it again if needed.

### 3. Child exit supervision (`nib/daprhost/manager.go`)

- Add `watchCh chan error` (buffer 1) created in `NewManager` and returned by `Watch()`.
- Add per-run `stopCh chan struct{}` and atomic stopping flag. `Start` creates a fresh `stopCh` and, only after readiness succeeds and `m.started = true`, launches a single supervisor goroutine that waits on the first of `schedProc.done`, `daprdProc.done`, or `stopCh`.
- On unexpected child exit, read the bounded log tail, format an error with child name, exit code (via `*exec.ExitError`, otherwise `exit code 0` or wrapped wait error), and send it non-blockingly to `watchCh`.
- In `Stop()`, mark stopping and close `stopCh` before signalling children, so intentional shutdown never emits on `Watch()`. Check the stopping flag/stopCh again after `<-done` to close races.
- Cancel/cleanup the supervisor when `Stop()` completes; `Stop()` and `Start()` remain mutually exclusive under `m.mu`.

### 4. CLI wiring

- `internal/cli/server_cmd.go`: in the `--dev` run phase, select on `ctx.Done()` and `mgr.Watch()`; on watch error write a clear fatal message to `cmd.ErrOrStderr()` and return the error so deferred/shutdown cleanup stops the embedded stack.
- `cmd/nib/server_cmd.go`: in `runManagedServer`, select on `ctx.Done()` and `mgr.Watch()`; on watch error log and return after `stopServer`.
- `cmd/nib/worker_cmd.go`: in `runManagedWorker`, supervise `mgr.Watch()` alongside `serveWorker`; on child exit log the fatal error, cancel worker serving/shutdown, and return the error joined with shutdown results.

## Testing Strategy

- **Component render tests (`components_test.go`)**: assert state and name-resolution YAML contain all backward-compatible keys plus the new SQLite tuning fields; parse with the real Dapr duration validation rules for `updateInterval`/`timeout`; assert no dropped metadata.
- **Process/log/supervision unit tests (`manager_test.go`)**: use real child-process fixtures (no mocks of `os/exec`) to verify:
  - both `daprd` and `scheduler` command lines contain the exact four native log flags, including a `stateDir` path containing spaces;
  - raw stdout/stderr is captured in `daprd.stderr.log`/`scheduler.stderr.log` with `0600` permissions, including 21 MiB sustained output plus final stdout/stderr panic markers, and retained files stay within the 20 MiB / 3-backup / 7-day bound;
  - raw capture appends across reruns and its handle is closed on `Stop()`;
  - startup failure output still captured in error messages;
  - unexpected exit after `Start()` fires `Watch()` with child name, exit code, and current log tail;
  - intentional `Stop()` does not fire `Watch()`;
  - premature exit during `Start()` returns a Start error and does not leave stale watch/process state;
  - repeated Start/Stop cycles remain idempotent and do not replay a previous error.
- **CLI supervision tests**: add focused tests around the supervision helper/select logic with a fake Manager watch channel or injectable watch channel, without booting real `daprd`.

## Complexity Tracking

No constitutional exceptions. All new functions will stay within `funlen <= 80` and `gocognit <= 30`, and `nib/daprhost` will keep zero imports from `sofa/internal`, `sofa/cmd`, or `sofa/tools`.
