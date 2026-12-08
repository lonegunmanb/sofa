# Data model — Slice 128 `ProcessRegistry`

Two state layers, one persisted envelope.

```
actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain]
                           │             └─ domain.State  (rich, unbounded, persisted, cloned deep)
                           └─ the 11 finite fields the TLA+ model exhausts
```

## 1. `RegistryCtrl` (generated, finite, model-checked)

| Field | Go type | TLA+ domain | Zero value (Go / TLA+) | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| `WorkerStatus` | `map[string]string` | `[Workers -> {NONE,HEALTHY,SUSPECT,DEAD}]` | `""` / `"NONE"` | lifecycle status |
| `WorkerMaxSlots` | `map[string]int` | `[Workers -> 0..MaxWorkerMaxSlots]` | `0` / `0` | **dynamic** per-worker capacity |
| `WorkerSlots` | `map[string]int` | `[Workers -> 0..MaxWorkerSlots]` | `0` / `0` | currently leased slots |
| `ProbeNonce` | `map[string]uint64` | `[Workers -> 0..MaxProbeNonce]` | `0` / `0` | probe generation fence |
| `ClaimHeld` | `map[string]bool` | `[Claims -> BOOLEAN]` | `false` / `FALSE` | zero-safe "claim is leased" |
| `ClaimWorker` | `map[string]string` | `[Claims -> {none,w1,w2}]` | `""` / `"none"` | owning worker per claim |
| `DrainPhase` | `string` | `{IDLE,RESERVED}` | `""` / `"IDLE"` | drain fence phase |
| `DrainActive` | `bool` | `BOOLEAN` | `false` / `FALSE` | zero-safe twin of `DrainPhase` |
| `DrainHolder` | `string` | `{none,c1,c2}` | `""` / `"none"` | claim holding the reservation |
| `DrainWorker` | `string` | `{none,w1,w2}` | `""` / `"none"` | worker fenced by the reservation |
| `DrainEpoch` | `uint64` | `0..MaxDrainEpoch` | `0` / `0` | drain generation (reminder fence) |

Only `== "HEALTHY"`, `!= "DEAD"`, `!= "SUSPECT"`, `== "RESERVED"`, `ClaimHeld == true|false` and
`DrainActive == true|false` may appear in a guard: those are the comparisons where `""`/`false` behave
like the declared sentinel. `"none"`/`"NONE"` are never compared against (see `research.md` §R2).

## 2. `domain.State` (persisted, rich, never modelled)

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `Processes` | `map[string]ProcessRecord` | every worker ever registered, including `DEAD` tombstones |
| `Leases` | `map[string]SlotLease` | one lease per granted claim, keyed by lease id |
| `Pending` | `map[string]PendingClaim` | claims observed before a slot was available |
| `Drain` | `DrainReservation` | the single global fence (`Claim`, `WorkerID`, `Epoch`) |
| `DrainEpoch` | `uint64` | monotonic generation, mirrored into ctrl |
| `DeadNotices` | `[]DeadNotice` | owner-facing notices not yet acked (`dead|ownerType|ownerID|processID|leaseID`) |
| `NextLeaseSeq` | `uint64` | lease-id allocator (`lease-<claim>-<seq>`) |

`ProcessRecord` carries `Status`, `MaxConcurrency`, `Allocatable Resources`
(`MilliCPU`, `MemoryBytes`, `GPUCount`, `Devices`), `RegisteredAt`, `LastHeartbeatAt`, `Reason`,
`Architecture`, `Labels`; `Clone()` deep-copies the maps/slices. `SlotLease` carries
`LeaseID`, `ClaimKey`, `ProcessID`, `Resources`, `Devices`, `GrantedAt`. `State.Clone()` deep-copies
all four maps, the slice and every record, which is what `actorrt` deep-copy semantics require.

## 3. Verdict enums (generated) and their guards

