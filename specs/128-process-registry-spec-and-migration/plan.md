# Plan: Slice 128 — `ProcessRegistry` spec-driven migration (M2a)

**Feature**: `specs/128-process-registry-spec-and-migration/`
**Blueprint**: `docs/stage9/128-process-registry-spec-and-migration.md`
**Research**: `research.md` (R1 package path, R2 zero-value guards, R3 ctrl/domain split, R7 fairness)

## 1. Execution order (strict Red → Green → Refactor)

| Step | Work | Verification |
| :--- | :--- | :--- |
| 1 | Quantify the frozen generator's grammar by generating the `tlaactor` fixture and reading `renderEmit`/`renderDomainMutation` | `go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/tlaactor --go-out /tmp/g --tla-out /tmp/t` |
| 2 | **Red (domain)**: author `internal/actor/process/domain/state_test.go` (12 tests, US1–US4) before any non-test file | `go test ./internal/actor/process/domain` → `no non-test Go files` |
| 3 | **Green (domain)**: `state.go` + `scheduler.go`, value receivers only, `wontonsched` wrapped not copied | `go test ./internal/actor/process/domain -count=1` |
| 4 | Purity gate: `hookspurity` over the new domain package | `go run ./cmd/hookspurity ./internal/actor/process/domain` |
| 5 | Author `contracts/actors/registry_spec.go` (11 ctrl fields, 11 actions, 3 invariants, 1 liveness) | `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check` |
| 6 | Generate Go + TLA+: `domain_iface.gen.go`, `process_registry_actor.gen.go`, `ProcessRegistry.{tla,cfg}` | generator prints `11 action(s), 11 ctrl field(s), 11 Domain method(s), 0 Effects method(s)` |
| 7 | **Red (actor)**: author `internal/actor/process/actor_test.go` (6 tests + `assertLockstep`) against the generated API | first failure `actorrt: domain outcome violated BranchRequire contract` |
| 8 | **Green (actor)**: `domain.go` aliases, `types.go` DTOs, `logic.go` verdict mapping, `notices.go` boundary | `go test ./internal/actor/process/... -count=1` |
| 9 | Fix the zero-value guard violations found in step 7 (R2): `ClaimHeld`, `DrainActive`, triple-`!=` unknown-status guard, `Inv_ConsistentDrainState` as a boolean identity | regenerate + re-run step 7 |
| 10 | Add liveness support to the TLA+ backend: `Always`/`Eventually`/`LeadsTo` markers, temporal translation, `Live_*` in `PROPERTIES`, per-action `WF_vars` when a liveness predicate exists (R7) | `go test ./internal/specgen -count=1` (no fixture change) |
| 11 | Run the real `tlc2.TLC` over the generated model and fix every modelling error | `java -cp tools/tla/tla2tools.jar tlc2.TLC -config ProcessRegistry.cfg ProcessRegistry.tla` → exit `0`, non-zero distinct states |
| 12 | Stamp `verification/tla/generated/proofs.lock.json` with the measured distinct-state count | `tlcrunner.CheckDrift` + `scripts/verify-tla.sh --check-lock` |
| 13 | **Red/Green (formal)**: `internal/actor/process/formal_tlc_test.go` behind `//go:build formal` — spec→artefact drift, ledger drift, containerised TLC replay | `go vet -tags formal ./internal/actor/process/` |
| 14 | Full quality gate | `go run ./scripts/check-go-quality.go` |

## 2. File-level design

### 2.1 `contracts/actors/registry_spec.go` (source of truth)

```
//sofa:actor name=ProcessRegistry type=ProcessRegistryActor package=process domain_type=RegistryDomain
//tla:model_set Workers = {w1, w2} / Claims = {c1, c2} / Messages = {m1, m2}
//tla:bound MaxMaxConcurrency MaxMilliCPU MaxMemoryBytes MaxGPUCount
//tla:bound MaxNonce MaxWorkerMaxSlots MaxWorkerSlots MaxProbeNonce MaxDrainEpoch
```

- 22 request/response DTOs (the generator does not synthesise them).
- 9 verdict enums (`RegisterOutcome`, `HeartbeatOutcome`, `SuspectOutcome`, `ClaimOutcome`,
  `DrainOutcome`, `ReleaseOutcome`, `ProbeOutcome`, `SweepOutcome`, `AckOutcome`) — every value must be
  handled by an `actorspec.Eval` switch or `[SPEC006]` fails.
