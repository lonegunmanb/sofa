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
| `managedProc.output` (`*boundedBuffer`) | `cmd.Stdout`/`cmd.Stderr` via in-memory pipe + 64 KiB buffer | Direct `*os.File` append to `<stateDir>/{daprd,scheduler}.log`; bounded tail read helper (`tailLogFile`) | Startup errors still include `output:\n<tail>`; no in-memory pipe |
| `startManagedProcess(bin, args, env)` | Internal 3-arg helper | Internal helper extended with log path (or sibling `startManagedProcessWithLog`), still used by scheduler and daprd | Both child processes remain started through one helper |
| `Manager.Start` / `Manager.Stop` lifecycle | Start waits readiness; Stop stops children | Same plus per-run supervision wired after `m.started = true`; `Stop` suppresses Watch via stopping flag/stop channel | Existing callers unchanged; `Stop` idempotent |
| `daprhost.Manager` public API | `Client`, addresses/ports, tokens, `Start`, `Stop` | Same API plus `Watch() <-chan error` | Additive only |
| `internal/cli/server_cmd.go` `--dev` run loop | Waits only on `ctx.Done()` | Selects on `ctx.Done()` and `mgr.Watch()`; logs fatal child exit with tail and returns cleanly | All CLI flags and startup sequence unchanged |
| `cmd/nib/server_cmd.go` `runManagedServer` | Waits only on `ctx.Done()` | Selects on `ctx.Done()` and `mgr.Watch()`; returns error after graceful stop | All flags and API behavior unchanged |
| `cmd/nib/worker_cmd.go` `runManagedWorker` | Awaits `serveWorker` only | Supervises `mgr.Watch()` concurrently and returns fatal child error after graceful stop | Existing worker shutdown/error join preserved |
| Log files/rotation | No persistent child logs | Append-only `<stateDir>/daprd.log` and `<stateDir>/scheduler.log` (`0600`), closed on child exit and `Stop` | No CLI flag added; fresh or existing state dirs work |

## Technical Design

### 1. Component manifests (`nib/daprhost/components.go`)

- Introduce constants for the Dapr SQLite tuning values (`sqliteTimeout = "10s"`, `sqliteBusyTimeout = "5s"`, `nameResolutionUpdateInterval = "30s"`, `nameResolutionCleanupInterval = "0s"`).
- Append `timeout` and `busyTimeout` to `stateStoreManifest`.
- Append `timeout`, `busyTimeout`, `updateInterval`, and `cleanupInterval` to `WriteNameResolutionConfig`'s configuration map. `cleanupInterval: "0s"` is deliberate: Dapr v1.19's cleanup predicate is inverted and deletes live rows at the one-hour sweep; `ResolveID` already excludes stale rows by `lastUpdate`, and `Close` deregisters the current host.
- Verify Dapr v1.19 validation constraints: `timeout >= 1s`, `updateInterval` whole seconds, and `updateInterval - timeout >= 1s` (`30s - 10s = 20s`).

### 2. Durable process logs and bounded tails (`nib/daprhost/manager.go`)

- Add `logPath string`, `logStart int64`, and `logFile *os.File` to `managedProc` (or a small `processLog` struct).
- Open log files with `os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)`, call `restrictKeyFile` to enforce `0600`/current-user DACL, record current size as `logStart` before starting the child, and assign that same `*os.File` directly to `cmd.Stdout` and `cmd.Stderr` (no `io.MultiWriter`, hence no `os/exec` pipe goroutine).
- On startup failure or unexpected exit, read at most the last `maxOutputBufferBytes` (64 KiB) from `logPath` starting at/after `logStart` (falling back to the whole-file tail if the current run wrote nothing).
- Close the log file when the child wait completes; `Stop()` waits for the child and ensures the handle is closed exactly once.
- Keep the startup error output format (`...\noutput:\n<tail>`) compatible.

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
- **Process/log/supervision unit tests (`manager_test.go`)**: use real small shell/test-helper child processes (no mocks of `os/exec`) to verify:
  - stdout/stderr persisted to `daprd.log`/`scheduler.log` with `0600` permissions;
  - log append across reruns and handle closure on `Stop()`;
  - startup failure output still captured in error messages;
  - unexpected exit after `Start()` fires `Watch()` with child name, exit code, and current log tail;
  - intentional `Stop()` does not fire `Watch()`;
  - premature exit during `Start()` returns a Start error and does not leave stale watch/process state;
  - repeated Start/Stop cycles remain idempotent and do not replay a previous error.
- **CLI supervision tests**: add focused tests around the supervision helper/select logic with a fake Manager watch channel or injectable watch channel, without booting real `daprd`.

## Complexity Tracking

No constitutional exceptions. All new functions will stay within `funlen <= 80` and `gocognit <= 30`, and `nib/daprhost` will keep zero imports from `sofa/internal`, `sofa/cmd`, or `sofa/tools`.
