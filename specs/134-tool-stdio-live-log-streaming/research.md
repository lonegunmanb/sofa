# Research: Slice 134 — Tool stdio Live Redacted Log Streaming

## R1 — Why hold back on **raw** bytes, not scrubbed bytes

The obvious implementation is "scrub, then emit all but the last `maxPatternLen-1` bytes". It fails
twice:

1. **Panic**: `len(scrubbed) - holdback` goes negative whenever a redaction shortens the text below the
   holdback (a 2 KiB JWT becomes 10 bytes), and a negative slice bound panics the worker.
2. **Broken marker**: cutting a scrubbed string can split `[REDACTED]` in half, leaking
   `[REDACT`/`ED]` to the dashboard and making the log ambiguous to grep.

Holding back on the raw bytes and scrubbing each emitted segment exactly once fixes both: the emitted
text is always a whole number of redactions.

## R2 — Why 8192 bytes (`MaxStreamLineBytes / 2`)

Long secrets are real: a JWT is 800–2048 bytes, Base64/URL encoding inflates it 3–4×, and a PEM private
key is multi-line. A holdback smaller than the longest pattern makes a split match undetectable. The
window is therefore `min(MaxPatternLen()-1, 8192)` — bounded by the line cap so a pathological
`MaxPatternLen` cannot make the streamer hold back an unbounded buffer.

Note: a **derived** pattern can be *longer* than the raw secret (Base64/URL variants), so tests must
assert `MaxPatternLen() >= len(secret)`, not equality.

## R3 — Fast path vs slow path

`Scrub(full) == Scrub(left) + Scrub(right)` is an exact proof that no match straddles the cut: if a
pattern spanned it, the concatenated scrubs would differ from the whole. The fast path is one extra
`strings.Replacer` pass over the window; the slow path replays the ordered `patterns` greedily from the
cut, which is byte-identical to `strings.Replacer`'s leftmost-longest-among-alternatives behaviour
because the patterns are already sorted by descending length.

## R4 — UTF-8 backtracking must be bounded

An unbounded `for !utf8.RuneStart(b[limit]) { limit-- }` loop hangs forever on a run of `0x80`
continuation bytes (binary output, a corrupt locale stream). The fix bounds the walk to `k ∈ [1,3]` and
only applies it when the byte at the limit really is a continuation byte, then falls back to the
original cut. Binary output therefore degrades to "cut here and sanitize" instead of spinning.

## R5 — Why the trailing `\n` is mandatory

`web/src/lib/logStream.ts` treats `DELTA_KINDS` deltas as **closed lines**: it appends and renders per
line. A batch without a trailing newline glues onto the next batch and the `LogTable` shows
`foo`+`bar` as `foobar`. So:

- a complete-line batch ends with the newline that terminated its last line;
- `Flush()` appends `\n` to whatever tail remains;
- the truncation notice ends with `\n`;
- **only** a forced split of an over-long line omits `\n`, precisely because that line is not finished.

## R6 — One shared budget for stdout and stderr

Two independent budgets would double the flood allowance and let a tool interleave two streams to
evade both. A single `streamBudget` is created per call and handed to both streamers, so `2 MiB` and
`2048` events are hard totals for the call.

## R7 — Why the observer rides on `ctx`

`ToolExecFactory`, `ContainerExecFunc` and `ExecResult` are consumed by `internal/cli` and
`internal/worker/runner/types.go`, which this slice may not touch. A `context.Value` keeps every
signature intact. `action "tool"` and `trap "probe"` simply never set an observer, so they emit
nothing — exactly the required negative scope.

## R8 — `withHostDeviceEnv` must stay untouched

Host-mode GPU isolation appends `CUDA_VISIBLE_DEVICES` et al. in `withHostDeviceEnv`. If
`NewPodmanContainerExec` had been reimplemented for streaming, the new path would have to re-derive the
device env and would silently drop it when the lease changes. Routing through the existing
`ExecStream` signature — which reuses `withHostDeviceEnv` unchanged — is the only way to prove
preservation.

## R9 — Why `TouchActivity` comes first in `EmitToolOutput`

`StallWatchdog` compares `gates.LastActivity()` against real time. If the emit path took the event
mutex first, a slow `PublishEvent` subscriber could delay the activity stamp and let a healthily
logging tool be declared stalled. `TouchActivity()` is atomic and cheap, so it runs first.

`watchdog.go` additionally exempts `ActiveHostToolCalls() > 0`, which only covers host-mode tools; the
activity advance is what protects container tools. A test that fabricates a watchdog timeout would be a
false positive, so the unit test asserts the clock advance instead.

## R10 — Alternatives rejected

| Alternative | Why rejected |
|---|---|
| Emit per line | A million `PublishEvent` RPCs for a chatty tool |
| Emit per `Write` | Splits a 3 KiB `Write` into one unbounded event and can still split a secret |
| Line-buffered redaction without a holdback | A secret spanning two `Write` calls leaks in full |
| Scrub at the websocket layer | Too late: the archive JSONL and the checkpoint would already hold the plaintext |
| Enable streaming for `action "tool"` too | No session, so no `ToolCallID`/`Round`/`Model` to stamp |
