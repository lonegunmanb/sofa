# Tasks: Harness Plugin Log Capture

Dependency-ordered. Every story lists its **failing RED test tasks before** the implementation
tasks (Constitution II). `T-xxx` = test task, `I-xxx` = implementation task.

## Story 1 — go-plugin client config exposes a logger and a stderr sink

- [x] **T-101** `internal/harness/runtime/client_test.go`: add
  `TestBaseClientConfigWiresLoggerAndSyncStderr` (provided logger+writer → same logger, same
  `SyncStderr`/`Stderr`; zero options → non-nil null logger, nil writers; `StartTimeout == 1m`
  default preserved). **RUN and observe RED.**
- [x] **I-101** `internal/harness/runtime/client.go`: add `OpenerOptions.SyncStderr io.Writer`; wire
  `cfg.SyncStderr`/`cfg.Stderr` when non-nil; keep `hclog.NewNullLogger()` default; add the documented
  `NewClientConfig` seam (see research R6).

## Story 2 — Per-round persistent plugin log sink

Depends on: Story 1 (compiles against `OpenerOptions`).

- [x] **T-201** `internal/worker/runner/plugin_log_sink_test.go`:
  `TestPluginLogSinkPersistsAfterExecRootRemoval` — sink under `baseTempRoot/plugin-logs/...`, `stderr`
  + hclog writes, `os.RemoveAll(execRoot)`, file still exists and contains the lines. **RUN RED.**
- [x] **T-202** same file: `TestPluginLogSinkWarnsTruncatesAndRedacts` — `ERROR`/`Traceback` fire
  `onWarn`; 2000-byte line yields ≤ 512-byte callback; `sk_live_SECRET`/`ghp_token`/`api_key=abc`
  produce `[REDACTED]` without the secret; non-warning lines do not fire. **RUN RED.**
- [x] **T-203** same file: `TestPluginLogSinkCapsWarningsAt50` — 120 warning lines → exactly 50
  callbacks, 120 lines in the file. **RUN RED.**
- [x] **T-204** same file: `TestPluginLogSinkConcurrentWriters` (goroutines, `-race`) and
  `TestPluginLogSinkCloseIsIdempotent` (double `Close`, partial-line flush, post-close write).
  **RUN RED.**
- [x] **I-201** new `internal/worker/runner/plugin_log_sink.go` implementing the
  `contracts/plugin-log-sink.md` contract (dir `0700`, file `0600`, line splitting, truncation,
  redaction, cap, nil-safe accessors, idempotent close).

## Story 3 — Launch request carries the sink into both launchers

Depends on: Story 1, Story 2.

- [x] **T-301** `internal/worker/runner/host_launcher_test.go`:
  `TestHostSessionLauncherForwardsPluginStderrAndLogger` with a self-exec helper
  (`SOFA_TEST_STDERR_HELPER=1` → print `plugin-stderr-marker`, exit 1) copied from
  `os.Executable()`; `Launch` must error and the marker must reach `PluginStderr`; the injected hclog
  logger must receive go-plugin diagnostics. **RUN RED.**
- [x] **I-301** `internal/worker/runner/types.go`: add `PluginLogger hclog.Logger` /
  `PluginStderr io.Writer` to `SessionLaunchRequest`; forward both in
  `ContainerSessionLauncher.Launch`.
- [x] **I-302** `internal/worker/runner/host_launcher.go`: forward both in `HostSessionLauncher.Launch`
  next to `StartTimeout`.

## Story 4 — Work/QC rounds capture and forward

Depends on: Stories 1–3.

- [x] **T-401** `plugin_log_sink_test.go`: `TestRunWorkAttemptWiresPerRoundPluginLogSink` and
  `TestRunQCRoundWiresPerRoundPluginLogSink` drive the real `runWorkAttempt`/`runQCRound` through a
  fake `Opener`/handle/launcher and assert (a) a per-round sink is created and
  `PluginStderr`/`PluginLogger` reach the `SessionLaunchRequest`, (b) the warning line is delivered
  as exactly one `EventSessionWarning` with `SessionRole == phase`, the round number and the text,
  (c) the injected `hclog` logger actually writes into that round's file, (d) the plugin opener ran
  exactly once and its error survived the capture path (strengthened by QC-002, see T-606), and
  (e) markers written from inside `handle.Close()` are present in the log file, proving the sink is
  closed **after** the handle. **RUN and observe RED** (re-run after QC-002, see the RED output
  section).
