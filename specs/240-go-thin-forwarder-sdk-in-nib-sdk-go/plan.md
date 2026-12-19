# Slice 240 Implementation Plan — Go Thin Forwarder SDK

## Architecture

1. `manifest.go` (package `sdk`)
   - `HostToolNamespace` value type + `ResolveHostToolNamespace(raw string)`:
     trim whitespace; empty -> `DefaultHostToolNamespace` (`"nib_host"`).
   - `Name`, `Prefix` (`mcp__<ns>__`), `MCPToolName`, `IsHostTool`, `StripHostTool`.
     `StripHostTool` refuses genuine nested/double-wrapped MCP names (own prefix or
     `mcp__<server>__<tool>`) so callers cannot double-interpret an already wrapped name,
     while valid bare tool names beginning with `mcp_` (for example `mcp_status`) round-trip.
   - `CapabilitiesBuilder` embeds capability flags/provider types/protocol version locked
     to 2 at `Build()`; validates `BuiltinToolSpec` table.
2. `pipe_queue.go` (package `sdk`)
   - Generic `PipeChannel[T]` backed by a mutex + queue of entries (items or barriers) and
     a broadcast notify channel so concurrent `Push`, `Next`, `InjectBarrier`, `Close`
     are race-free. FIFO order; barriers are delivered in insertion order after all items
     pushed before them.
   - `PreFlushHook func(ctx context.Context) error`.
   - `DrainBarrier` registers `BarrierPipe` implementations, injects one barrier into
     every pipe, then waits for all barriers in registration order.
3. `forwarder.go` (package `sdk`)
   - `TurnStream` interface `{ Send(*harnessv2.PluginTurnFrame) error; Context() context.Context }`
     satisfied by `harnessv2.AgentHarness_RunTurnServer`.
   - `TurnForwarder` serializes sends under `sendMu`; terminal send error/Close closes
     `done` and unblocks all waiters.
   - Correlation maps: unique generated `hook_call_id` for PreToolUse/PostToolUse
     (preserving `tool_call_id` verbatim), FIFO waiter list per `tool_call_id` for host
     tool invocations so empty/duplicate IDs never get fabricated.
   - `HandleHostFrame` handles responses inline and enqueues `FlushRequest` to a serialized
     background flush worker (so the recv loop stays live). `HandleFlushRequest` runs
     pre-flush hooks in order, drains the barrier, then sends `FlushAck` last.
   - `RegisterPipe[T]` free generic function + `RegisterFramePipe` convenience; pump
     goroutine forwards encoded frames in FIFO order through `sendFrame`.

## Old-Path Parity Table

| Existing path / behavior | Parity in slice 240 | Test |
| --- | --- | --- |
| `nib/sdk/go/plugin.go` exports (`Handshake`, `Serve`, `ScrubPluginEnv`, `PluginName`) | Unchanged; new files add SDK primitives in same package | existing `plugin_test.go` + `go test ./...` |
| `nib/sdk/go/go.mod` dependencies | No new module requirements; zero `sofa`/`dapr` | `go list -m all` |
| `harnessv2` generated messages/proto | Not modified; forwarder uses existing types verbatim | compile + wire assertions in `forwarder_test.go` |
| `harnessv2.AgentHarness_RunTurnServer` stream signature | Preserved; `TurnStream` is a consumer-side subset interface it satisfies | `NewTurnForwarder(stream)` compile usage |
| Empty `tool_call_id` from upstream harness | Passed through as `""`; only RPC frame `hook_call_id` is generated | `TestTurnForwarder_EmptyToolCallIDPassthrough` |
| Flush contract `PreFlushHook -> PipeChannel drain -> FlushAck` | Implemented and regression-tested | `TestTurnForwarder_CausalFlushOrder` |
| Root quality gate `scripts/check-go-quality.go` | Already includes `nib/sdk/go`; must remain green | `go run ./scripts/check-go-quality.go` |

## Risks / Mitigations

- **Flush ordering race:** barrier must sit after items pushed during a slow hook. Pipes
  push barriers only after hook completion; FIFO guarantees all prior items are sent first.
- **Recv loop deadlock during flush:** `HandleHostFrame` schedules flush work on a serialized
  worker instead of blocking on `PreFlushHook`.
- **Waiter leaks/hangs:** all waits select on caller `ctx.Done()` and forwarder `done`.
- **Host-tool FIFO vs wire order:** waiter registration and `stream.Send` happen under the
  same `sendMu` critical section so per-ID response FIFO matches actual request wire order.
- **Canceled host-tool response shift:** an already-sent canceled invocation keeps a
  discard-on-response FIFO waiter until its response arrives or the forwarder terminates
  (waiters are cleared on terminal close/failure); never-sent requests register no waiter.
- **EOF/barrier race:** queue pop and closed-empty consumer-exit commitment happen under one
  mutex, so `InjectBarrier` cannot append an unconsumed barrier after EOF.
- **Legacy/namespace false rejection:** only own-prefixed or genuine `mcp__<server>__<tool>`
  suffixes are rejected by `StripHostTool`, not arbitrary `mcp_`-prefixed bare tool names.