- `RegistryCtrl` = 11 zero-value-safe finite fields (R2).
- 11 actions: 9 `On*` mutations + 2 `Query_*` reads; `OnLivenessSweep` carries
  `reminder=process-liveness-probe`.
- 3 invariants (`Inv_NoOversubscription`, `Inv_DeadWorkerZeroLoad`, `Inv_ConsistentDrainState`) and
  `Live_DrainEventuallyClears` (`LeadsTo`).

### 2.2 `internal/actor/process/domain` (pure core)

```
state.go
  Status{NONE,HEALTHY,SUSPECT,DEAD} · Resources{Tuple,Add} · ProcessRecord{Clone}
  SlotLease · PendingClaim · DrainReservation · DeadNotice · DeadNoticeID
  State{Processes,Leases,Pending,Drain,DrainEpoch,DeadNotices,NextLeaseSeq}
  NewState · Clone · ProcessIDs(sorted) · LeasesOf · Used · SlotCount · nextLeaseID · dropLeases
scheduler.go
  Register · Heartbeat · Suspect · Claim · Release · ReserveDrain · Probe
  SweepDrain · AckNotice · PendingNotices · ListProcesses · Place · SortedLeaseIDs
```

All methods are value receivers returning `(State, verdict)`; the verdict is a bare `string` alias so
the production adapter (`logic.go`) maps it onto the generated enum. `Place` is the only consumer of
`wontonsched`.

### 2.3 `internal/actor/process` (generated + thin adapter)

| File | Kind | Role |
| :--- | :--- | :--- |
| `domain_iface.gen.go` | generated | `RegistryCtrl`, the 9 outcome enums, `RegistryDomainLogic`, `RegistryEffects` |
| `process_registry_actor.gen.go` | generated | `ProcessRegistryActor` state machine, `loadEnvelope`/`flushOutbox`/`armReminder` |
| `domain.go` | hand | `RegistryDomain = domain.State`, `Config` alias, actor/reminder constants |
| `types.go` | hand | the 22 DTOs the generator does not emit for this package |
| `logic.go` | hand | `RegistryLogic` implements `RegistryDomainLogic`: domain verdict → generated enum |
| `notices.go` | hand | `NewRegistryActor`, `PendingDeadNotices` boundary drain (R4) |
| `actor_test.go` | hand | 5 behaviour tests + `assertLockstep` (R6) |
| `formal_tlc_test.go` | hand (`//go:build formal`) | spec→artefact drift, ledger drift, containerised TLC replay |

### 2.4 `internal/specgen` additive changes

| File | Change |
| :--- | :--- |
| `internal/actorspec/markers.go` | `Always`, `Eventually`, `LeadsTo` predicate constructors |
| `internal/specgen/gen_tla.go` | temporal operator translation (`[]`, `<>`, `~>`), user liveness predicates rendered + appended to `PROPERTIES`, scalar map-range value binding, `bool` map domains + `BOOLEAN` zero value, per-action `WF_vars` when `ir.Liveness` is non-empty |

No existing fixture's generated output changes, which is why the slice 125/126 goldens stay green.

### 2.5 Verification artefacts

| Path | Role |
| :--- | :--- |
| `verification/tla/generated/ProcessRegistry.tla` | generated model (380 lines) |
| `verification/tla/generated/ProcessRegistry.cfg` | `INVARIANTS` + `PROPERTIES Live_DrainEventuallyClears` |
| `verification/tla/generated/proofs.lock.json` | fingerprint + `distinct_states: 107364` |

## 3. Risks and mitigations

| Risk | Mitigation |
| :--- | :--- |
| A guard that TLC accepts but Go rejects (R2) | `assertLockstep` + the `actorrt` `BranchRequire` firewall turn it into a red test; the zero-value guard rule is documented in `research.md` §R2 |
| Liveness trivially refuted by a stuttering run (R7) | per-action `WF_vars` emitted only for specs that declare a liveness predicate; TLC replays the exact property |
| Domain/ctrl drift on a path no test covers | every actor test ends in `assertLockstep`; `Formal` drift tests pin spec→artefact→ledger |
| Regenerating over a hand-edited `.gen.go` | `scripts/verify-tla.sh --check-lock` runs `tlcrunner.CheckDiskDrift`, which hashes the Go generated files too |
| No container runtime on the dev host (R9) | the pinned jar is executed directly; the `formal` tag skips only the container replay, never the fingerprints |