- [x] **T-402** `TestRunWorkAttemptContinuesWhenPluginLogSinkCannotBeCreated`,
  `TestRunQCRoundContinuesWhenPluginLogSinkCannotBeCreated` and
  `TestNewRoundPluginLogSinkRejectsUnwritableTempRoot`: an unwritable `TempRoot` makes sink creation
  fail; the attempt must still launch/close the handle (opener runs exactly once and its error
  survives) and emit **exactly one** warning containing `plugin log capture disabled`, and the
  nil-sink accessors must stay nil-safe. **RUN and observe RED.**
- [x] **I-401** `internal/worker/runner/worker_runner.go`: add `newRoundPluginLogSink(req, phase,
  round)`; in `runWorkAttempt` (`"work"`) and `runQCRound` (`"qc"`) create the sink before `Launch`,
  pass `PluginLogger`/`PluginStderr`, register `defer sink.Close()` **before** the handle defer, emit
  `EventSessionWarning{SessionRole: phase, Round: round, Text: line}` via `req.OnEvent`, close the
  sink after `handle.Close()` on the success path, and keep sink-creation failure non-fatal (one
  best-effort warning, nil sink).

> **Ordering note (QC-010).** In the first pass of this story `I-401` was written before `T-401`/`T-402`
> (they were only added after QC-002 asked for round-level coverage). The tasks are listed test-first
> above to match the mandatory order, and the follow-up RED runs recorded in "RED output § QC-002 /
> QC-007 / QC-009" were captured against the finished implementation with the wiring deliberately
> broken, plus `TestPluginLogSinkCloseDoesNotDropPartialWrite` was captured against a non-atomic
> `Close`.

## QC follow-up — QC-001 (ordered callbacks) & QC-002 (round-wiring tests)

- [x] **T-501** (RED) `TestPluginLogSinkDeliversWarningsInFileOrder`: 4 concurrent writers, each
  emitting 10 numbered `WARN` lines; the delivered callbacks must equal the warning lines read back
  from the file in file order. Recorded RED against the previous emit-after-unlock implementation
  (see "RED output" § QC-001) — callbacks were reordered in 5/5 runs.
- [x] **T-502** (GREEN) `plugin_log_sink.go`: warnings are appended to a FIFO queue **while the write
  mutex is held**; a single dispatcher goroutine is the only `onWarn` caller; `Close` sets
  `dispatchClosed`, broadcasts and waits for the dispatcher to drain, so every queued callback has
  run before `Close` returns. Lock order is `mu` → `queueMu`, so a blocked callback never blocks a
  writer and no lock cycle exists (`-race -count=3` clean).
- [x] **T-503** `contracts/plugin-log-sink.md` §4.5 (order == file order), §5.4 (`Close` drains) and
  the verification map updated; `data-model.md` §2 lists the new queue/dispatcher fields.
- [x] **T-504** (RED→GREEN) Story 4 tests `T-401`/`T-402` added; `tasks.md` no longer claims indirect
  verification.

## QC follow-up — QC-003 (stream independence), QC-004 (trailing CR), QC-005 (launcher seam), QC-006 (approved sweep collateral)

- [x] **T-601** (RED→GREEN, QC-003) `TestPluginLogSinkKeepsStderrStreamsIndependent`: write
  `harmless-` on the raw channel, `error-line\n` on the synced channel, then `tail\n` on the raw
  channel; the file must contain `error-line\nharmless-tail\n`, never the spliced
  `harmless-error-line\ntail\n` (which would falsely mark a harmless line as a warning). RED was
  captured with `SyncStderrWriter` temporarily returning `s.raw`. GREEN: each channel owns a
  `pluginLogStream`.
- [x] **T-602** (RED→GREEN, QC-004) `TestPluginLogSinkPreservesLoneTrailingCarriageReturn`: a final
  unterminated fragment ending in `\r` must be written back byte-for-byte. RED was captured with the
  old `TrimSuffix` restored (`expected "lone-cr-tail\r\n", actual "lone-cr-tail\n"`). GREEN: only a
  `CR` immediately before a real `LF` is normalised away.
