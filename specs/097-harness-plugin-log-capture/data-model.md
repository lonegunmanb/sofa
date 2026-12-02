# Data Model: Harness Plugin Log Capture

## 1. Modified structs

### `runtime.OpenerOptions` (`internal/harness/runtime/client.go`)

| Field | Type | Meaning | Default |
| --- | --- | --- | --- |
| `Logger` | `hclog.Logger` | Receives go-plugin's own diagnostics and every parsed plugin stderr line. | `hclog.NewNullLogger()` (unchanged) |
| `SyncStderr` | `io.Writer` **(new)** | Plugin-synced stdio **and** raw subprocess stderr sink. | `nil` → go-plugin keeps `io.Discard` |
| `StartTimeout` | `time.Duration` | Handshake/start budget. | `1m` (unchanged) |
| `RuntimeBin` | `string` | Container runtime binary for `NewContainerOpener`. | unchanged |

### `runner.SessionLaunchRequest` (`internal/worker/runner/types.go`)

| Field | Type | Meaning |
| --- | --- | --- |
| `PluginLogger` | `hclog.Logger` **(new)** | Forwarded to `harnessruntime.OpenerOptions.Logger`. `nil` keeps silence. |
| `PluginStderr` | `io.Writer` **(new)** | Forwarded to `harnessruntime.OpenerOptions.SyncStderr`. `nil` keeps discard. |

Both are optional and zero-value compatible: every existing literal is keyed, so no caller breaks.

## 2. New type `pluginLogSink` (`internal/worker/runner/plugin_log_sink.go`)

| Member | Type | Contract |
| --- | --- | --- |
| `file` | `io.WriteCloser` | Production value is an `*os.File` (`O_CREATE|O_WRONLY|O_APPEND`, mode `0600`, parent dirs `0700`); the interface plus the `newPluginLogSinkFromFile` seam let the QC-009 test interleave a write with `Close`. |
| `logger` | `hclog.Logger` | `Name: "plugin"`, `Output: file`, `Level: hclog.Debug`, `DisableTime: false`. |
| `raw` | `*pluginLogStream` | Line-assembly buffer for the **raw subprocess stderr** channel (`ClientConfig.Stderr`). Independent of `synced` so fragments from different goroutines can never be spliced into one line (QC-003). |
| `synced` | `*pluginLogStream` | Line-assembly buffer for the **muxer-synced stdio** channel (`ClientConfig.SyncStderr`), handed out by `SyncStderrWriter`. Also independent (QC-003). |
| `onWarn` | `func(string)` | Optional warning callback; `nil` disables forwarding but not file capture. |
| `mu` | `sync.Mutex` | Serialises line assembly, file writes, the close transition and the warning budget for the **whole duration** of a `Write`, which is what makes `Write`/`Close` atomic (QC-009). |
| `buffers` | `[pluginLogChannelCount][]byte` | Per-channel partial (newline-less) tail buffered across `Write` calls; preserved **verbatim** (including a lone trailing `\r`) and flushed by `Close` while `mu` is still held (QC-004, QC-009). `pluginLogStream` holds only `{sink, channel}`. |
| `warnCount` | `int` | Callbacks already emitted; hard cap `50`. |
| `closed` | `bool` | Makes `Close` idempotent and turns post-close writes into whole-payload discards; set under `mu` together with the tail flush and `file.Close()`. |
| `writeErr` | `error` | First write error, returned from the write that hit it. |
| `queue` | `[]string` | FIFO of formatted warning lines awaiting callback delivery; appended while `mu` is held, so queue order == file order. |
| `queueMu` / `queueCond` | `sync.Mutex` / `*sync.Cond` | Guards `queue`; the dispatcher waits on `queueCond`. Lock order is always `mu` → `queueMu`, so a blocked callback never blocks a writer. |
| `dispatchClosed` | `bool` | Set by `Close` to make the dispatcher exit after draining. |
| `dispatcherDone` | `chan struct{}` | Closed when the dispatcher goroutine returns; `Close` waits on it so callbacks are fully flushed before `Close` returns. |

