# Feature Spec: Harness Plugin Log Capture (subtask A of the observability bugfix)

**Feature**: `097-harness-plugin-log-capture`
**Parent blueprint**: `docs/stage5/bugfix-harness-observability-and-hang-prevention.md`, section
"子任务 A：`bugfix-harness-a-plugin-log-capture`" (A.1/A.2/A.3) — read verbatim, not modified.
**Priority**: P0 — the silent black-box hang that blocked real self-hosting runs.

## 1. Context

Real self-hosting runs of `sofa-harness-agy` (QC phase, `047`) and `sofa-harness-copilot`
(Work wind-down, `048b`) stalled for more than 14–17 minutes with **zero** host-side diagnostics.
Investigating the host code showed why:

- `internal/harness/runtime/client.go` builds every `*plugin.ClientConfig` with
  `hclog.NewNullLogger()` when no logger is supplied, and never sets `SyncStderr`/`Stderr`. Every
  line the plugin process writes to `os.Stderr`, and every hclog line it emits, is therefore
  discarded.
- `internal/worker/runner/host_launcher.go` and `internal/worker/runner/types.go` never pass a
  logger into `harnessruntime.OpenerOptions`, so even a caller who wanted diagnostics had no seam
  to supply them.
- The per-node `execRoot` is deleted by `defer os.RemoveAll(execRoot)` at the end of `Run`, so
  anything captured inside it would vanish exactly when it is needed (after a hang or crash).

When a plugin hangs or dies, the only artefact left is a 14-minute silence. Operators cannot tell
whether the model was slow, the SDK deadlocked, or the process crashed.

## 2. User stories

1. **As an operator debugging a stalled run**, I can open
   `<temp_root>/plugin-logs/<run_id>/<node>-e<epoch>-<phase>-r<round>.log` after the run and read
   the plugin's own `stderr` and hclog output for that exact round, even though the node's scratch
   `execRoot` has already been deleted.
2. **As an operator watching a live run**, I receive at most a bounded number of
   `EventSessionWarning` events (≤ 50 per round) carrying the *useful* plugin lines (`ERROR`,
   `WARN`, `Traceback`, `panic`, `fatal`), truncated and secret-redacted, instead of either total
   silence or an unbounded event storm.
3. **As a platform maintainer**, the host never fails a Work/QC attempt because plugin log capture
   could not be set up; the attempt continues (with one best-effort warning) exactly as it did
   before this feature.

## 3. Acceptance scenarios (derived from blueprint A.3)

### AS-1 — Client config wiring
- **Given** `OpenerOptions{Logger: L, SyncStderr: W}`,
  **when** the go-plugin client config is built,
  **then** `cfg.Logger == L`, `cfg.SyncStderr == W`, `cfg.Stderr == W` (raw subprocess stderr), and
  `cfg.StartTimeout == 1 minute` when `StartTimeout` is unset.
- **Given** `OpenerOptions{}` (zero value), **then** `cfg.Logger` is the non-nil hclog null logger
  (so existing silent unit tests stay silent) and `cfg.SyncStderr`/`cfg.Stderr` are nil.

### AS-2 — Persistence outside `execRoot`
- **Given** a sink created at `<baseTempRoot>/plugin-logs/<run>/<node>-e1-work-r0.log`,
- **when** `stderr` lines and hclog lines are written and the sibling `execRoot` directory is
  removed,
- **then** the log file still exists and contains every written line.

### AS-3 — Warning forwarding, truncation, redaction
- **Given** a sink with an `onWarn` callback,
- **when** an `ERROR ...` line and a `Traceback ...` line are written,
- **then** each triggers exactly one callback;
- **when** a 2000-byte warning line is written, **then** the callback text is ≤ 512 bytes and does
  not split a UTF-8 rune;
- **when** a line contains `sk_live_SECRET`, `ghp_token` or `api_key=abc`, **then** the callback text
  contains `[REDACTED]` and neither the secret value nor its tail;
- **when** a line contains none of `error`/`warn`/`traceback`/`panic`/`fatal` (case-insensitive),
  **then** no callback fires, while the file still records the line.

