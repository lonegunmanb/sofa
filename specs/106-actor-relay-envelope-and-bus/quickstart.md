# Quickstart: Actor Relay Envelope and Relay Bus

## Run the slice tests only

```bash
# protocol table + envelope tests
go test ./internal/protocol/... -count=1

# relay bus tests (race detector matters for coalescing and turn locks)
go test ./internal/actor/relay/... -count=1 -race
```

## Full verification

```bash
gofmt -l internal/protocol internal/actor/relay
go vet ./...
go test ./... -count=1
```

## Try the in-memory bus in a unit test

```go
invoker := relay.NewTurnLockedInvoker(&fakeInvoker{...})
bus := relay.NewInMemoryBus(invoker)
defer bus.Close()

err := bus.PublishOutbox(ctx, protocol.OutboxEnvelope{
    MessageID:       "msg-1",
    Boundary:        protocol.BoundaryNodeToRun,
    SenderActorType: "NodeActor",
    SenderActorID:   "node-1",
    TargetActorType: "RunActor",
    TargetActorID:   "run-1",
    TargetMethod:    "OnNodeEvent",
    Payload:         json.RawMessage(`{"run_id":"run-1"}`),
})
if err != nil {
    // bus closed or invalid bus configuration
}

// Deterministic drain — no sleep-polling.
if err := bus.WaitIdle(ctx); err != nil {
    // ctx cancelled while draining
}
```

## Inspect the new protocol contract

```bash
go test ./internal/protocol/... -run TestRegistryToOwner -v
```

## What this slice does not wire

`DaprRelayBus` exposes `HandleOutboxEvent` / `HandleWakeEvent` for slice `112` to register with
`common.Service.AddTopicEventHandler`. No subscription, server, CLI, or Actor file changes in
this slice.
