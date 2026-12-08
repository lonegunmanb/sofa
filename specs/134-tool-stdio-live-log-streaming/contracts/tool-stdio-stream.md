# Contract: Live Tool Output Stream

**Slice**: `134` · **Packages**: `internal/redact`, `internal/tool/runtime`, `internal/session`

## 1. `redact.Redactor` streaming API

```go
// MaxPatternLen is the byte length of the longest derived secret pattern (0 when empty/nil).
func (r *Redactor) MaxPatternLen() int

// Merge returns a Redactor covering the receiver's patterns plus extraSecrets. An empty
// extraSecrets returns the receiver unchanged (pointer identity preserved).
func (r *Redactor) Merge(extraSecrets []string) *Redactor

// ScrubStreamChunk splits raw at a safe boundary and redacts only the emitted part.
// remaining must be prepended to the next chunk by the caller.
func (r *Redactor) ScrubStreamChunk(raw []byte, maxHoldback int) (emitted string, remaining []byte)
```

### Guarantees

1. **No negative index**: the cut is computed over `raw`, so `len(raw) - holdback >= 0` is checked
   first.
2. **Whole redactions**: an emitted segment never contains a fragment of a `[REDACTED]` marker.
3. **No straddling leak**: any pattern longer than `holdback` is preserved in `remaining` and resolved
   on the next call.
4. **UTF-8 safety**: `emitted` is always valid UTF-8 when `raw` is, and the backtrack is bounded to 3
   bytes so a `0x80` run cannot loop.
5. **Replacer equivalence**: `Scrub(full) == Scrub(left) + Scrub(right)` whenever the fast path is
   taken; the slow path is byte-identical to `strings.Replacer`.
6. `ScrubStreamChunk` on a nil redactor, or with `maxHoldback <= 0`, emits everything and returns an
   empty remainder.

## 2. `toolruntime` stream API

```go
const (
    MaxStreamLineBytes = 16 << 10
    MaxStreamTotalBytes = 2 << 20
    MaxStreamEvents = 2048
    StreamTruncatedNotice = "[tool stdio stream truncated]\n"
)

func WithToolOutputObserver(ctx context.Context, callID string, fn func(ToolOutputChunk)) context.Context
func ToolOutputObserverFromContext(ctx context.Context) (callID string, fn func(ToolOutputChunk), ok bool)
```

### Emission contract

| Property | Guarantee |
|---|---|
| newline closure | every event produced by `Write`/`Flush`/the truncation notice ends with `\n`, **except** a forced split of a line longer than `MaxStreamLineBytes` |
| batching | all complete lines parsed from one `Write` merge into a single event when they fit in `MaxStreamLineBytes` |
| byte cap | `sum(len(Text)) <= MaxStreamTotalBytes` across stdout **and** stderr |
| event cap | `count(events) <= MaxStreamEvents` across stdout **and** stderr |
| truncation | `StreamTruncatedNotice` is emitted exactly once, after which the stream is silent |
| error surface | `Write` never returns an error and always reports `len(p)`; a logging failure must never fail a tool |
| idempotence | `Flush` on an empty buffer emits nothing |
| thread safety | one streamer is written from the engine's stdout goroutine and one from stderr, sharing only the budget, which is internally synchronized |

## 3. `session.GateController` contract

```go
func (g *GateController) EmitToolOutput(callID, toolName, text string)
```

| Step | Behaviour |
|---|---|
| 1 | nil receiver or empty `text` ⇒ no-op |
| 2 | `TouchActivity()` — advances `LastActivity()` **before** any event dispatch |
| 3 | read `onEvent` under the mutex; nil ⇒ stop after the activity advance |
| 4 | `onEvent(runtime.Event{Kind: EventToolShellOutput, ToolCallID: callID, ToolName: toolName, Text: text, TimestampUnixNano: g.now().UnixNano()})` |

`stampSessionEvent` (bound by `RunWorkPhase` / `RunQCPhase`) adds `SessionRole`, `Round`, `SessionID`
and `Model`, so the dashboard can filter the stream per role.

## 4. Scope contract

| Caller | Observer | Emits |
|---|---|---|
| `RunWorkPhase` custom / MCP tool | injected by `buildCustomAndMCPTools` | yes |
| `RunWorkPhase` terminate handler | injected by `WrapCustomTerminateHandler` | yes |
| `RunQCPhase` custom / MCP tool | injected by `buildCustomAndMCPTools` | yes |
| `action "tool"` | none | **no** (silently skipped) |
| `trap "probe"` | none | **no** (silently skipped) |

## 5. Non-changeable signatures

`ToolExecFactory`, `ContainerExecFunc`, `ExecResult`, `ContainerRunResult` and
`internal/worker/runner/types.go` are unchanged. Live writers reach the engine only through
`WithExecOutputStreams(ctx, stdout, stderr)`; `withHostDeviceEnv` is untouched, preserving host GPU
lease isolation.
