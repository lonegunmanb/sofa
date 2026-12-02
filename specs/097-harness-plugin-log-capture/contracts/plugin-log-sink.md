# Contract: `pluginLogSink` (`internal/worker/runner/plugin_log_sink.go`)

Package `runner`. All identifiers are unexported package internals; the contract is consumed by
`worker_runner.go` and verified by `plugin_log_sink_test.go`.

## 1. Constructor

```go
func newPluginLogSink(logPath string, onWarn func(line string)) (*pluginLogSink, error)
```

**Preconditions**

- `logPath` must be a non-empty path to a file. Its parent directory is created with mode `0700`
  (recursively) if missing.

**Postconditions**

- The file is created (if absent) or appended to, with mode `0600`.
- `Logger()` returns a non-nil `hclog.Logger` writing `Debug`-level lines into that file.
- `StderrWriter()` returns a non-nil `io.Writer` writing into the same file.
- Errors are wrapped with `fmt.Errorf("...: %w", err)`; a non-nil error always returns a `nil` sink,
  so callers may treat `nil` sink as "capture disabled" without a second check.
- Empty/blank `logPath` is an error (`"plugin log path is required"`), never a panic.

## 2. Accessors

```go
func (s *pluginLogSink) Logger() hclog.Logger        // nil sink → hclog.NewNullLogger()
func (s *pluginLogSink) StderrWriter() io.Writer    // nil sink → io.Discard
func (s *pluginLogSink) SyncStderrWriter() io.Writer // nil sink → io.Discard
func (s *pluginLogSink) Close() error               // nil sink → nil
```

- `Logger()` is safe to store in `SessionLaunchRequest.PluginLogger` unconditionally.
- `StderrWriter()` is safe to store in `SessionLaunchRequest.PluginStderr` unconditionally.
- `SyncStderrWriter()` is what `runtime.baseClientConfig` uses for `ClientConfig.SyncStderr` when the
  configured writer implements the `runtime.StderrStreams` seam (QC-003).
- Neither accessor may be called concurrently with... **no restriction**: both are immutable after
  construction and safe for concurrent use.

## 3. `StderrWriter` line-splitting contract

1. Bytes are appended to the file **verbatim**, one line per `\n`.
2. A trailing fragment without `\n` is buffered and flushed **verbatim** (no byte rewriting) by the
   next `Write` that completes it, or by `Close()`. A lone trailing `\r` in that fragment is kept
   (only a `\r` immediately preceding a real `\n` is normalised) — QC-004.
3. `\r\n` line endings are normalised to `\n` (the `\r` is dropped).
4. Writes after `Close()` are accepted and discarded (`return len(p), nil`) — never a panic, never a
   write to a closed file.
5. Concurrent `Write` calls interleave only at whole-line granularity (mutex-protected).
6. The operation is all-or-nothing from the caller's perspective: the returned `(n, err)` reports the
   full `len(p)` unless the first failing file write sets the sticky error.
7. The **raw** stderr channel (`StderrWriter`) and the **muxer-synced** channel
   (`SyncStderrWriter`) each own a separate line-assembly buffer, so interleaved fragments from the
   two go-plugin goroutines can never be spliced into one line — QC-003.

## 4. Warning-forwarding contract

A line is a **warning line** when its lowercased content contains any of
`error`, `warn`, `traceback`, `panic`, `fatal`.

For every warning line, in file order:

1. Secrets are redacted: every occurrence of `sk_`, `ghp_` or `api_key=` (case-insensitive) keeps the
   matched prefix text and replaces the following token characters (`A-Za-z0-9_-.+/=`) with
   `[REDACTED]`.
2. The result is truncated to **at most 512 bytes**. Truncation never splits a UTF-8 rune, and
   `"...(truncated)"` is appended only when the total remains ≤ 512 bytes.
3. If fewer than **50** callbacks have been emitted by this sink instance, `onWarn(text)` is invoked
   once and the counter is incremented. At the 51st warning line and beyond, no callback fires.
4. The **file** always records the original, untruncated, unredacted line for every line, including
   all warnings past the cap.
5. **Delivery order equals file order, even under concurrency.** Warning lines are appended to an
   internal FIFO queue while the sink's write mutex is held, and a single dedicated dispatcher
   goroutine is the only caller of `onWarn`. Concurrent `Write` calls therefore cannot reorder
   callbacks relative to the bytes persisted in the file (QC-001).

`onWarn` is invoked **outside** the sink's write mutex, so a callback that blocks cannot deadlock
`Write()` or another callback. Because exactly one goroutine drains the queue, a slow callback
delays later callbacks but never reorders them, and a blocked callback still cannot block writers
(enqueue only takes the short-lived queue mutex while the write mutex is already held; the lock
order is always write mutex → queue mutex). `onWarn == nil` is legal: the file still records
everything, and no dispatcher goroutine is started.

## 5. `Close` contract

1. First call flushes any buffered partial line (as a full line), closes the file, and returns the
   close error (or the sticky write error joined with it).
2. Second and later calls return `nil` and do nothing.
3. Calling `Close` concurrently with `Write` is safe **and atomic** (QC-009): the whole `Write`
   payload — every complete line plus the newly buffered fragment — is persisted under the same
   mutex that performs the close transition. A `Write` therefore either lands in full *before* the
   flush/close, or is discarded in full *after* it; `Close` can never persist part of a payload and
   drop its tail. `Close` itself is the only place that flushes the two channel buffers on shutdown,
   and it does so while still holding that mutex, so no write can interleave between the flush and
   the file close.
