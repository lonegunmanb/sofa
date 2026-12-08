# Data Model: Slice 134 — Tool stdio Live Redacted Log Streaming

## 1. Constants (`internal/tool/runtime/stream.go`)

| Name | Value | Purpose |
|---|---|---|
| `MaxStreamLineBytes` | `16 << 10` | cap on one merged batch / forced-split chunk |
| `MaxStreamTotalBytes` | `2 << 20` | total bytes one tool call may stream |
| `MaxStreamEvents` | `2048` | total events one tool call may produce |
| `maxSecretHoldbackBytes` | `MaxStreamLineBytes / 2` = `8192` | hard cap on the sliding redaction window |
| `StreamTruncatedNotice` | `"[tool stdio stream truncated]\n"` | emitted exactly once when a budget trips |

## 2. `ToolOutputChunk`

```go
type ToolOutputChunk struct {
    CallID   string // the tool-call id owned by the session's GateController
    ToolName string // the exposed tool name shown in the drawer
    Text     string // already redacted, already newline-closed (except a forced split)
}
```

## 3. `redactingLineStreamer`

```go
type redactingLineStreamer struct {
    redactor *redact.Redactor
    budget   *streamBudget
    buf      []byte // incomplete tail, already holdback-aware
}
```

| Method | Contract |
|---|---|
| `Write(p []byte) (int, error)` | always reports `len(p)`; never fails, because a broken log stream must not kill a tool |
| `Flush()` | emits any non-empty remainder with a trailing `\n`, then clears the buffer |
| `scrub(raw []byte) string` | delegates to `redact.ScrubStreamChunk`-derived text for the emitted window |
| `holdback() int` | `min(redactor.MaxPatternLen()-1, maxSecretHoldbackBytes)`, `0` for a nil redactor |

### `Write` state machine

```
append p to buf
loop:
  find the earliest terminator (\n, or \r not followed by \n)
  if none:
     if len(buf) > MaxStreamLineBytes + holdback:
         emit forced chunk  = scrub(buf[:MaxStreamLineBytes+holdback])   (no trailing \n)
         buf = buf[MaxStreamLineBytes+holdback:]                          (tail re-appended verbatim)
         continue
     break
  line := buf[:lineEnd]                    (terminator included)
  text := scrub(line[:len(line)-terminatorLen])   ← scrub BEFORE truncating (aliasing)
  accumulate text into the batch, truncating each line at MaxStreamLineBytes
  buf = buf[lineEnd:]
emit the accumulated batch as ONE event with a trailing \n
```

## 4. `streamBudget`

| Field | Meaning |
|---|---|
| `total` | bytes emitted so far |
| `events` | events emitted so far |
| `exhausted` | set once `total > MaxStreamTotalBytes` or `events > MaxStreamEvents` |
| `notified` | the truncation notice has been emitted |

`Emit(text)`: drops everything once `exhausted`; on the first trip emits `StreamTruncatedNotice` and
sets `notified`. One budget is shared by the stdout and the stderr streamer of a single call, so
`2 MiB`/`2048` are hard per-call totals.

## 5. `redact.Redactor` additions

| Member | Contract |
|---|---|
| `patterns []string` | already sorted by descending byte length by `New` |
| `maxPatternLen int` | `len(patterns[0])`, `0` for an empty set |
| `MaxPatternLen() int` | nil-safe |
| `Merge(extra []string) *Redactor` | returns the receiver unchanged for an empty `extra`, else rebuilds with `r.patterns ∪ derivePatterns(extra)` re-sorted descending |
| `ScrubStreamChunk(raw []byte, maxHoldback int) (string, []byte)` | `(emitted, remaining)`; see the algorithm in [research.md](./research.md) R1–R4 |

`derivePatterns` produces Base64/URL/PEM companions, so `MaxPatternLen()` can exceed the raw secret
length — assert `>=`, never `==`.

## 6. Session-level types

| Type | Field / method | Contract |
|---|---|---|
| `GateController` | `EmitToolOutput(callID, toolName, text string)` | `TouchActivity()` first, then `onEvent(runtime.Event{Kind: EventToolShellOutput, ...})` with `g.now()` |
| `QCSessionConfig` | `Now func() time.Time` | injectable clock for the QC gate controller |
| QC event sink | `qcEventMu`, `qcEventSink`, `qcForwardEvent` | lets `RunQCPhase` bind `OnEvent` after `stampSessionEvent` exists |

## 7. Event contract (unchanged schema)

`runtime.EventToolShellOutput` delivers:

| Field | Source |
|---|---|
| `Kind` | `EventToolShellOutput` |
| `ToolCallID` | the observer's `callID` |
| `ToolName` | the observer's `toolName` |
| `Text` | the redacted batch, newline-closed |
| `TimestampUnixNano` | `GateController.now()` |
| `SessionRole` / `Round` / `SessionID` / `Model` | stamped by `stampSessionEvent` |

## 8. Budget arithmetic examples

| Stream | Result |
|---|---|
| `100 × 1 KiB` lines | `100` events, ~`100 KiB` — well inside both caps |
| `yes ""` (1-byte lines) | the `2048`-event cap trips first; one truncation notice, then silence |
| `1 × 10 MiB` single line | forced splits of `16 KiB + 8192` each; the `2 MiB` byte cap trips first |
| secret split across two `Write` calls | one event, secret fully redacted, batch newline-closed |
