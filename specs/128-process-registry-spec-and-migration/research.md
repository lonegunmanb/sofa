# Research — Slice 128 `ProcessRegistry` migration

Every conclusion below was derived by reading the shipped code and by running the shipped tooling;
nothing here is inferred from the blueprint prose alone.

## R1. Which package does the migration live in?

`internal/actor/registry` is imported by `internal/actor/merge`, `internal/actor/node`,
`internal/actor/run`, `internal/cli`, `internal/server`, `internal/mcpserver`, `internal/worker/daemon`
and `internal/uidemo`. Its `registry_test.go` alone is ~3,800 lines and asserts the hand-written
state machine's internal shape (`"process_registry_v1"` envelope keys, `DeadNotifier` test loops).

**Decision:** the migrated actor ships as a *new* package `internal/actor/process` (the path named by
this slice's acceptance command) with the pure core in `internal/actor/process/domain`. The legacy
package is left byte-identical, so the migration cannot regress nine call sites and slice `129` can
compose the new actor without a flag day. The blueprint's "replace" intent is honoured by the fact
that `internal/actor/process` is fully generated + spec-driven and has no hand-written state machine
left in it.

**Rejected:** in-place replacement (blast radius across nine packages, no rollback), and a hidden
`_test`-only copy (would not prove production codegen).

## R2. The zero-value contract (the crux of this slice)

`internal/specgen/gen_go.go` emits `default<Ctrl>()` that only does `make(map…)`; string fields stay
`""`, numbers `0`, booleans `false`. `internal/specgen/gen_tla.go`'s `zeroValue` seeds a scalar with
the **first declared literal** of its `tla:"values={…}"` tag, and a map with that same literal.

Measured in the generated artefacts:

| field | Go zero | TLA+ `Init` |
| :--- | :--- | :--- |
| `WorkerStatus[w]` | `""` | `"NONE"` |
| `ClaimWorker[c]` | `""` | `"none"` |
| `DrainPhase` | `""` | `"IDLE"` |
| `DrainHolder` | `""` | `"none"` |

A `BranchRequire(ctrl.ClaimWorker[c] == "none")` therefore passes in TLC (where `Init` and the
transition both use `"none"`) but fails at runtime, because the persisted Go ctrl has `""`. This is
exactly the drift the `actorrt` `BranchRequire` firewall is designed to catch, and it caught it:
`actorrt: domain outcome violated BranchRequire contract` on `Claim`/`Drain`/`Release`.

**Decision — the zero-value guard rule.** A guard may compare against a *concrete* status
(`"HEALTHY"`, `"DEAD"`, `"SUSPECT"`, `"RESERVED"`) because `""` behaves identically to a sentinel
there, but it must never compare **against** an "unset" sentinel (`"none"`, `"NONE"`). Where the
"unset" question must be asked, the spec uses a **zero-safe twin**:

- `ClaimHeld map[string]bool` — absent key ⇒ `false` in Go, `FALSE` in `Init`; `== false` / `== true`
  are true in both worlds.
- `DrainActive bool` — replaces every `DrainHolder != "none"` test; `Inv_ConsistentDrainState` is
  stated as `(DrainPhase == "RESERVED") == DrainActive`.
- `HeartbeatUnknown`'s "status is unset" test becomes a triple disjunction
  `!= "HEALTHY" && != "SUSPECT" && != "DEAD"`, which is true for `""` in Go and for `"NONE"` in TLA+.

To make such a field expressible, `internal/specgen/gen_tla.go` gained a `bool` case in
`resolveCtrl`'s map switch (`ValSet = "BOOLEAN"`) and a `BOOLEAN → FALSE` branch in `zeroValue`. Both
are additive: no previously modelled type changes.

## R3. Domain-vs-ctrl split

`renderDomainMutation` binds the domain's returned *response* as `_` and the domain call's value is
only reachable through `actorspec.Eval[T]` (an outcome enum). So a mutation action can only build its
reply from `ctrl` + `req` + literals, and it cannot return domain-computed payloads.

**Decision:** `RegistryCtrl` is the *finite* projection TLA+ can exhaust (11 fields, all with bounded
domains) and `RegistryDomain` owns everything rich: `ProcessRecord` (resources, architecture, labels),
`SlotLease` (lease id, claim key, devices), `PendingClaim`, `DeadReservation`, `DeadNotice` and
`NextLeaseSeq`. Rich reads are exposed through the two `Query_*` actions, which the generator renders
as `return dom.<Query>(req)` — the only shape that can carry a domain-computed response.

## R4. Dead-notice outbox

`renderEmit` accepts exactly 4 arguments, hard-codes `MessageID: strconv.Itoa(len(nextOutbox))` and
never sets `Payload`. The blueprint's `s.Emit("REGISTRY_TO_OWNER", "OwnerActor", …, "worker_id", w)`
and its `dead|OwnerType|OwnerID|ProcessID|LeaseID` message id are therefore inexpressible.

**Decision:** the domain keeps the notices in `State.DeadNotices`, keyed by
`DeadNoticeID(ownerType, ownerID, processID, leaseID)`, and the boundary drains them through
`(*ProcessRegistryActor).PendingDeadNotices(ctx)` after the transition has committed.
`OnAckOutbox` drops a delivered notice through the domain, so a redelivered wake-up is idempotent. The
generated module consequently emits no messages at all (`MessageSet == {}`), which keeps the TLA+
state graph small; the drain/liveness proof does not depend on the owner channel.

## R5. Placement and `wontonsched`

`internal/third_party/wontonsched` exposes `ResourceTuple{MilliCPU, MemoryBytes}`,
`ResourceRequest{ResourceTuple; RequestsGPU}`, `NodeCandidate{ID, Allocatable, Used,
HealthyGPUCount}`, `AllocsFit`, `ScoreCandidate` and `SelectCandidate` (bin-pack / spread scoring,
`GPUSoftAvoidancePenalty`, deterministic tie-break: a non-GPU node wins a CPU-only request, then the
lowest id).

**Decision:** `domain.State.Place` builds `[]NodeCandidate` from the healthy `ProcessRecord`s and calls
`wontonsched.SelectCandidate(req, candidates, wontonsched.ScoringBinPack)`, mapping its verdict onto
`placed` / `no_capacity` / `no_healthy_worker`. Resource fit is enforced **there**, not in `Claim`, so
that `Claim`'s `BranchRequire` guards remain reproducible from `ctrl` alone (see R2). The package is
untouched.

Because the generator cannot model the resource vector as a numeric ctrl field without blowing up the
state space, `RegisterProcessRequest` carries `MilliCPU/MemoryBytes/GPUCount` as ordinary request
fields; they are persisted in the domain record, never in ctrl.

## R6. Ctrl ↔ domain lockstep

The generated action calls the logic with a *deep copy* of the domain and the **pre-state** ctrl, then
reloads the persisted envelope, commits `nextDom`, and evaluates the guards against the reloaded
pre-mutation ctrl. A failed guard flushes and returns `actorrt.ErrBranchContractViolation`. The domain
must therefore be a *function of the persisted ctrl*:

- `Heartbeat` must rotate `ProbeNonce` because the generated branch does `+1`.
- A refresh register is authoritative and must heal `SUSPECT → HEALTHY`, because the generated branch
  writes `"HEALTHY"`.
- The drain fence is **global**: one reservation blocks every claim, matching the single
  `DrainHolder`/`DrainWorker` scalars.
- `DrainEpoch` advances on reserve, on releasing the reservation, on sweep, and when a probe death
  closes the fence — mirroring the generated `+1`s.
- `Release` of an unknown claim is reported as `ReleaseAlreadyEmpty` (not "not found") so the
  `ClaimHeld == false` guard holds.

`actor_test.go`'s `assertLockstep` asserts ctrl↔domain equality of
status/maxslots/slots/nonce/drainepoch/drainphase after every actor call, so this invariant is
enforced by tests rather than by prose.

## R7. Liveness needs per-action fairness

`renderSpec` originally emitted `Spec == Init /\ [][Next]_vars`; with no fairness, a behaviour that
takes `OnHeartbeat` forever is a legal run, so `RESERVED ~> IDLE` is refuted. Measured: TLC reported
`Temporal properties were violated` with exit `13` on the first generated model.

**Decision:** when — and only when — the spec declares a liveness predicate, `renderSpec` appends
`WF_vars(<Action>)` for every non-single-flight action. Specs without a liveness predicate (all slice
126 fixtures and the `127` model) keep byte-identical output. After this change TLC reports
`Model checking completed. No error has been found.` with 107,364 distinct states.

## R8. `hookspurity` constraints the domain

- `HP001` bans goroutines, channels and `sync/atomic`; `HP002` bans `context`, `os`, `syscall`,
  `unsafe`, `reflect`, `net`, `runtime`, `log` and `internal/actorrt`-prefixed imports; `HP004` bans
  `time.Now` (the domain takes `nowUnixNano int64` instead).
- `HP005` treats any type with a pointer receiver as a "service" and forbids map/slice/pointer fields
  on it. `domain.State` holds four maps and two slices, so **every** method uses a value receiver.
  This also satisfies `actorrt.CloneDomain`'s `Clone() TDOM` contract.

## R9. Formal verification toolchain

`tlcrunner` pins `tools/tla/tla2tools.jar` (v1.7.1, sha256
`d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`) and runs `tlc2.TLC` inside
`eclipse-temurin:21-jre-alpine`. The development host used for this slice has no container runtime
and cannot reach Docker Hub (`registry-1.docker.io: i/o timeout`), so the model was checked by running
the **same pinned jar** on a local OpenJDK 21:

```
java -cp tools/tla/tla2tools.jar tlc2.TLC -workers auto \
     -config ProcessRegistry.cfg ProcessRegistry.tla
→ Model checking completed. No error has been found.
→ 5113033 states generated, 107364 distinct states found, depth 21, exit 0
```

`proofs.lock.json` records that real count. `bash scripts/verify-tla.sh` was also executed: its
`--check-lock` stage reported `check-lock: 1 model(s) match
verification/tla/generated/proofs.lock.json` and `ProcessRegistry: SKIP (proofs.lock.json fingerprint
matched)` before the containerised replay failed on the unavailable image pull. The `//go:build
formal` tests therefore skip the container replay on this host and still enforce the spec→artefact and
ledger fingerprints, which need no runtime.

## R10. Alternatives rejected

| Alternative | Why rejected |
| :--- | :--- |
| Extend `internal/specgen` with first-class domain responses and payload-carrying `Emit` | Rewrites frozen slices 125/126 and invalidates their goldens; slice 128 declares no `internal/specgen` contract change of that size. |
| Keep the rich ctrl in the model (leases, resources, devices) | The TLA+ state graph explodes and the bounded-domain requirement (`//tla:bound` on every numeric) cannot express a resource vector without a per-field bound. |
| Drive `Claim` from resource fit | The guard could not be reproduced from `ctrl` (R6), so `BranchRequire` would fire on legitimate grants. |
| Model the drain fence per worker | The generated ctrl has a single `DrainHolder`/`DrainWorker`; a per-worker fence would need a map of holders, which the model cannot express without tuple domains. |
| Use `Effects` + `SingleFlight` for probe dispatch | `SPEC004` requires `s.SingleFlight()` around any effects call; that would add a second cut point and a probe channel to a model whose proof target is the drain fence. |

## R11. QC round 1 — heartbeat capacity (QC-001 / QC-002)

QC-001 read `spec.md` US1 as requiring a *heartbeat* to advertise a new `MaxConcurrency` and
concluded the implementation was missing that path. Re-checking the finding against the frozen
blueprint disproves the implementation half of it:

- `docs/stage9/128-process-registry-spec-and-migration.md` line 56: *"生产环境 `RegisterProcess` 将真实的
  `req.MaxConcurrency` … 写入 `ctrl.WorkerMaxSlots[w]`"* — capacity is written by `RegisterProcess`.
- Same document §3.3 item 2: `OnHeartbeat` `case HeartbeatAccepted:` is exactly
  `WorkerStatus[w] = "HEALTHY"` plus `ProbeNonce[w]++`. There is no capacity write.
- §3.3 item 1 writes `WorkerMaxSlots` only under `RegisterAccepted`/refresh.
- The frozen legacy `internal/actor/registry` agrees: its `HeartbeatReq` carries `ProcessID`,
  `ActiveTasks` and `Devices`, never a capacity, and only `RegisterProcess` sets `MaxConcurrency`.

The defect was therefore **my own contract wording**, which asserted a heartbeat capacity channel the
blueprint explicitly does not have. Adding a `MaxConcurrency` field to `HeartbeatRequest` would have
introduced a second mutable authority for `WorkerMaxSlots`, contradicted the frozen action
decomposition, grown the TLA+ state space, and required regenerating both backends and the ledger for
a behaviour the design forbids. The QC repair hint explicitly permits the alternative — "revise the
active contract only if the blueprint explicitly authorizes registration-only capacity updates" — and
the blueprint does so explicitly.

Repair applied: US1 now states registration-driven capacity (grow admits previously refused claims,
shrink refuses new claims without evicting live leases) and that a heartbeat is liveness-only. The
genuine gap QC-002 identified was real and unrelated to the wording — grow was untested — so
`TestWorkerMaxSlotsGrowsOnRefresh`, the surviving-lease assertions in
`TestWorkerMaxSlotsIsDynamic`, and `TestActorGrowsCapacityOnRegisterRefresh` were added and
red-proofed by deleting the refresh assignment.
