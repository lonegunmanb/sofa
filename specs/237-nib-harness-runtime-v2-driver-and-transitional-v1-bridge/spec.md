# Slice 237 — `nib/harness/runtime` v2 single-order driver and transitional v1 bridge

## Goal

Land the `nib.harness.v2` single-order turn driver in `nib/harness/runtime` while keeping every existing v1 plugin/test stub green through an isolated transitional bridge, and remove the `sofa-harness-` binary prefix hardcoding in lock and installer discovery.

## Requirements

1. `turn_driver_v2.go` connects to `nib/sdk/go` (`NIB_HARNESS_PLUGIN` v2 handshake) and `harnessv2.AgentHarnessClient`.
2. The v2 `RunTurn` stream has a dedicated `Recv` goroutine that immediately matches `FlushAck{flush_id}` and buffers all other frames into a bounded ordered channel.
3. A single dispatcher goroutine handles frames strictly in arrival order, invoking `PreToolUse` / `PostToolUse` hooks sequentially without unbounded `go func()` reordering.
4. `Flush(ctx)` sends `FlushRequest` and waits on a flush waiter map without blocking `Recv`; frames arriving between request and ack (including `PreToolUse`, `PostToolUse`, and InvokeHostTool requests) continue to be received and handled.
5. Host tool invocations execute concurrently and write `InvokeHostToolResponse` frames without blocking the dispatcher; consecutive back-to-back `InvokeHostTool` requests both receive responses.
6. A transitional `v1_bridge.go` (`TODO(slice-251): delete`) preserves the full existing v1 behavior and routing when the plugin handshake reports protocol version 1, including all existing tests and integration tests.
7. `nib/harness/runtime/types.go` adds `BuiltinToolSpec`, `ObservationChannel`, `ModelStepStarted`, `HostToolNamespace`, and `FlushFunc`.
8. `Capabilities()` exposes `BuiltinTools` from v2 and keeps v1 responses backward compatible.
9. `nib/harness/lock.go` and `nib/harness/installer/installer.go` support configurable binary prefixes, probing `nib-harness-<name>` first and falling back to `sofa-harness-<name>`.

## Out of Scope

- Removing the v1 bridge (slice 251).
- Migrating individual harness plugins (slices 245–250).
- Changing `TurnGate` domain/formal specs.

## Acceptance

- Loopback gRPC test verifies ordered `PostToolUse -> InvokeHostTool`, mid-flush `PreToolUse`/`PostToolUse` no deadlock, and concurrent host-tool responses.
- Existing `nib/harness/runtime` v1 tests pass unchanged.
- `go test -race ./nib/harness/...`, `go run ./cmd/nibboundary ./nib/...`, and the full quality gate pass.
