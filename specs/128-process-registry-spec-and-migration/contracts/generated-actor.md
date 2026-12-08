# Contract — `internal/actor/process` (generated actor + adapter)

The package is `process`, the actor type is `ProcessRegistryActor`, the Dapr actor type string is
`"ProcessRegistryActor"`, and the singleton id is `"global"` (one registry for the whole control
plane).

## 1. Generated (never hand-edited)

```go
// domain_iface.gen.go
type RegistryCtrl struct { /* 11 zero-value-safe fields */ }
type RegisterOutcome string
const ( RegisterAccepted, RegisterRefreshed, RegisterDeadRejected RegisterOutcome = … )
… 8 more enums …
type RegistryDomainLogic interface {
    IsActorDomainLogic()
    ClassifyRegister(RegistryCtrl, RegistryDomain, RegisterProcessRequest) (RegistryDomain, RegisterOutcome, RegisterProcessAck, error)
    … one Classify/Query pair per action …
}
type RegistryEffects interface { /* empty for this spec */ }
func defaultRegistryCtrl() RegistryCtrl

// process_registry_actor.gen.go
type ProcessRegistryActor struct { /* rt, logic, effects */ }
func NewProcessRegistryActor(actorID string, deps …) *ProcessRegistryActor
func (a *ProcessRegistryActor) Type() string                        // "ProcessRegistryActor"
func (a *ProcessRegistryActor) OnRegisterProcess(ctx context.Context, req RegisterProcessRequest) (RegisterProcessAck, error)
… one exported method per RPC …
func (a *ProcessRegistryActor) OnActorReminder(ctx context.Context, reminder actor.Reminder) error
```

Runtime contract of every generated method:

1. `loadEnvelope` reads `actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain]`.
2. The logic is called with a deep copy of the domain and the **pre-state** ctrl.
3. `sm.SaveAtomic(nextCtrl, nextDom)` persists both halves (a failure flushes and aborts).
4. `BranchRequire` guards are evaluated against the reloaded **pre-mutation** ctrl; a failed guard
   returns `actorrt.ErrBranchContractViolation` and the transition is discarded.
5. `flushOutbox` publishes head-ordered envelopes; `armReminder`/`cancelReminder` maintain the durable
   reminder using `ctrl.DrainEpoch` as the reminder epoch.

## 2. Hand-written adapter

| Symbol | Contract |
| :--- | :--- |
| `type RegistryDomain = domain.State` | the generated code sees the pure domain type |
| `type Config = actorrt.Config[RegistryCtrl, RegistryDomain]` | one config alias for callers |
| `NewRegistryDomain() RegistryDomain` | `domain.NewState()` |
| `NewRegistryActor(actorID string, cfg Config) *ProcessRegistryActor` | convenience constructor |
| `NewRegistryLogic() / NewRegistryLogicWithClock(now func() int64) *RegistryLogic` | production adapter; the clock is injectable so tests are deterministic |
| `RegistryLogic` | implements `RegistryDomainLogic`; each `Classify*` calls the corresponding `domain.State` method and maps the domain verdict onto the generated enum; `Query_*` return the domain result verbatim |
| `(*ProcessRegistryActor) PendingDeadNotices(ctx) ([]domain.DeadNotice, error)` | boundary drain of the domain-owned owner notices (the generated outbox cannot carry a payload) |
| Actor constants | `ActorType = "ProcessRegistryActor"`, `GlobalActorID = "global"`, `LivenessReminderName = "process-liveness-probe"` |

## 3. Verdict → enum mapping (must be total)

| Domain verdict | Generated enum |
| :--- | :--- |
| `domain.RegisterAccepted/Refreshed/DeadRejected` | `RegisterAccepted/RegisterRefreshed/RegisterDeadRejected` |
| `domain.HeartbeatAccepted/Unknown/DeadRejected` | `HeartbeatAccepted/HeartbeatUnknown/HeartbeatDeadRejected` |
| `domain.SuspectMarked/Ignored` | `SuspectMarked/SuspectIgnored` |
| `domain.ClaimGranted/Idempotent/DrainBlocked/Rejected` | `ClaimGranted/ClaimIdempotent/ClaimDrainBlocked/ClaimRejected` |
| `domain.ReleaseFreed/Reservation/AlreadyEmpty` | `ReleaseFreed/ReleaseReservation/ReleaseAlreadyEmpty` |
| `domain.DrainReserved/Rejected` | `DrainReserved/DrainRejected` |
| `domain.ProbeHealed/Failed/Stale/Noop` | `ProbeHealed/ProbeFailed/ProbeStale/ProbeNoop` |
| `domain.SweepApplied/Skipped` | `SweepApplied/SweepSkipped` |
| `domain.AckDelivered/Stale` | `AckDelivered/AckStale` |

An unmapped verdict is a bug in `logic.go` and surfaces as `actorrt: domain outcome violated
BranchRequire contract` under `ACTORRT_STRICT` semantics — the firewall is not advisory.

## 4. Test contract (`actor_test.go`, `package process_test`)

| Test | Asserts |
| :--- | :--- |
| `TestActorGrantsUpToDynamicCapacity` | 3 claims on a `MaxConcurrency: 2` worker → 2 granted, 3rd `no_capacity`; after a refresh to 3 the next claim is granted |
| `TestActorNeverReRegistersDeadWorker` | probe failure retires the worker; `Register`, `Heartbeat`, `Claim` all rejected; notice pending, `OnAckOutbox` drains it |
| `TestActorDrainFenceBlocksClaimsAndSweepsByEpoch` | reservation blocks every claim, closes on release, and a stale-epoch sweep is a no-op while the current-epoch sweep applies |
| `TestActorReleaseClosesReservation` | releasing the reservation claim clears the fence and bumps `DrainEpoch` |
| `TestActorQueriesProjectRegistry` | `Query_ListProcesses`/`Query_PlacePlacement` return sorted workers, drain projection and the `wontonsched` tie-break (`w1`) |

Every test ends in `assertLockstep(t, sm)`, which reloads the persisted envelope and asserts
ctrl↔domain equality of status, max capacity, used slots, probe nonce, drain epoch and drain phase.

## 5. Formal contract (`formal_tlc_test.go`, `//go:build formal`)

| Test | Asserts |
| :--- | :--- |
| `TestFormal_ProcessRegistryModelIsGeneratedFromSpec` | regenerating from the spec reproduces `ProcessRegistry.{tla,cfg}` byte for byte |
| `TestFormal_ProcessRegistryPassesSafetyAndDrainLiveness` | the containerised `tlc2.TLC` accepts the model with exit `0` and a non-zero distinct-state count; skips when the jar or a container runtime is missing |
| `TestFormal_ProcessRegistryLedgerMatchesCommittedArtifacts` | `proofs.lock.json` still fingerprints the current model (`tlcrunner.CheckDrift`) and records a non-zero `distinct_states` |

`go test ./...` never touches the network or a container; only `-tags formal` does.
