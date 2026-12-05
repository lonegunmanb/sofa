# Quickstart: verifying slice 108

`cd` to the repository root (`/workspace`).

## 1. Targeted RED / GREEN loop

```bash
# The new tests only
go test ./internal/actor/node/... -count=1 -run 'TestNodeActor_(TrapAnswerNotDropped|AsyncOutboxHeadOfLine|AllFourWakePaths)'

# Every NodeActor test, including the unmodified Dapr-mode and outbox regression guards
go test ./internal/actor/node/... -count=1 -run 'TestNodeActor'
```

## 2. Neighbouring packages that must stay green

```bash
go test ./internal/protocol/... ./internal/actor/relay/... ./internal/actor/merge/... -count=1
```

## 3. Full verification gates

```bash
gofmt -l .            # must print nothing
go vet ./...
go test ./internal/actor/node/... -count=1
go test ./... -count=1
git status --porcelain
```

`git status --porcelain` must list only:

```text
 internal/actor/node/actor.go
 internal/actor/node/node_test.go
 internal/actor/node/types.go
 specs/108-node-actor-async-outbox-and-fast-intake/
```

## 4. What to look for manually

- `node_test.go` still contains the original
  `TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor` body, byte-identical.
- `grep -n "relayPublisher != nil" internal/actor/node/actor.go` shows the single async switch and no
  reference to `clientProvider` in that decision.
- `grep -n "removePendingEventAck(" internal/actor/node/actor.go` returns no callers of the
  `(epoch, status)` variant (the ID-keyed variant is the only one used).
