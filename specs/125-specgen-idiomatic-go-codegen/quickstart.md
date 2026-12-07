# Quickstart — slice 125 Go backend

## Run the suite

```bash
go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
```

The five codegen tests build a real `main` package from generated output in
`internal/specgen/testdata/_gentmpXXXX` (removed after the run) and execute one scenario per test.

## Generate an Actor from a spec

```bash
go run ./cmd/sofa-spec-gen \
  --spec internal/specgen/testdata/ticketactor \
  --go-out /tmp/ticketactor
```

Expected output:

```
wrote /tmp/ticketactor/domain_iface.gen.go
wrote /tmp/ticketactor/ticket_actor.gen.go
TicketActor: .../spec.go OK (6 action(s), 5 ctrl field(s), 1 Domain method(s), 2 Effects method(s))
```

Validate only (no files written):

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/ticketactor --check
```

A spec with `[SPEC00X]` findings exits `1` and never writes anything:

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/invalid_bound_guard --go-out /tmp/never
```

## Inspect what the backend guarantees

```bash
# header + formatting
head -1 /tmp/ticketactor/ticket_actor.gen.go

# no reflection, no actorspec leak
grep -E 'reflect|map\[string\]func|internal/actorspec|contracts/actors' /tmp/ticketactor/*.go

# deterministic bounded map iteration
grep 'actorrt.SortedKeys' /tmp/ticketactor/ticket_actor.gen.go

# chained container accumulation (never re-reads env.Control mid-stage)
grep 'nextCtrl\.' /tmp/ticketactor/ticket_actor.gen.go

# single-stack-frame SingleFlight template
grep -n 'sfRunning_\|sfWake_\|coalesced' /tmp/ticketactor/ticket_actor.gen.go
```

## Verify one behavioural claim by hand

`/tmp/ticketactor` plus a small `main` package replicates the RED→GREEN harness:

```go
actor := NewTicketActor("actor-1", actorrt.Config[TicketCtrl, TicketDomain]{
    ActorType: "TicketActor",
    Boundary:  "intake",
}, &myDomain{}, &myEffects{})
actor.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"})
```

Run `go test ./internal/specgen/ -run TestGenGo_SingleFlight -v` for the automated version: it blocks
inside `ClaimSlot("t1")`, re-enters `TryDispatch` (coalesced `Dispatched == true`), cancels `t1`, then
asserts the same stack frame claims `t2` into `InFlight`.

## Quality gates

```bash
gofmt -l ./internal/specgen ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...
go test -race ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