- [x] **T-603** (RED→GREEN, QC-005) `TestContainerSessionLauncherForwardsPluginStderrAndLogger`:
  deleting the `Logger:` forwarding line in `ContainerSessionLauncher.Launch` produced
  `ContainerSessionLauncher must forward SessionLaunchRequest.PluginLogger to OpenerOptions.Logger`;
  GREEN once the `newContainerOpener` seam path forwards both fields.
- [x] **T-604** (QC-006, human-approved) `runner_test.go` /
  `runner_integration_test.go`: the leftover-`TempRoot` sweeps skip exactly the intentional
  `plugin-logs` directory (approved by the operator as in-scope collateral of the blueprint's
  verbatim path). The unit sweep additionally asserts
  `plugin-logs/<run-id>/` exists and holds exactly one log file per Work/QC round (T-607 later
  pins the exact five names and their per-round content), so the persistence
  invariant is strengthened; all other entries must still be empty.
- [x] **T-605** (QC-007) `contracts/plugin-log-sink.md` §2/§3 and the verification map,
  `data-model.md` §2/§5 and `plan.md` Deviations 6–9 were aligned with the final field names
  (`raw`/`synced *pluginLogStream`), the `SyncStderrWriter` accessor and these tests. `git diff
  --check ead5908 -- specs/` exits 0.

## QC follow-up — QC-002 (round wiring), QC-007 (verification claims), QC-009 (atomic `Close`), QC-010 (task order)

- [x] **T-606** (RED→GREEN, QC-002) strengthened `TestRunWorkAttemptWiresPerRoundPluginLogSink` /
  `TestRunQCRoundWiresPerRoundPluginLogSink` to assert `opener.opens == 1`, that the opener error
  survives (`assert.Contains(err.Error(), openErr.Error())`), and that an `hclog` line written
  through `req.PluginLogger` appears in the round's own file (previously a nil-logger check and a
  generic error assertion were enough to pass with the forwarding deleted). The QC fixtures also set
  `RetryOverride{LifecycleRetries: 0}` + a nil-`Sleep` so the always-failing fake opener is attempted
  exactly once instead of backing off through the default 10 retries. RED evidence recorded below.
- [x] **T-607** (RED→GREEN, QC-007) `TestWorkerRunnerReworkLoopFreezeAndQCOverrides` now asserts
  exactly five files (`-e1-work-r{1,2,3}.log`, `-e1-qc-r{1,2}.log` — rounds are 1-based) and that
  each file contains the marker its own round wrote, replacing the previous "directory is not empty"
  check. RED evidence recorded below.
- [x] **T-608** (RED→GREEN, QC-009) `plugin_log_sink.go` holds `mu` for the entire `Write` payload and
  `Close` flushes both channel buffers, sets `closed` and closes the file under that same mutex;
  `file` became `io.WriteCloser` with the `newPluginLogSinkFromFile` seam.
  `TestPluginLogSinkCloseDoesNotDropPartialWrite` blocks a write mid-payload and proves `Close`
  waits and the payload is persisted whole (RED captured with the lock removed from `Close`).
- [x] **T-609** (QC-010/QC-007) Story 4 is re-ordered test-first with an explicit historical note;
  the verification map now names the QC close-ordering and creation-failure variants; `plan.md`
  Deviations 10–12 and `data-model.md` §2/§6 describe the atomic close and the strengthened sweep.

## Refactor & gates

- [x] **R-001** dedupe helpers, keep all tests green.
- [x] **G-001** `gofmt -l .` → empty.
- [x] **G-002** `go vet ./...` → clean.
- [x] **G-003** `go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1` → pass.
- [x] **G-004** `go test ./... -count=1` → pass.
- [x] **G-005** `go test ./internal/worker/runner/... -race -count=1` → pass.

## RED output

Recorded **before** any production change (sandbox proxy note: this workspace cannot reach
`proxy.golang.org`, so module sources come from the mirror; `go.sum` verification is unchanged).

### QC-001 — ordered warning delivery

