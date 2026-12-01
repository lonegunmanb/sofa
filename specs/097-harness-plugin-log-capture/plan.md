# Implementation Plan: Harness Plugin Log Capture

**Feature**: `097-harness-plugin-log-capture`
**Blueprint**: `docs/stage5/bugfix-harness-observability-and-hang-prevention.md` § 子任务 A
**Scope**: 2 modified production files in `internal/harness/runtime`, 3 modified + 2 new files in
`internal/worker/runner`, plus tests. No other package is touched.

## Architecture

```
WorkerRunner.runWorkAttempt   (phase "work")
WorkerRunner.runQCRound       (phase "qc")
  │
  ├─ newRoundPluginLogSink(req, phase, round)            worker_runner.go
  │     baseTempRoot = TrimSpace(req.TempRoot) ?: os.TempDir()
  │     path = <baseTempRoot>/plugin-logs/<run>/<node>-e<epoch>-<phase>-r<round>.log
  │        ▲ sibling of execRoot → survives defer os.RemoveAll(execRoot)
  │     └─ newPluginLogSink(path, onWarn)                plugin_log_sink.go (NEW)
  │           Logger()       → hclog.New(Name:"plugin", Output:file, Level:Debug)
  │           StderrWriter() → line-splitting, mutex-protected, warn-truncate-redact, cap 50
  │           Close()        → flush + close (idempotent, nil-safe)
  │
  ├─ SessionLaunchRequest{PluginLogger, PluginStderr}     types.go
  │     ├─ ContainerSessionLauncher.Launch → harnessruntime.OpenerOptions{Logger, SyncStderr}
  │     └─ HostSessionLauncher.Launch      → harnessruntime.OpenerOptions{Logger, SyncStderr}
  │                                         host_launcher.go
  └─ baseClientConfig(opts)                               client.go
        Logger       → cfg.Logger            (nil → hclog.NewNullLogger())
        SyncStderr   → cfg.SyncStderr + cfg.Stderr   (raw subprocess stderr, see research R2)
        StartTimeout → cfg.StartTimeout      (default 1m unchanged)
```