Nil-receiver safe: `Logger()` → `hclog.NewNullLogger()`, `StderrWriter()` → `io.Discard`,
`SyncStderrWriter()` → `io.Discard`, `Close()` → `nil` when the sink is `nil`.

## 3. Path format

```
<baseTempRoot>/plugin-logs/<sanitizePathSegment(run_id, "run")>/<sanitizeNodeDirSegment(node_addr)>-e<epoch>-<phase>-r<round>.log
```

- `baseTempRoot = strings.TrimSpace(req.TempRoot)`; when empty, `os.TempDir()` — identical to
  `WorkerRunner.Run`.
- `phase` ∈ {`work`, `qc`} (`gatekeeper` sessions do not open a harness plugin through these paths).
- `round` is the Work attempt number or the QC round number.
- The directory is a **sibling** of `execRoot`, never a child, so `defer os.RemoveAll(execRoot)`
  cannot delete it.
- `sanitizeNodeDirSegment` already appends an 8-hex-char SHA-256 prefix, so distinct node addresses
  cannot collide after sanitisation.

## 4. Constants

| Constant | Value | Rationale |
| --- | --- | --- |
| `pluginLogWarnMaxBytes` | `512` bytes | One traceback line can be megabytes; 512 keeps an event readable and bounded. |
| `pluginLogWarnCallbackCap` | `50` | Hard per-sink callback cap; prevents the event storm the blueprint calls out. |
| `pluginLogTruncatedSuffix` | `"...(truncated)"` | Only appended when the total stays ≤ 512 bytes. |
| `pluginLogWarnMarkers` | `error`, `warn`, `traceback`, `panic`, `fatal` | Lowercased substring match, mirroring blueprint A.2. |
| `pluginLogSecretPrefixes` | `sk_`, `ghp_`, `api_key=` | Prefix preserved, tail replaced by `[REDACTED]`. |
| Directory mode | `0o700` | Same posture as every other worker temp root. |
| File mode | `0o600` | Diagnostic logs may contain prompt fragments; never world-readable. |

## 5. Event mapping

```
plugin stderr line ──► pluginLogStream ──► file (always)
                          │
                          └─ warning marker? ─► truncate(≤512B) ─► redact ─► warnCount++ (≤50)
                                                     │
                                                     └─► onWarn(line)
                                                           │
                                                           └─► harnessruntime.Event{
                                                                 Kind:      EventSessionWarning,
                                                                 SessionRole: "work" | "qc",
                                                                 Round:     round,
                                                                 Text:      line,
                                                                 TimestampUnixNano: time.Now().UnixNano(),
                                                               }
```

`TimestampUnixNano` is set by the sink caller in `worker_runner.go` (the sink itself is
timestamp-agnostic so its tests stay deterministic).

## 6. Lifecycle / ownership ordering

```
sink := newRoundPluginLogSink(req, "work"|"qc", round)   // may return nil, err (non-fatal)
defer sink.Close()                                        // registered FIRST  → runs LAST
handle, err := launcher.Launch(ctx, SessionLaunchRequest{PluginLogger: sink.Logger(),
                                                         PluginStderr: sink.StderrWriter()})
...
defer func(){ if !closed { _ = handle.Close() } }()        // registered SECOND → runs FIRST
...
closed = true
handle.Close()                                            // kills the plugin process tree
sink.Close()                                              // then flush + close the file, atomically
```

`sink.Close()` takes the same mutex every `Write` holds for its whole payload, so an in-flight
write is either persisted completely before the flush/close or discarded completely afterwards —
the file can never contain half of an accepted payload (QC-009).

Close-after-handle is mandatory: `pluginClient.Kill()` joins go-plugin's stderr-reading goroutines,
which are the only writers still touching the sink. Closing the file first would produce
"file already closed" write errors on the last burst of plugin output.