```console
$ # temporarily reverted plugin_log_sink.go to the previous emit-after-unlock path
$ go test ./internal/worker/runner/ -run TestPluginLogSinkDeliversWarningsInFileOrder -count=5
--- FAIL: TestPluginLogSinkDeliversWarningsInFileOrder (0.00s)
    plugin_log_sink_test.go:288:
        Error: Not equal:
        expected: []string{... "WARN ordered-1-000", "WARN ordered-2-000", "WARN ordered-0-000", ...}
        actual  : []string{... "WARN ordered-1-000", "WARN ordered-0-000", "WARN ordered-2-000", ...}
        Messages: onWarn callbacks must follow file order
FAIL

$ # fix restored
$ go test ./internal/worker/runner/ -run 'TestPluginLogSink|TestRunWorkAttempt|TestRunQCRound|TestNewRoundPluginLogSink' -race -count=3
ok  github.com/lonegunmanb/sofa/internal/worker/runner
```

`ordered-2-000` is persisted before `ordered-0-001` yet delivered after it, because both writers
unlocked before invoking `onWarn` — exactly the QC-001 defect.

### QC-003 / QC-004 / QC-005 — regression RED runs

```console
$ # QC-003: SyncStderrWriter temporarily returned the raw stream
$ go test ./internal/worker/runner/ -run TestPluginLogSinkKeepsStderrStreamsIndependent -count=1
--- FAIL: TestPluginLogSinkKeepsStderrStreamsIndependent
    Error: Not equal:
    expected: "error-line\nharmless-tail\n"
    actual  : "harmless-error-line\ntail\n"

$ # QC-004: TrimSuffix("\r") temporarily restored in flush
$ go test ./internal/worker/runner/ -run TestPluginLogSinkPreservesLoneTrailingCarriageReturn -count=1
--- FAIL: TestPluginLogSinkPreservesLoneTrailingCarriageReturn
    Error: Not equal:
    expected: "lone-cr-tail\r\n"
    actual  : "lone-cr-tail\n"

$ # QC-005: Logger forwarding temporarily deleted from ContainerSessionLauncher.Launch
$ go test ./internal/worker/runner/ -run TestContainerSessionLauncherForwardsPluginStderrAndLogger -count=1
--- FAIL: TestContainerSessionLauncherForwardsPluginStderrAndLogger
    Error: ContainerSessionLauncher must forward SessionLaunchRequest.PluginLogger to OpenerOptions.Logger

$ # all three restored
$ go test ./internal/worker/runner/ ./internal/harness/runtime/ -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
ok  github.com/lonegunmanb/sofa/internal/harness/runtime
```

### QC-002 / QC-007 / QC-009 — follow-up RED runs (2nd revise round)

These were captured **after** the first implementation, by temporarily breaking the finished wiring
(each mutation reverted immediately afterwards; `go test ... -count=1` with the module mirror).

```console
$ # QC-002a: PluginLogger forwarding deleted from runQCRound
$ go test ./internal/worker/runner/ -run TestRunQCRoundWiresPerRoundPluginLogSink -count=1
--- FAIL: TestRunQCRoundWiresPerRoundPluginLogSink
    Error:      	Expected value not to be nil.
    Messages:   	QC rounds must pass the per-round sink logger

$ # QC-002b: sink closed before handle.Close() on the return path
$ go test ./internal/worker/runner/ -run TestRunWorkAttemptWiresPerRoundPluginLogSink -count=1
--- FAIL: TestRunWorkAttemptWiresPerRoundPluginLogSink
    Error: "ERROR plugin-boom\n... [WARN] plugin: plugin-sdk-line\n" does not contain "handle-close-marker"
    Messages: the sink must stay open until handle.Close() has run
    Error: ... does not contain "handle-close-partial\n"
    Messages: the sink must be flushed after handle.Close() so the plugin's last unterminated line is kept

$ # QC-007: runWorkAttempt reuses round 0 for every work round
$ go test ./internal/worker/runner/ -run TestWorkerRunnerReworkLoopFreezeAndQCOverrides -count=1
--- FAIL: TestWorkerRunnerReworkLoopFreezeAndQCOverrides
    Error: "[- worker-impl_a88d5ff9-e1-qc-r1.log - worker-impl_a88d5ff9-e1-qc-r2.log
             - worker-impl_a88d5ff9-e1-work-r0.log]" should have 5 item(s), but has 3
    Messages: one plugin log file per Work/QC round: 3 work rounds + 2 QC rounds

$ # QC-009: Close performs the tail flush + file close WITHOUT the write mutex (pre-fix shape)
$ go test ./internal/worker/runner/ -run TestPluginLogSinkCloseDoesNotDropPartialWrite -count=1
--- FAIL: TestPluginLogSinkCloseDoesNotDropPartialWrite
    plugin_log_sink_test.go:320: Close must wait for the in-flight write instead of closing the file mid-payload

$ # mutations reverted
$ go test ./internal/worker/runner/ -run 'TestPluginLogSink|TestRunWorkAttempt|TestRunQCRound|TestNewRoundPluginLogSink|TestWorkerRunnerReworkLoopFreezeAndQCOverrides' -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
```

