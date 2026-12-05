# Quickstart: slice 109 verification

**Feature**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

## Focused RED → GREEN

```bash
go test ./internal/actor/registry/ -run TestProcessRegistryActor_DeadWorkerOutboxSurvivesRestartAndSettlesViaAckOutbox -count=1
go test ./internal/actor/registry/ -run TestProcessRegistryActor_ProbeNoncePreventsDoubleFailureOnOverlappingOrRetriedReport -count=1
go test ./internal/actor/registry/ -run TestProcessRegistryActor_AsyncProbeDispatcherDoesNotBlockAllocateSlotAndHonorsFreshHeartbeat -count=1
```

Expected RED (before implementation): compile failure for the new exported symbols
(`registry.PendingDeadMessageID`, `registry.ProbeTargetSnapshot`, `registry.ReportProbeResultsReq`,
`registry.Options.RelayPublisher`, `registry.Options.ProbeDispatcher`,
`(*ProcessRegistryActor).ReportProbeResults`, `(*ProcessRegistryActor).AckOutbox`).

Expected GREEN:

- restart test: two `pending_dead_acks` survive reconstruction, both are re-published and acked to
  `Empty == true`;
- nonce test: second `ReminderCall` inside grace does not dispatch; duplicate `{nonce:1, healthy:false}`
  leaves `ConsecutiveFailures == 1` and status `SUSPECT`;
- async test: `ClaimSlot` completes `< 5ms` while the dispatcher is blocked, the fresh heartbeat wins,
  and the late failing report is ignored (`HEALTHY`).

## Targeted suite

```bash
go test ./internal/actor/registry/... ./internal/actor/relay/... ./internal/protocol/... -count=1
```

## Full gates

```bash
gofmt -l .            # must print nothing
go vet ./...          # clean
go test ./... -count=1
```

## Evidence to record

- RED output per focused test (compile errors naming the missing symbols).
- GREEN output per focused test.
- Targeted + full suite output.
- `git status --short` equivalent confirmation (reported, not run by this agent): only
  `internal/actor/registry/{types.go,actor.go,registry_test.go}` and
  `specs/109-registry-actor-durable-dead-outbox-and-prober/**` changed; `internal/actor/node` and
  `internal/actor/run` untouched.