| Action | Verdict | `BranchRequire` (pre-state) | ctrl effect |
| :--- | :--- | :--- | :--- |
| `OnRegisterProcess` | `dead_rejected` | `Status[w] == "DEAD"` | — |
| | `accepted` | `Status[w] != "HEALTHY"` | `Status=HEALTHY`, `MaxSlots=req`, `Slots=0`, `Nonce=0` |
| | `refreshed` | `Status[w] != "DEAD"` | `Status=HEALTHY`, `MaxSlots=req` |
| `OnHeartbeat` | `dead_rejected` | `Status[w] == "DEAD"` | — |
| | `unknown` | `Status[w] != HEALTHY && != SUSPECT && != DEAD` | — |
| | `accepted` | `Status[w] != "DEAD"` | `Status=HEALTHY`, `Nonce = Nonce+1` |
| `OnReportSuspect` | `ignored` | `Status[w] != "HEALTHY"` | — |
| | `marked` | `Status[w] == "HEALTHY"` | `Status=SUSPECT`, `Nonce = Nonce+1` |
| `OnClaimSlot` | `idempotent` | `ClaimHeld[c] && ClaimWorker[c] == w` | — |
| | `drain_blocked` | `DrainPhase == "RESERVED"` | — |
| | `granted` | `!DrainActive && Status[w]=="HEALTHY" && Slots[w] < MaxSlots[w] && !ClaimHeld[c]` | `ClaimHeld=true`, `ClaimWorker=w`, `Slots+1` |
| | `rejected` | `!(grant condition)` | — |
| `OnReleaseSlot` | `reservation` | `DrainActive && DrainHolder == c` | phase `IDLE`, `DrainEpoch+1` |
| | `freed` | `ClaimHeld[c]` | `ClaimHeld=false`, `ClaimWorker="none"`, `Slots-1` |
| | `already_empty` | `!ClaimHeld[c]` | — |
| `OnReportProbeResults` | `stale` | `req.Nonce != Nonce[w]` | — |
| | `noop` | `Status[w] != "SUSPECT"` | — |
| | `healed` | `req.Nonce == Nonce[w] && Status[w] == "SUSPECT"` | `Status=HEALTHY` |
| | `failed` | `req.Nonce == Nonce[w] && Status[w] != "DEAD"` | `Status=DEAD`, `Slots=0`, clear owned claims, close fenced drain |
| `OnReserveDrain` | `rejected` | `DrainActive \|\| ClaimHeld[c] \|\| Status[w] != "HEALTHY"` | — |
| | `reserved` | `!DrainActive && !ClaimHeld[c] && Status[w]=="HEALTHY"` | phase `RESERVED`, `DrainEpoch+1`, reminder |
| `OnLivenessSweep` | `skipped` | `!DrainActive \|\| DrainEpoch != req.Epoch` | — |
| | `applied` | `DrainActive && DrainEpoch == req.Epoch` | phase `IDLE`, `DrainEpoch+1` |
| `OnAckOutbox` | `delivered` / `stale` | — (domain side channel) | domain only |
| `Query_ListProcesses` | — | — | reads `WorkerIDs`, `DrainPhase`, `DrainEpoch` |
| `Query_PlacePlacement` | — | — | reads the scheduler verdict |

## 4. Invariants and liveness

| Name | Formula |
| :--- | :--- |
| `Inv_NoOversubscription` | `WorkerSlots[w] <= WorkerMaxSlots[w]` for every modelled worker |
| `Inv_DeadWorkerZeroLoad` | `WorkerStatus[w] == "DEAD" ⇒ WorkerSlots[w] == 0` |
| `Inv_ConsistentDrainState` | `(DrainPhase == "RESERVED") == DrainActive` |
| `Live_DrainEventuallyClears` | `(DrainPhase == "RESERVED") ~> (DrainPhase == "IDLE")` |

`TypeOK` is generated from the field table above and pins every variable to its finite domain;
`outbox` stays `<<>>` because this spec emits no envelopes (`MessageSet == {}`).

## 5. State-space budget

`2 workers × 2 claims × 2 messages` with the bounds in the spec keeps the exhausted graph at
**107,364 distinct states / depth 21** under the pinned `tla2tools.jar`. Raising `MaxWorkerSlots` to
`3` roughly triples the graph, so the bounds stay minimal.