4. `Close` **drains** the warning queue before returning: the dispatcher is told to stop, finishes
   delivering every already-queued warning in order, and only then does `Close` return. Callers may
   therefore assert on delivered warnings immediately after `Close` returns.
5. A concurrent `Write` that is in flight when `Close` starts makes `Close` wait for it rather than
   racing it: the lock is held for the entire write, so `Close` observes either "not started",
   "persisted", or "discarded", never a half-written line.

## 6. On-disk path contract (owned by `worker_runner.go`)

```go
func newRoundPluginLogSink(req NodeExecutionRequest, phase string, round int) (*pluginLogSink, error)
```

```
filepath.Join(
    baseTempRoot,                       // TrimSpace(req.TempRoot), else os.TempDir()
    "plugin-logs",                      // literal
    sanitizePathSegment(req.RunID, "run"),
    fmt.Sprintf("%s-e%d-%s-r%d.log",
        sanitizeNodeDirSegment(req.NodeAddr),
        req.Epoch, phase, round),
)
```

- `baseTempRoot` resolution is byte-for-byte the same rule `WorkerRunner.Run` uses for `execRoot`.
- The resulting path is **never** inside `execRoot`; `os.RemoveAll(execRoot)` must not affect it.
- Filename characters are restricted by the existing sanitisers; `phase` is a caller-provided
  literal (`"work"`/`"qc"`) and `round` is numeric, so no caller data can escape the directory.
- On failure the constructor's error is returned **after** emitting exactly one
  `EventSessionWarning` through `req.OnEvent` (when non-nil); the caller must continue with a `nil`
  sink rather than failing the attempt.

## 7. Verification map

| Contract clause | Test |
| --- | --- |
| §1 dir/file creation + modes | `TestPluginLogSinkPersistsAfterExecRootRemoval` |
| §3.1–3.2 verbatim lines, partial flush, `\r\n` | `TestPluginLogSinkPersistsAfterExecRootRemoval`, `TestPluginLogSinkFlushesPartialLineOnClose` |
| §3.2 lone trailing `\r` preserved (QC-004) | `TestPluginLogSinkPreservesLoneTrailingCarriageReturn` |
| §3.7 raw/synced stream independence (QC-003) | `TestPluginLogSinkKeepsStderrStreamsIndependent` |
| §3.4 post-close writes, §5 idempotent close | `TestPluginLogSinkCloseIsIdempotent` |
| §4 redaction/truncation/markers | `TestPluginLogSinkWarnsTruncatesAndRedacts` |
| §4 cap of 50 with full file retention | `TestPluginLogSinkCapsWarningsAt50` |
| §3.5–3.6 concurrency (`-race`) | `TestPluginLogSinkConcurrentWriters` |
| §3.6 all-or-nothing write under the write mutex | `TestPluginLogSinkConcurrentWriters`, `TestPluginLogSinkCloseDoesNotDropPartialWrite` |
| §5.3/§5.5 atomic close vs. in-flight write (QC-009) | `TestPluginLogSinkCloseDoesNotDropPartialWrite` (blocking `io.WriteCloser`: the payload persists entirely, and a post-close write is discarded whole) |
| §6 path outside `execRoot` | `TestPluginLogSinkPersistsAfterExecRootRemoval` |
| §4.5 ordered delivery under concurrency | `TestPluginLogSinkDeliversWarningsInFileOrder` (RED against post-unlock emit) |
| §5.4 `Close` drains the queue | `TestPluginLogSinkCapsWarningsAt50`, `TestPluginLogSinkDeliversWarningsInFileOrder` |
| §6 per-round sink wiring in `runWorkAttempt`/`runQCRound` | `TestRunWorkAttemptWiresPerRoundPluginLogSink`, `TestRunQCRoundWiresPerRoundPluginLogSink` (opener reached exactly once, opener error survives, hclog `Logger` line lands in that round's file) |
| §6 close ordering (sink after handle), both phases | `TestRunWorkAttemptWiresPerRoundPluginLogSink`, `TestRunQCRoundWiresPerRoundPluginLogSink` (`handle-close-marker`/`handle-close-partial` written from inside `handle.Close()`) |
| §6 non-fatal failure path, both phases | `TestRunWorkAttemptContinuesWhenPluginLogSinkCannotBeCreated`, `TestRunQCRoundContinuesWhenPluginLogSinkCannotBeCreated`, `TestNewRoundPluginLogSinkRejectsUnwritableTempRoot` (exactly one `plugin log capture disabled` warning; opener still runs once and its error survives) |
| §6/§2/§7 `runtime.StderrStreams` seam + container launcher forwarding (QC-005) | `TestBaseClientConfigWiresLoggerAndSyncStderr`, `TestContainerSessionLauncherForwardsPluginStderrAndLogger` |
| §6 one persistent file per real Work/QC round, content written by that round's sink (QC-007) | `TestWorkerRunnerReworkLoopFreezeAndQCOverrides` (exactly five files matching `-e1-work-r{0,1,2}.log` / `-e1-qc-r{1,2}.log`, each containing the marker its round wrote) |
| §6 sweep-collateral skips for the persistent dir (QC-006) | `TestWorkerRunnerReworkLoopFreezeAndQCOverrides`, `TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration` |
| §2/§7 `runtime.StderrStreams` seam + container launcher forwarding (QC-005) | `TestBaseClientConfigWiresLoggerAndSyncStderr`, `TestContainerSessionLauncherForwardsPluginStderrAndLogger` |
| §6 sweep-collateral skips for the persistent dir (QC-006) | `TestWorkerRunnerReworkLoopFreezeAndQCOverrides`, `TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration` |
