# Quickstart: Slice 123

## Run the focused suite

```bash
go build ./internal/actorspec/... ./internal/actorrt/...
go vet ./internal/actorspec/... ./internal/actorrt/... ./internal/daprhost/...
go test ./internal/daprhost/... ./internal/actorspec/... ./internal/actorrt/... -count=1
go test -tags with_tla ./internal/actorrt/... -count=1
```

## Exercise the runtime without Dapr

```go
h := actorrt.NewMemHarness()
rt := actorrt.NewRuntime[MyCtrl, MyDom]("actor-1", actorrt.Config[MyCtrl, MyDom]{
    ActorType:         "MyActor",
    Boundary:          protocol.BoundaryMergeToRun,
    AckReminderName:   "merge-ack-retry",
    AckRetryPeriod:    10 * time.Millisecond,
    ReminderScheduler: h.ReminderScheduler(),
    Fallback:          h.Fallback(protocol.AckAccepted),
})

env := actorrt.PersistedEnvelope[MyCtrl, MyDom]{Control: ctrl, Domain: dom}
require.NoError(t, rt.SaveAtomic(ctx, h.StateManager(), env))

next, err := actorrt.LoadEnvelope[MyCtrl, MyDom](ctx, h.StateManager())
require.NoError(t, err)
```

## Deactivate and replay

```go
fresh := h.StateManager().SimulateDeactivate()
next, err := actorrt.LoadEnvelope[MyCtrl, MyDom](ctx, fresh)  // committed state survives
```

## Trace transitions

```bash
SOFA_TLA_TRACE_FILE=/tmp/actor.ndjson go test -tags with_tla ./internal/actorrt/...
```
