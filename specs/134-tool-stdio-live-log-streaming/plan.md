# Plan: Slice 134 — Tool stdio Live Redacted Log Streaming

**Feature**: `specs/134-tool-stdio-live-log-streaming/`
**Spec**: [spec.md](./spec.md) · **Research**: [research.md](./research.md) ·
**Data model**: [data-model.md](./data-model.md) · **Contracts**: [contracts/](./contracts/) ·
**Tasks**: [tasks.md](./tasks.md)

## 1. Approach

The slice is a pipeline of four independent, individually-testable stages. Each stage is pure or
nearly pure, so all of the security-critical logic is covered by Tier 1 tests:

```
tool process
   │  stdout / stderr (raw bytes)
   ▼
engine ExecStream  (sandbox/runtime)        ── tees into 4 MiB+1 capture AND a live writer
   │
   ▼
redactingLineStreamer (tool/runtime)        ── assemble lines → split-secret redaction → budget
   │  ToolOutputChunk{CallID,ToolName,Text}
   ▼
observer (ctx)                              ── injected by session
   │
   ▼
GateController.EmitToolOutput               ── TouchActivity() then EventToolShellOutput
   │
   ▼
nodeLogPipeline → LogTable (live) + JSONL (archive)
```

Because the observer travels on `ctx`, `Executor.Invoke`, `ToolExecFactory` and `ContainerExecFunc`
keep their exact signatures.

## 2. Stage-by-stage plan

### Stage A — redaction kernel (`internal/redact`)

- Keep `patterns` (already byte-length descending from `New`) and `maxPatternLen`.
- `ScrubStreamChunk`:
  1. `holdback := min(MaxPatternLen()-1, maxHoldback)`; if `r == nil || r.replacer == nil || holdback <= 0`
     emit everything via `utf8SafeCutBefore(raw, len(raw))`;
  2. if `len(raw) <= holdback` return `("", clone(raw))`;
  3. `cut := utf8SafeCutBefore(raw, len(raw)-holdback)`;
  4. **fast path**: if `Scrub(full) == Scrub(left)+Scrub(right)` no pattern straddles the cut, so
     emit `Scrub(left)` and return `right`;
  5. **slow path**: walk `patterns` greedily from the cut, exactly like `strings.Replacer`.
- `utf8SafeCutBefore` bounds the backtrack to 3 bytes and only fires for a genuine continuation
  sequence, which is what stops a `0x80` run from spinning.
- `Merge(extra)` derives patterns from extra secrets and rebuilds a `Redactor`, so a node-level
  `sensitive` variable and a per-call `env_refs` secret share one ordered pattern list.

Tests: long JWT repeated across the window without panic, `0x80` byte run without a hang,
straddling slow path byte-identical to `Scrub`, `Merge` ordering, empty redactor passthrough.

### Stage B — engine streaming (`internal/sandbox/runtime`)

- `StreamingEngine`, `WithExecOutputStreams`, `ExecOutputStreamsFromContext` (see slice 133 T008).
- `PodmanEngine.ExecStream` / `HostEngine.ExecStream` / `DispatchEngine.ExecStream`.
- `NewPodmanContainerExec` in `internal/tool/runtime/executor.go` type-asserts `StreamingEngine`,
  takes the writers from `ctx`, and falls back to `Exec` when the engine is not streaming-capable.
  `withHostDeviceEnv` is not touched.

Tests: `stream_exec_test.go` (see slice 133 T007) plus the executor-level streaming test.

### Stage C — line assembly + budget (`internal/tool/runtime/stream.go`)

- `streamBudget` owns `MaxStreamTotalBytes` and `MaxStreamEvents`; `Emit` is silent once exhausted
  after emitting `StreamTruncatedNotice` exactly once.
- `redactingLineStreamer`:
  - `holdback()` = `min(MaxPatternLen()-1, maxSecretHoldbackBytes)`;
  - `Write` scans for `\n` / standalone `\r`, scrubs `s.buf[:lineEnd]` **before** truncating (aliasing
    hazard), merges all complete lines of this write into one event when they fit in `16 KiB`;
  - a line longer than `MaxStreamLineBytes` forces a chunk of exactly `MaxStreamLineBytes` plus the
    holdback window and omits the trailing `\n`;
  - `Flush` emits any non-empty remainder with a trailing `\n`;
  - `sanitizeValidUTF8` replaces invalid bytes so the dashboard never receives broken runes.
- Two streamers (stdout, stderr) share one budget, both injected through
  `sandboxruntime.WithExecOutputStreams`.

Tests: secret straddling two `Write` calls, >1 KiB JWT with Base64 expansion repeated across forced
splits without panic, `0x80` run without a hang, empty-line flood tripping the `2048`-event budget,
multi-line batching, trailing-`\n` on every flushed batch, truncated notice emitted once.

### Stage D — session wiring (`internal/session`)

- `GateController.EmitToolOutput(callID, toolName, text)`: `TouchActivity()` → emit
  `runtime.EventToolShellOutput`. Note `watchdog.go` already exempts an active host tool call via
  `ActiveHostToolCalls() > 0`, so the activity advance is what keeps a *container* tool alive.
- `RunQCPhase`: add `qcEventMu` / `qcEventSink` / `qcForwardEvent`; bind `OnEvent` to the sink so a
  late `stampSessionEvent` still stamps QC events.
- `buildCustomAndMCPTools` and `WrapCustomTerminateHandler`: `ctx = toolruntime.WithToolOutputObserver(ctx, callID, fn)`
  where `fn` calls `gates.EmitToolOutput`.

Tests: `TestGateControllerEmitToolOutputEmitsAndAdvancesActivity` (controlled clock),
`TestRunWorkPhaseStreamsCustomToolOutputLive`, `TestRunQCPhaseStreamsCustomToolOutputLive` — the last
two assert `ToolCallID`, `ToolName`, `SessionRole`, `Round`, `SessionID`, `Model` and the trailing
`\n`.

### Stage E — negative scope

`action "tool"` / `trap "probe"` contexts carry no observer, so nothing is emitted; verified by the
existing action and probe suites staying green.

## 3. Test-harness hazards discovered

| Hazard | Rule adopted |
|---|---|
| `require.*`/`t.Fatal` inside a turn-action goroutine calls `Goexit`, so `RunWorkPhase`'s watchdog never receives `doneCh` and the test hangs | turn actions return errors; assertions happen on the outer goroutine |
| A fake clock makes the real-time watchdog see a huge idle gap | only `GateController` unit tests inject `Now`; phase tests use real time |
| A work phase only ends on `sofa_complete_work` or an accepted terminate | phase tests call the terminate tool |
| `ToolBinding.EffectiveName()` returns `ExposedName` then `Spec.ID` | tests set `ExposedName` |

## 4. Validation

```
gofmt -l internal cmd
go vet ./...
go test ./internal/redact/ ./internal/sandbox/runtime/ ./internal/tool/runtime/ \
        ./internal/session/ ./internal/worker/... -count=1
go run ./scripts/check-go-quality.go
```
