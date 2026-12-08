# Contract — `contracts/actors/registry_spec.go`

The single source of truth for slice 128. It is compiled (so it cannot rot) but never imported by
production code: `cmd/sofa-spec-gen` reads it with `go/packages` and emits both the state machine and
the TLA+ model.

## 1. Directive and model constants

```go
//sofa:actor name=ProcessRegistry type=ProcessRegistryActor package=process domain_type=RegistryDomain
//tla:model_set Workers = {w1, w2}
//tla:model_set Claims  = {c1, c2}
//tla:model_set Messages = {m1, m2}
//tla:bound MaxMaxConcurrency = 4
//tla:bound MaxMilliCPU = 4
//tla:bound MaxMemoryBytes = 4
//tla:bound MaxGPUCount = 1
//tla:bound MaxNonce = 3
//tla:bound MaxWorkerMaxSlots = 2
//tla:bound MaxWorkerSlots = 2
//tla:bound MaxProbeNonce = 3
//tla:bound MaxDrainEpoch = 2
```

`name` is the TLA+ module name (`ProcessRegistry.tla`); `type` is the generated Go actor. Model
constants exist **only** for TLC — no Go guard may reference them (`[SPEC007]` bans `//tla:bound`
values in guards).

## 2. Actor surface (generated RPCs)

| RPC | Request | Response | Reminder |
| :--- | :--- | :--- | :--- |
| `OnRegisterProcess` | `RegisterProcessRequest{WorkerID, MaxConcurrency, MilliCPU, MemoryBytes, GPUCount}` | `RegisterProcessAck{Accepted, Code}` | — |
| `OnHeartbeat` | `HeartbeatRequest{WorkerID}` | `HeartbeatAck{Accepted, ProbeNonce}` | — |
| `OnReportSuspect` | `ReportSuspectRequest{WorkerID, Reason}` | `ReportSuspectAck{Marked}` | — |
| `OnClaimSlot` | `ClaimSlotRequest{Claim, WorkerID}` | `ClaimSlotAck{Granted, Idempotent, Reason}` | — |
| `OnReleaseSlot` | `ReleaseSlotRequest{Claim, WorkerID}` | `ReleaseSlotAck{Released}` | — |
| `OnReportProbeResults` | `ProbeResultRequest{WorkerID, Nonce, Healthy}` | `ProbeResultAck{Accepted, Status}` | — |
| `OnReserveDrain` | `DrainRequest{Claim, WorkerID}` | `DrainAck{Reserved}` | schedules `process-liveness-probe` |
| `OnLivenessSweep` | `LivenessSweepRequest{Epoch}` | `LivenessSweepAck{Swept}` | consumes `process-liveness-probe` |
| `OnAckOutbox` | `AckOutboxRequest{MessageID}` | `AckOutboxAck{Acked}` | — |
| `Query_ListProcesses` | `ListProcessesRequest{}` | `ListProcessesResponse{WorkerIDs, DrainPhase, DrainEpoch}` | — |
| `Query_PlacePlacement` | `PlacePlacementRequest{ClaimKey, MilliCPU, MemoryBytes, RequireGPU}` | `PlacePlacementResponse{WorkerID, Placed, Reason}` | — |

Rules enforced by the validator (`[SPEC001]`–`[SPEC007]`):

- every `switch actorspec.Eval[T]` is exhaustive over `T`'s declared constants;
- every `range` over a map carries a `//tla:bound`, and a range body may only `MapSet` **the map it
  ranges over** (this is why the dead-worker claim sweep iterates `ClaimHeld` and only writes
  `ClaimHeld`);
- `s.Require` guards request shape (`WorkerID != ""`, `Claim != ""`, `MessageID != ""`);
  `s.BranchRequire` guards *domain verdicts* and must be reproducible from the pre-state ctrl;
- no `Effects` call is declared, so the module has no `SingleFlight` cut point and no probe channel
  other than the `ProbeNonce`/`WorkerMaxSlots` pair the generator discovers.

## 3. Domain interface (what `internal/actor/process/logic.go` must supply)

```go
type RegistryDomain interface {
    actorspec.Domain
    ClassifyRegister(req RegisterProcessRequest) RegisterOutcome
    ClassifyHeartbeat(workerID string) HeartbeatOutcome
    ClassifySuspect(workerID string) SuspectOutcome
    ClassifyClaim(claimKey string) ClaimOutcome
    ClassifyRelease(claimKey string) ReleaseOutcome
    ClassifyDrain(claimKey string) DrainOutcome
    ClassifyProbe(workerID string, nonce uint64) ProbeOutcome
    ClassifySweep(drainEpoch uint64) SweepOutcome
    ClassifyAck(messageID string) AckOutcome
    ListProcesses(req ListProcessesRequest) ListProcessesResponse
    PlacePlacement(req PlacePlacementRequest) PlacePlacementResponse
}
```

The nine `Classify*` methods are the mutation cut points; the two `Query_*` actions call the
`ListProcesses`/`PlacePlacement` methods directly and are the only way a domain-computed response can
reach the caller (the generator discards a mutation's domain response).

## 4. Generated artefacts

| Output | Contract |
| :--- | :--- |
| `internal/actor/process/domain_iface.gen.go` | `RegistryCtrl`, the 9 outcome enums, `RegistryDomainLogic`, `RegistryEffects`, `defaultRegistryCtrl()` |
| `internal/actor/process/process_registry_actor.gen.go` | `ProcessRegistryActor` with one method per RPC, `loadEnvelope`/`flushOutbox`/`armReminder`/`Type` |
| `verification/tla/generated/ProcessRegistry.tla` | `VARIABLES state, outbox, network, reminders, probes`, `Init`, one operator per action, `Next`, `Spec`, `TypeOK`, invariants, `Live_*` |
| `verification/tla/generated/ProcessRegistry.cfg` | `SPECIFICATION Spec`, `INVARIANTS …`, `PROPERTIES Live_DrainEventuallyClears` |

Regeneration command (the only supported way to produce them):

```bash
go run ./cmd/sofa-spec-gen \
  --spec contracts/actors/registry_spec.go \
  --go-out internal/actor/process \
  --tla-out verification/tla/generated
```

## 5. Non-negotiables

1. Never hand-edit `*.gen.go`, `*.tla` or `*.cfg`; they are overwritten and `CheckDiskDrift` rejects a
   fingerprint mismatch.
2. `contracts/actors` must not be imported by `cmd/sofa`, `internal/server` or
   `internal/actor/*` production code.
3. `internal/third_party/wontonsched` stays byte-identical.
4. Adding an action requires adding a Domain method, an exhaustive `Eval` switch, at least one
   `BranchRequire`, and regenerating both backends.