Note on the round numbering: `WorkerRunner` numbers rounds from 1, so this fixture produces
`work r1..r3` and `qc r1..r2` — five files, not the four implied by a 0-based reading of the
round field.

### Story 1 — `client_test.go`

```console
$ go test ./internal/harness/runtime/ -run TestBaseClientConfigWiresLoggerAndSyncStderr -count=1
# github.com/lonegunmanb/sofa/internal/harness/runtime_test [github.com/lonegunmanb/sofa/internal/harness/runtime.test]
internal/harness/runtime/client_test.go:155:18: undefined: runtime.NewClientConfig
internal/harness/runtime/client_test.go:155:72: unknown field SyncStderr in struct literal of type "...".OpenerOptions
internal/harness/runtime/client_test.go:165:18: undefined: runtime.NewClientConfig
internal/harness/runtime/client_test.go:176:18: undefined: runtime.NewClientConfig
FAIL	github.com/lonegunmanb/sofa/internal/harness/runtime [build failed]
```

Expected reason: `OpenerOptions` has no `SyncStderr` and no config seam is exported yet - exactly the
missing wiring the blueprint (A.1 item 1) reports.

### Stories 2 & 3 - `plugin_log_sink_test.go`, `host_launcher_test.go`

```console
$ go test ./internal/worker/runner/ -run TestPluginLogSink -count=1
internal/worker/runner/plugin_log_sink_test.go:45:15: undefined: newPluginLogSink
internal/worker/runner/plugin_log_sink_test.go:78:15: undefined: newPluginLogSink
... (9 undefined symbols)
FAIL	github.com/lonegunmanb/sofa/internal/worker/runner [build failed]

$ go vet ./internal/worker/runner/
internal/worker/runner/host_launcher_test.go:193:3: unknown field PluginLogger in struct literal of type SessionLaunchRequest
internal/worker/runner/host_launcher_test.go:194:3: unknown field PluginStderr in struct literal of type SessionLaunchRequest
```

Expected reason: no sink exists and `SessionLaunchRequest` cannot yet carry the logger/stderr sink.
All three stories are RED for the intended reason (missing production API), not for test-authoring
mistakes.

## Gate stability — `internal/server` WebSocket flake (pre-existing, out of slice ownership)

```console
$ go run ./scripts/check-go-quality.go
--- FAIL: TestWebSocket_GlobalAndRunFilteredPubSubFanOut (5.00s)
    server_test.go:1153: Received unexpected error: failed to get reader: context deadline exceeded
        (caller: server_test.go:1164)

$ # server package ALONE under CPU contention (no runner/harness test binary running)
$ for i in 1..8; do timeout 120 yes >/dev/null & done
$ go test ./internal/server/ -run TestWebSocket_GlobalAndRunFilteredPubSubFanOut -count=12
--- FAIL: TestWebSocket_GlobalAndRunFilteredPubSubFanOut (5.00s)      # same trace

$ go test ./internal/server/ -run TestWebSocket_GlobalAndRunFilteredPubSubFanOut -count=6
ok  	github.com/lonegunmanb/sofa/internal/server	0.757s            # uncontended: green

$ go run ./scripts/check-go-quality.go                                 # re-run, green
(exit 0)
```

`WSHub.subscribe` runs after `websocket.Accept` has already sent the 101, so a publish racing the
handler's registration is dropped for that connection, and the test publishes immediately after
`Dial`. The fix belongs to `internal/server/**`, which this slice must not modify — see `plan.md`
§ "Gate stability note — pre-existing `internal/server` WebSocket flake".

