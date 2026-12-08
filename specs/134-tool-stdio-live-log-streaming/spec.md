# Spec: Slice 134 — Tool stdio Live Redacted Log Streaming

**Feature**: `specs/134-tool-stdio-live-log-streaming/`
**Blueprint**: `docs/stage9/134-tool-stdio-live-log-streaming.md`
**Design**: `docs/stage9/tool-out-of-band-ipc-and-stream-separation-design.md` §2 (defences 5, 7, 8), §4
**Depends on**: slice `133` (out-of-band channel, `4 MiB + 1` `cappedBuffer`,
`ExecutorOptions.Redactor`).

## 1. Problem statement

After slice 133 the structured payload of a custom tool travels on `SOFA_TOOL_RESULT_PATH`, so
`stdout`/`stderr` are a pure human-readable log stream. Nothing consumed that stream: a long-running
tool produced no dashboard output until it exited, the node log archived one block at the end, and
`StallWatchdog` could not tell a happily-logging tool from a hung one.

Slice 134 connects the stream to `nodeLogPipeline` (live `LogTable` + archived JSONL) and to the
`StallWatchdog` keepalive, with **zero interface signature changes and zero frontend changes**.

## 2. User stories

- **US1 — Live logs**: as an operator I watch a custom tool's output appear line by line while it runs,
  instead of after it exits.
- **US2 — Never a broken secret**: as a security reviewer a 2 KiB JWT split across two `Write` calls is
  still redacted exactly once; the literal `[REDACTED]` is never cut in half.
- **US3 — Flood-proof**: as a worker owner `yes ""` cannot produce a million Dapr `PublishEvent` calls;
  the stream stops at `2 MiB` / `2048` events after printing one truncation notice.
- **US4 — Closed lines**: as the dashboard author every flushed batch ends with `\n`, so
  `logStream.ts`'s `DELTA_KINDS` never glues two lines together.
- **US5 — No false stall**: as a tool author a tool that keeps logging is never killed as stalled,
  because every chunk advances `GateController.LastActivity()`.
- **US6 — QC parity**: as a reviewer QC custom tools stream exactly like work custom tools.

## 3. Functional requirements

- **FR-001** `internal/redact`: `Redactor` keeps length-descending `patterns` and `maxPatternLen`;
  `MaxPatternLen()`, `Merge(extraSecrets)` and
  `ScrubStreamChunk(raw []byte, maxHoldback int) (emitted string, remaining []byte)`.
- **FR-002** `ScrubStreamChunk` computes `holdback := min(MaxPatternLen()-1, maxHoldback)` and cuts on
  the **raw** bytes, so `len(scrubbed) - holdback < 0` can never panic and `[REDACTED]` can never be
  split.
- **FR-003** `utf8SafeCutBefore(raw, limit)` backtracks at most `k ∈ [1,3]` bytes and only when the
  cut really lands inside a multi-byte rune, so a run of `0x80` bytes cannot loop forever.
- **FR-004** The slow path replays the `patterns` greedily left-to-right, byte-for-byte identical to
  `strings.Replacer`, so a straddling match is resolved exactly like `Scrub`.
- **FR-005** `internal/sandbox/runtime` exposes `StreamingEngine` (`ExecStream`),
  `WithExecOutputStreams(ctx, stdout, stderr)` and `ExecOutputStreamsFromContext(ctx)`;
  `NewPodmanContainerExec` auto-detects `StreamingEngine` and pulls the writers from `ctx`, so
  `ToolExecFactory`, `internal/cli/*` and `withHostDeviceEnv` are untouched (GPU lease isolation
  preserved).
- **FR-006** `internal/tool/runtime/stream.go` defines `MaxStreamLineBytes = 16 << 10`,
  `MaxStreamTotalBytes = 2 << 20`, `MaxStreamEvents = 2048`,
  `maxSecretHoldbackBytes = MaxStreamLineBytes / 2`, `StreamTruncatedNotice`,
  `ToolOutputChunk{CallID,ToolName,Text}`, `WithToolOutputObserver`,
  `ToolOutputObserverFromContext`, `streamBudget` and `redactingLineStreamer`.
- **FR-007** Complete lines (terminated by `\n` or a standalone `\r`), a non-empty `Flush()` tail and
  the truncation notice all end with `\n`; only a forced split of a line longer than `16 KiB` omits the
  trailing newline.
- **FR-008** All complete lines produced by one `Write` merge into a single multi-line event when they
  fit in `16 KiB`; the budget is shared by `stdout` and `stderr`.
- **FR-009** `GateController.EmitToolOutput(callID, toolName, text)` calls `TouchActivity()` first,
  then emits `runtime.EventToolShellOutput` through the already-`stampSessionEvent`-bound `onEvent`.
- **FR-010** `RunQCPhase` binds an `OnEvent` sink so QC custom tools emit `EventToolShellOutput`
  symmetrically with work custom tools.
- **FR-011** `buildCustomAndMCPTools` and `WrapCustomTerminateHandler` inject
  `toolruntime.WithToolOutputObserver` so the executor can tee into the observer.
- **FR-012** `Executor.Invoke` reads the observer from `ctx`, attaches stdout/stderr streamers through
  `sandboxruntime.WithExecOutputStreams`, and calls `Flush()` on both when the call ends — including on
  timeout and on error.
- **FR-013** `action "tool"` and `trap "probe"` carry no session observer and therefore silently emit
  nothing.

## 4. Non-functional requirements

- **NFR-001** Zero changes to `internal/actor/*`, `internal/server/*`, `internal/cli/*`,
  `internal/worker/runner/types.go` and `web/*`.
- **NFR-002** Zero signature changes to `ToolExecFactory`, `ContainerExecFunc` and `ExecResult`.
- **NFR-003** `withHostDeviceEnv` is untouched, so `CUDA_VISIBLE_DEVICES` isolation is preserved.

## 5. Out of scope

Any frontend change; any new WebSocket topic; any change to the event schema.