Close ordering: `defer sink.Close()` is registered **before** the handle-close defer, so the handle
(`pluginClient.Kill()`, which joins go-plugin's stderr readers) runs first; the success path calls
`handle.Close()` then `sink.Close()` explicitly.

## Ordered steps

| # | Step | Files |
| --- | --- | --- |
| 1 | Spec artifacts (spec/plan/research/data-model/contracts/tasks) | `specs/097-harness-plugin-log-capture/` |
| 2 | RED: client config wiring test | `internal/harness/runtime/client_test.go` |
| 3 | RED: sink tests (persistence, warn/truncate/redact, cap, concurrency, idempotent close) | `internal/worker/runner/plugin_log_sink_test.go` |
| 4 | RED: host launcher forwarding test (self-exec helper) | `internal/worker/runner/host_launcher_test.go` |
| 5 | GREEN: `OpenerOptions.SyncStderr` + `baseClientConfig` wiring + `NewClientConfig` seam | `internal/harness/runtime/client.go` |
| 6 | GREEN: `SessionLaunchRequest.PluginLogger/PluginStderr` + container forwarding | `internal/worker/runner/types.go` |
| 7 | GREEN: host launcher forwarding | `internal/worker/runner/host_launcher.go` |
| 8 | GREEN: `pluginLogSink` implementation | `internal/worker/runner/plugin_log_sink.go` (new) |
| 9 | GREEN: per-round sink creation + `onWarn` → `EventSessionWarning` + close ordering | `internal/worker/runner/worker_runner.go` (`runWorkAttempt`, `runQCRound`, helper only) |
| 10 | REFACTOR + gates | all of the above |

## File-touch list

| File | Action |
| --- | --- |
| `internal/harness/runtime/client.go` | modify (`OpenerOptions.SyncStderr`, `baseClientConfig`, `NewClientConfig` seam) |
| `internal/harness/runtime/client_test.go` | modify (add `TestBaseClientConfigWiresLoggerAndSyncStderr`) |
| `internal/worker/runner/types.go` | modify (`SessionLaunchRequest` fields, `ContainerSessionLauncher.Launch`) |
| `internal/worker/runner/host_launcher.go` | modify (`HostSessionLauncher.Launch`) |
| `internal/worker/runner/host_launcher_test.go` | modify (`TestMain` helper guard, `TestHostSessionLauncherForwardsPluginStderrAndLogger`) |
| `internal/worker/runner/worker_runner.go` | modify (`runWorkAttempt`, `runQCRound`, `newRoundPluginLogSink`) |
| `internal/worker/runner/plugin_log_sink.go` | **new** |
| `internal/worker/runner/plugin_log_sink_test.go` | **new** |
| `internal/worker/runner/runner_test.go` | modify (one leftover-tempRoot assertion - see Deviations) |
| `internal/worker/runner/runner_integration_test.go` | modify (same assertion, integration tag) |

Explicitly **not** touched: `internal/session/**`, `internal/cli/server_cmd*.go`, `internal/server/**`,
`plugins/sofa-harness-copilot/**`, `docs/stage5/bugfix-harness-observability-and-hang-prevention.md`.

## Constitution Check

| Principle | Assessment |
| --- | --- |
| **I. Spec-First Delivery** | ✅ This folder (`spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/plugin-log-sink.md`, `tasks.md`) was authored before any production change, and the scope is exactly blueprint subtask A. |
| **II. Strict TDD** | ✅ RED tests precede implementation in `tasks.md`; RED output is recorded below. `client_test.go`, `plugin_log_sink_test.go` and `host_launcher_test.go` fail with `undefined: SyncStderr/NewClientConfig/newPluginLogSink/PluginLogger` before GREEN. |
| **III. Pure Core & Real-Dependency Boundaries** | ✅ `pluginLogSink` is deterministic filesystem-only logic with an injected `onWarn`; the go-plugin boundary stays behind `OpenerOptions`; the launcher test uses a *real* subprocess (self-exec helper), not a mocked `exec.Cmd`. |
| **IV. Runtime Enforcement Over Prompt Trust** | ✅ Diagnostics are captured by the runtime (process stderr + hclog), not by asking an agent to self-report; log files are `0600` under `0700` dirs. No gate/verdict semantics change. |
| **V. Single-Node & Distributed Parity** | ✅ The sink lives in the shared `WorkerRunner` code path used by both `sofa server --dev` and distributed Dapr mode; path resolution mirrors `Run`'s `TempRoot` rule, so both modes produce the same layout. |
| **VI. Research-First & Surgical Task Sizing** | ✅ go-plugin v1.8.0 and hclog v1.6.3 sources were read before deciding (research R2/R3), which is why `cfg.Stderr` is wired in addition to `cfg.SyncStderr`. Single-purpose slice: observability only; watchdog/close/cancel live in sibling slices B/C/D with disjoint file ownership. No `golden` capability re-implemented; no new dependency. |

No complexity exceptions required.

## Deviations (all documented, none change the A.2 contract)

1. **`cfg.Stderr` is wired in addition to `cfg.SyncStderr`.** go-plugin v1.8.0 only routes the raw
   subprocess stderr (where panics/tracebacks appear) through `ClientConfig.Stderr`
   (`client.go:1196`); `SyncStderr` only carries muxer-synced stdio (`grpc_client.go:80`). Writing to
   both from the single `OpenerOptions.SyncStderr` is required for A's purpose ("capture crash
   output"). Verified by `TestBaseClientConfigWiresLoggerAndSyncStderr`.
2. **Exported `NewClientConfig` seam.** `client_test.go` is `package runtime_test` and A.1 forbids new
   files in that package, so the unexported `baseClientConfig` is exposed through a one-line,
   documented wrapper. No behavior change.
3. **`internal/worker/runner/runner_test.go` and `runner_integration_test.go`.** Both contain a
   pre-existing "zero leftover execution dirs in TempRoot" sweep that the blueprint-mandated
   persistent `<baseTempRoot>/plugin-logs/<run>/` layout necessarily violates. The sweep now skips
   that one directory (all other leftovers are still asserted empty) and the unit test additionally
   asserts exactly one file per Work/QC round, each holding the marker that round's sink wrote. No other slice owns
   these files (B: `internal/server` + `internal/cli`; C: `internal/session` + copilot plugin;
   D: `internal/session`), so this does not create a merge conflict.

4. **QC-001 follow-up — ordered warning delivery.** The first implementation collected warning
   lines under the write mutex but invoked `onWarn` after unlocking, so two concurrent writers could
   unlock in the opposite order and deliver callbacks out of file order (caught by QC). The contract
   now requires file order, so warnings are appended to a FIFO **while the write mutex is held** and
   a single dispatcher goroutine is the only `onWarn` caller; `Close` drains the queue before
   returning. This keeps the original non-blocking guarantee (writers only take the short-lived
   queue mutex; a blocked callback delays callbacks, never writes) and is proven by
   `TestPluginLogSinkDeliversWarningsInFileOrder`, which was run RED against the old
   emit-after-unlock path and reordered callbacks in 5/5 runs.
5. **QC-002 follow-up — WorkerRunner round-wiring tests.** QC correctly noted that launcher/sink unit
   tests cannot prove the `runWorkAttempt`/`runQCRound` invariants. Added, in
   `plugin_log_sink_test.go` (the only new test file this slice is allowed), four focused tests that
   drive both phases through a fake `Opener`/handle/launcher: per-round sink injection and
   `PluginStderr`/`PluginLogger` forwarding, warning → `EventSessionWarning` mapping with
   `SessionRole`/`Round`/`Text`, sink-closed-**after**-`handle.Close()` ordering (a marker written
   inside `handle.Close()` must appear in the log), and exactly one best-effort warning plus
   continued execution when the sink cannot be created.
6. **QC-003 follow-up — independent raw/synced stderr buffers.** The first sink used one shared
   line-assembly buffer for both `ClientConfig.Stderr` and `ClientConfig.SyncStderr`. Those writers
   are fed by different go-plugin goroutines, so interleaved partial fragments could splice two
   unrelated messages into one line (e.g. `harmless-` + `error-line` became `harmless-error-line`,
   falsely marking a harmless line as a warning). Each channel
   now owns a `pluginLogStream`; `runtime.StderrStreams.SyncStderrWriter()` lets `baseClientConfig`
   hand the muxer channel its own writer while `Stderr` keeps the sink writer. Proven RED then GREEN
   by `TestPluginLogSinkKeepsStderrStreamsIndependent`.
7. **QC-004 follow-up — unterminated lone trailing CR kept verbatim.** `pluginLogStream.flush` used
   to `TrimSuffix(..., "\r")` on the final tail even without an `LF`, rewriting the plugin's last
   bytes. Only a `CR` that precedes a real `LF` is normalised now; a lone trailing `CR` is persisted
   as-is. Proven RED then GREEN by `TestPluginLogSinkPreservesLoneTrailingCarriageReturn`.
8. **QC-005 follow-up — container launcher forwarding seam.** The QC-005 review asked for proof that
   `ContainerSessionLauncher` (not only `HostSessionLauncher`) forwards `PluginLogger`/`PluginStderr`
   into `OpenerOptions`. `newContainerOpener` is now a package var seam so
   `TestContainerSessionLauncherForwardsPluginStderrAndLogger` can assert the forwarded values
   without a real container runtime; the diagnostic seam is unchanged in production.
9. **QC-006 follow-up — approved sweep-test collateral (human sign-off).** The two pre-existing
   "zero leftover execution dirs in TempRoot" sweeps necessarily conflict with the blueprint's
   verbatim `<baseTempRoot>/plugin-logs/<run>/` path. The human operator approved option (a): keep
   the blueprint path verbatim and let the two sweeps skip exactly `plugin-logs`. The unit sweep is
   strengthened rather than weakened — it now also asserts the `plugin-logs/<run>` directory and one
   log file per Work/QC round exist; every other entry must still be empty. No other slice owns
   `runner_test.go`/`runner_integration_test.go`.

10. **QC-002 follow-up — the round tests now prove the wiring, not just a non-nil value.** The
    earlier versions only checked that `PluginLogger` was non-nil and accepted any error, so they
    would have passed with the logger forwarding deleted. Both round tests now assert that the
    plugin opener ran **exactly once**, that the opener's error survives the capture path, and that
    an `hclog` line written through the injected logger lands in that round's file. The QC tests
    additionally disable lifecycle retries (`RetryOverride{LifecycleRetries: 0}`) and the backoff
    sleep, because the fake opener always fails and the default 10 retries × 10 s backoff would
    otherwise dominate the test.
11. **QC-009 follow-up — `Write`/`Close` atomicity.** The sink now holds one mutex for the entire
    `Write` payload (line assembly + persistence + post-close decision), and `Close` performs the
    tail flush, the `closed` transition and `file.Close()` under that same mutex. Previously a
    `Write` that had already persisted a prefix could be interrupted by `Close`, dropping the tail
    of an accepted payload. `file` is now an `io.WriteCloser` and `newPluginLogSinkFromFile` exists
    so `TestPluginLogSinkCloseDoesNotDropPartialWrite` can block a write mid-payload, start `Close`,
    and prove that `Close` waits and that the payload persists entirely (and that a write starting
    after `Close` is discarded whole). The per-stream mutex, `flush()`, `persistLine()` and
    `writeError()` are gone; buffers live in `pluginLogSink.buffers[channel]`.
12. **QC-007/QC-010 follow-up — artifacts match what the tests assert.** The unit sweep now asserts
    exactly five persistent files (`-e1-work-r{1,2,3}.log`, `-e1-qc-r{1,2}.log`; rounds are 1-based)
    and that each file contains the marker written by that round's own sink, instead of only
    "the directory is non-empty". `tasks.md` Story 4 is re-ordered test-first, the QC follow-up
    sections distinguish historical from follow-up RED runs, and the verification map lists the QC
    close-ordering and creation-failure variants explicitly.

## Verification gates
Commands are run with `GOPROXY=https://goproxy.cn GOSUMDB=off` because this sandbox cannot reach
`proxy.golang.org` (documented in 096); the mirror only supplies module sources — `go.sum`
verification and every gate criterion are unchanged.

| Gate | Command | Result |
| --- | --- | --- |
| Formatting | `gofmt -l .` | see "Gate results" |
| Vet | `go vet ./...` | see "Gate results" |
| Targeted tests | `go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1` | see "Gate results" |
| Full suite | `go test ./... -count=1` | see "Gate results" |
| Race (sink) | `go test ./internal/worker/runner/... -race -count=1` | see "Gate results" |

Manual smoke (documented, not CI-runnable): under `sofa server --dev`, run one node, then

```bash
ls -l .sofa-dev-state/worker-tmp/plugin-logs/<run_id>/
head -40 .sofa-dev-state/worker-tmp/plugin-logs/<run_id>/*-e1-work-r0.log
```

must show a non-empty `*-e<epoch>-work-r<n>.log` even though the node's `execRoot` was removed.

## Gate stability note — pre-existing `internal/server` WebSocket flake

The `go_quality` gate (`go run ./scripts/check-go-quality.go` → `go test ./... -count=1`) redded once
on `TestWebSocket_GlobalAndRunFilteredPubSubFanOut` (`internal/server`), which this slice does not
own and does not modify. Root cause, confirmed by direct reproduction:

- `WSHub.Publish` (`internal/server/ws_hub.go`) only delivers to clients already present in
  `hub.clients`, but `/api/v1/ws` calls `s.hub.subscribe(...)` **after** `websocket.Accept` has
  already returned the HTTP 101 response. A client whose `Dial` returns can therefore publish before
  its own handler registers, and that event is silently dropped for that connection.
- `server_test.go` publishes immediately after `Dial` with no subscription-ready handshake, so under
  CPU contention the `runA`-filtered connection misses `run-a` and its `Read` burns the shared 5 s
  context → `failed to get reader: context deadline exceeded` at `server_test.go:1163→1164`.

Evidence that this is independent of this slice:

```console
$ go list -deps ./internal/server | grep -E 'internal/(harness/runtime|worker/runner)$'
github.com/lonegunmanb/sofa/internal/harness/runtime
github.com/lonegunmanb/sofa/internal/worker/runner      # packages exist in the graph, but the test
                                                       # exercises only the WS hub + a fake daemon
$ git log --oneline -3 -- internal/server/server_test.go
bee33a5 ... 928d228 ... 02e0ee5                        # untouched by this slice (stage3/4/5 slices)

# 8 CPU-burning processes (`timeout 120 yes >/dev/null`) while running ONLY the server package,
# with no worker/harness test binary in play:
$ go test ./internal/server/ -run TestWebSocket_GlobalAndRunFilteredPubSubFanOut -count=12
--- FAIL: TestWebSocket_GlobalAndRunFilteredPubSubFanOut (5.00s)
    server_test.go:1153: ... failed to get reader: context deadline exceeded
        (caller: server_test.go:1164)

$ # uncontended, same binary
$ go test ./internal/server/ -run TestWebSocket_GlobalAndRunFilteredPubSubFanOut -count=6
ok  	github.com/lonegunmanb/sofa/internal/server	0.757s
```

Because the fix lives in `internal/server/**` (owned by another slice and excluded from this slice's
file ownership), it is **not** applied here. Recommended minimal fix for the owning slice: register
`hub.subscribe` before `websocket.Accept` (unsubscribing on accept failure), or have the test wait for
a subscription-ready signal before calling `HandlePubSubEvent`. The gate was re-run twice and was
green.

## RED evidence

See `tasks.md` § "RED output" for the captured failing runs.

## Gate results

All gates pass; the full command transcript is in `tasks.md` § "Gate results".

| Gate | Result |
| --- | --- |
| `gofmt -l .` | empty |
| `go vet ./...` | clean |
| `go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1` | ok |
| `go test ./... -count=1` | ok (one pre-existing `internal/server` websocket flake under load; passes in isolation and on re-run) |
| `go test ./internal/worker/runner/... -race -count=1` | ok |
| `go -C plugins/sofa-harness-copilot test ./... -count=1` | ok |

All gates were re-run after the QC-001/QC-002 follow-up and stayed green:

```console
$ gofmt -l .
(empty output)
$ go vet ./...
(clean)
$ go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1
ok  github.com/lonegunmanb/sofa/internal/harness/runtime
ok  github.com/lonegunmanb/sofa/internal/worker/runner
$ go test ./internal/worker/runner/... -race -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
$ go test ./... -count=1
(no failures)
$ go -C plugins/sofa-harness-copilot test ./... -count=1
ok  github.com/lonegunmanb/sofa-harness-copilot/internal/server
```

All gates were re-run once more after the QC-003…QC-006 follow-up (with
`GOPROXY=https://goproxy.cn GOSUMDB=off`, because this sandbox cannot reach `proxy.golang.org`) and
were green:

```console
$ gofmt -l .
(empty output)
$ go vet ./...
(clean)
$ go test ./internal/harness/runtime/... ./internal/worker/runner/... -count=1
ok  github.com/lonegunmanb/sofa/internal/harness/runtime     5.796s
ok  github.com/lonegunmanb/sofa/internal/worker/runner       0.266s
$ go test ./... -count=1
(all packages ok)
$ go test ./internal/worker/runner/... ./internal/harness/runtime/... -race -count=1
ok  github.com/lonegunmanb/sofa/internal/worker/runner
ok  github.com/lonegunmanb/sofa/internal/harness/runtime
$ go test ./internal/worker/runner/ -run 'TestPluginLogSink|TestRunWorkAttempt|TestRunQCRound|TestNewRoundPluginLogSink' -race -count=3
ok  github.com/lonegunmanb/sofa/internal/worker/runner
$ go run ./scripts/check-go-quality.go
(exit 0)
$ go -C plugins/sofa-harness-copilot test ./... -count=1
ok  github.com/lonegunmanb/sofa-harness-copilot/internal/server
$ git --no-pager diff --check ead5908 -- internal/ specs/
(exit 0; no whitespace errors)
```