## Gate results (2nd revise round — QC-002/007/009/010)

All commands re-run with `GOPROXY=https://goproxy.cn GOSUMDB=off` after the QC-009 redesign and the
strengthened QC-002/QC-007 assertions:

```console
$ gofmt -l .
(empty output)

$ go vet ./...
(clean)

$ go test ./internal/worker/runner/ ./internal/harness/runtime/ -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
ok  github.com/lonegunmanb/sofa/internal/harness/runtime

$ go test ./... -count=1
(all packages ok, incl. internal/server)

$ go test ./internal/worker/runner/... ./internal/harness/runtime/... -race -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
ok  github.com/lonegunmanb/sofa/internal/harness/runtime

$ go test ./internal/worker/runner/ -run 'TestPluginLogSink|TestRunWorkAttempt|TestRunQCRound|TestNewRoundPluginLogSink|TestWorkerRunnerReworkLoopFreezeAndQCOverrides' -race -count=3
ok  github.com/lonegunmanb/sofa/internal/worker/runner

$ go run ./scripts/check-go-quality.go
(exit 0)

$ go -C plugins/sofa-harness-copilot test ./... -count=1
ok  github.com/lonegunmanb/sofa-harness-copilot/internal/server

$ git diff --check ead5908 -- internal/ specs/
(exit 0, no output)
```

## Gate results

All commands run in this workspace with `GOPROXY=https://goproxy.cn GOSUMDB=off` (module mirror only;
`go.sum` verification unchanged).

```console
$ gofmt -l .
(empty output)

$ go vet ./...
(clean, no output)

$ go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1
ok  github.com/lonegunmanb/sofa/internal/harness/runtime
ok  github.com/lonegunmanb/sofa/internal/worker/runner

$ go test ./... -count=1
(all packages ok)

$ go run ./scripts/check-go-quality.go        # the go_quality gate, re-run twice
(exit 0 both times; one earlier run redded only on the pre-existing internal/server
 TestWebSocket_GlobalAndRunFilteredPubSubFanOut flake -- see the gate stability note above)

$ go test ./internal/worker/runner/... -race -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner

$ go test ./internal/harness/runtime/... -race -count=1
ok  github.com/lonegunmanb/sofa/internal/harness/runtime

$ go -C plugins/sofa-harness-copilot test ./... -count=1
(ok -- blueprint acceptance gate)

$ go test ./internal/worker/runner/ -run 'TestPluginLogSink|TestRunWorkAttempt|TestRunQCRound|TestNewRoundPluginLogSink' -race -count=3
ok  github.com/lonegunmanb/sofa/internal/worker/runner
```

Manual smoke (not runnable in CI): under `sofa server --dev`, run one node and confirm
`<worker-tmp>/plugin-logs/<run_id>/<node>-e<epoch>-work-r<n>.log` exists and is non-empty. The
`TestWorkerRunnerReworkLoopFreezeAndQCOverrides` assertion now also proves the directory survives the
attempt cleanup and that exactly one non-empty file per Work/QC round (`work r1-r3`, `qc r1-r2`) is
created, each containing the marker that round's own sink wrote.

All gates were re-run with `GOPROXY=https://goproxy.cn GOSUMDB=off` (the sandbox cannot reach
`proxy.golang.org`) after the QC-003…QC-006 fixes; every one was green:

```console
$ go vet ./...
(clean)
$ go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1
ok  github.com/lonegunmanb/sofa/internal/harness/runtime   5.796s
ok  github.com/lonegunmanb/sofa/internal/worker/runner     0.266s
$ go test ./... -count=1
(all packages ok, incl. internal/server)
$ go test ./internal/worker/runner/... ./internal/harness/runtime/... -race -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
ok  github.com/lonegunmanb/sofa/internal/harness/runtime
$ go test ./internal/worker/runner/ -run 'TestPluginLogSink|TestRunWorkAttempt|TestRunQCRound|TestNewRoundPluginLogSink' -race -count=3
ok  github.com/lonegunmanb/sofa/internal/worker/runner
$ go run ./scripts/check-go-quality.go
(exit 0)
$ go -C plugins/sofa-harness-copilot test ./... -count=1
ok  github.com/lonegunmanb/sofa-harness-copilot/internal/server
```