### AS-4 — Warning cap
- **Given** 120 warning lines, **when** they are written,
  **then** exactly 50 callbacks fire and all 120 lines are present in the file.

### AS-5 — Concurrency and lifecycle
- **Given** N goroutines writing through the same sink concurrently,
  **then** no line is corrupted and `go test -race` is clean;
- **then** `Close()` twice is safe (no panic, second call returns nil), and a partial line without a
  trailing newline is flushed on `Close()`.

### AS-6 — Launcher forwarding
- **Given** a `HostSessionLauncher` whose `Harness` resolves to a self-exec helper that writes
  `plugin-stderr-marker` to `stderr` and exits 1,
- **when** it is launched with `PluginStderr = *bytes.Buffer` and a test hclog logger,
- **then** `Launch` returns an error (the handshake cannot complete) **and** the marker is present in
  the buffer, proving `PluginLogger`/`PluginStderr` reached `harnessruntime.OpenerOptions`.
- The same forwarding is implemented for `ContainerSessionLauncher`.

### AS-7 — Round integration
- **Given** a Work attempt or a QC round,
- **when** it launches its harness session,
- **then** the launch request carries `PluginLogger` and `PluginStderr` from a per-round sink at
  `<temp_root>/plugin-logs/<run_id>/<node>-e<epoch>-<phase>-r<round>.log`,
  **then** the sink's `onWarn` is converted into
  `harnessruntime.Event{Kind: EventSessionWarning, SessionRole: phase, Round: round, Text: line}`
  delivered through `req.OnEvent` (only when non-nil),
  **then** the sink is closed **after** the session handle (`pluginClient.Kill()`),
  **then** a sink-creation failure emits one warning and leaves the attempt running with a nil sink.

## 4. Functional requirements

| ID | Requirement |
| --- | --- |
| FR-1 | `OpenerOptions` accepts an optional `SyncStderr io.Writer`; `baseClientConfig` wires it to `ClientConfig.SyncStderr` and `ClientConfig.Stderr` only when non-nil. |
| FR-2 | `OpenerOptions.Logger` continues to default to `hclog.NewNullLogger()` when unset. |
| FR-3 | `newPluginLogSink(logPath, onWarn)` creates the directory (`0700`) and file (`0600`), returns a sink whose `Logger()` writes hclog output at `Debug` level into that file and whose `StderrWriter()` line-splits concurrent `stderr` writes into the same file. |
| FR-4 | Every line reaching `StderrWriter()` is appended to the file verbatim (partial lines buffered until newline or `Close`). |
| FR-5 | Lines whose lowercased content contains `error`, `warn`, `traceback`, `panic` or `fatal` are truncated to ≤ 512 bytes (rune-safe), secret-redacted, and passed to `onWarn`; at most 50 callbacks per sink. |
| FR-6 | `SessionLaunchRequest` gains `PluginLogger hclog.Logger` and `PluginStderr io.Writer`; `HostSessionLauncher` and `ContainerSessionLauncher` forward both. |
| FR-7 | `WorkerRunner.runWorkAttempt` (phase `work`) and `WorkerRunner.runQCRound` (phase `qc`) create the sink outside `execRoot`, wire `onWarn` to `req.OnEvent` as `EventSessionWarning`, and close the sink after the handle. |
| FR-8 | Sink creation failure never fails the attempt; exactly one best-effort warning is emitted. |
| FR-9 | `Close()` is idempotent and flushes buffered partial lines. |

## 5. Non-goals

- No change to watchdog/stall-timeout defaults (subtask B), no bounded `sess.Close` (subtask C), no
  turn-context cancellation (subtask D) — those files are owned by sibling slices.
- No new log rotation, compression, retention policy, or artifact/blob upload of plugin logs.
- No change to the harness plugin protocol, to `plugins/sofa-harness-copilot/**`, or to the
  dashboard/UI.
- No re-implementation of any `golden` capability; no new third-party dependency (`hclog` and
  `go-plugin` are already direct dependencies).
