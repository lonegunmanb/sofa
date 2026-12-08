# Spec: Slice 128 — `ProcessRegistry` spec-driven migration (M2a)

**Feature**: `specs/128-process-registry-spec-and-migration/`
**Blueprint**: `docs/stage9/128-process-registry-spec-and-migration.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` (§1.2 M2a, §3, §4, §5.2)
**Depends on**: `122` (`hookspurity`), `123` (`actorspec`/`actorrt`), `124` (`specgen` IR + validator),
`125` (`gen_go.go`), `126` (`gen_tla.go` + `tlcrunner` + `proofs.lock.json`)

## 1. Problem statement

`internal/actor/registry` is the last control-plane actor whose state machine is hand-written. Its
3,800 test lines exercise behaviour nobody can re-derive from the code, `WorkerMaxSlots` is only
implicitly dynamic, and the `DEAD` re-register rejection is a comment rather than a checked
invariant. Slice 128 is the M2a pilot that proves the model-driven pipeline of slices 124–126 can
carry a *real* multi-worker actor: the same `contracts/actors/*_spec.go` must produce the production
Go state machine **and** the TLA+ model that proves the drain fence cannot starve.

Three constraints make this migration non-trivial and shape every decision in this spec:

- **The frozen generator is the contract.** `internal/specgen` was frozen by slices 125/126. A
  migration that needs codegen features which do not exist is a bug in the migration, not a licence
  to rewrite the generator.
- **Go's zero value is not TLA+'s init value.** The generator emits `default<Ctrl>()` in Go (maps
  merely `make`d, so string values are `""`) but seeds the first *declared literal* in TLA+
  (`"none"`, `"IDLE"`, `"NONE"`). Any `BranchRequire` that compares against such a sentinel therefore
  passes in TLC and explodes at runtime.
- **`wontonsched` must not be touched.** Placement must keep using the vendored scheduler's
  `SelectCandidate`/`ScoringBinPack` semantics, so the domain wraps it instead of reimplementing it.

## 2. User stories

- **US1 — a worker's capacity is dynamic, not a constant.** As the operator of a heterogeneous
  worker pool I register a worker advertising `MaxConcurrency: 10`; the registry must grant exactly
  10 concurrent claims, and every later `RegisterProcess` for that identity re-advertises the
  capacity — a larger number immediately admits claims the previous capacity refused, a smaller
  number immediately refuses new claims while leaving already-granted leases in place. Capacity is
  registration-driven by design: `docs/stage9/128-process-registry-spec-and-migration.md` line 56
  states that `RegisterProcess` writes the real `req.MaxConcurrency` into `ctrl.WorkerMaxSlots[w]`,
  and its §3.3 action table makes `OnHeartbeat` `HeartbeatAccepted` mutate only `WorkerStatus` and
  `ProbeNonce`. A heartbeat is therefore a pure liveness signal and never a capacity channel. The
  codegen constant `MaxWorkerMaxSlots = 2` may only exist in the TLA+ model, never in production.
- **US2 — a retired process stays retired.** Once a probe failure retires a worker (`DEAD`), no
  `RegisterProcess`, `Heartbeat` or `ClaimSlot` for that identity may succeed. A retired worker must
  rotate its `process_id`; the registry never resurrects lease history.
- **US3 — a drain reservation cannot starve the pool.** Reserving a drain closes the fence for every
  new claim, and the reservation is *always eventually* closed — either by the holder releasing it or
  by the durable liveness reminder. This is the only `~>` property in the slice and it is the whole
  reason the model exists.
- **US4 — placement stays frozen.** `PlacePlacement` returns the same worker the vendored
  `wontonsched` scheduler would choose (bin-pack scoring, deterministic tie-break, unhealthy workers
  excluded) and never mutates the registry.
- **US5 — the model is a checked artefact.** `verification/tla/generated/ProcessRegistry.{tla,cfg}` is
  generated, `proofs.lock.json` fingerprints it, and `//go:build formal` runs the real containerised
  `tlc2.TLC` over it so `go test ./...` stays zero-external-dependency.

## 3. Functional requirements

- **FR-001** `contracts/actors/registry_spec.go` is the single source of truth and is never imported by
  production code.
- **FR-002** `RegistryCtrl` keeps **only** the finite projection TLA+ can exhaust: worker status, dynamic
  capacity, leased slots, probe nonce, claim ownership, drain phase/holder/worker/epoch. Rich records
  (`ProcessRecord`, `SlotLease`, `PendingClaim`, `DeadNotice`) live in `RegistryDomain`.
- **FR-003** Every transition is total: the domain returns a verdict enum and the spec maps each enum
  value onto exactly one `BranchRequire`-guarded branch (validated exhaustively by slice 124).
- **FR-004** `WorkerMaxSlots[w]` is written from `RegisterProcessRequest.MaxConcurrency` on **both**
  the first register and every refresh; no code path compares against a constant.
- **FR-005** `DEAD` is absorbing: register → `RegisterDeadRejected`, heartbeat → `HeartbeatDeadRejected`,
  claim/suspect/drain → rejected. Only the probe path may *enter* `DEAD`.
- **FR-006** `OnReportProbeResults` is nonce-fenced (`req.Nonce == ctrl.ProbeNonce[w]`); a stale report
  mutates nothing.
- **FR-007** A failed probe zeroes the worker's slots, clears every claim it owned and closes any drain
  reservation it fenced.
- **FR-008** `OnReserveDrain` opens the fence only when no drain is active, the claim is unheld and the
  worker is `HEALTHY`; it schedules the `process-liveness-probe` reminder with the new `DrainEpoch`.
- **FR-009** `OnLivenessSweep` closes the reservation only for the epoch it was reminded for
  (`ctrl.DrainEpoch == req.Epoch`); an older reminder is a no-op.
- **FR-010** `OnHeartbeat` and `OnReportSuspect` advance `ProbeNonce` so an in-flight probe result for
  the previous generation cannot flip the status.
- **FR-011** `PlacePlacement` is a `Query_` action: it delegates to the frozen `wontonsched`
  `SelectCandidate(..., ScoringBinPack)` and returns `no_healthy_worker` / `no_capacity` verdicts.
- **FR-012** Dead-owner notices are produced by the domain (`DeadNoticeID(ownerType, ownerID,
  processID, leaseID)` = `dead|…`) and drained through `PendingDeadNotices`, because the frozen
  generator cannot attach a payload to an emitted envelope.
- **FR-013** The generated `*.gen.go` and `ProcessRegistry.{tla,cfg}` are never hand-edited; the build
  regenerates them from the spec.
- **FR-014** `RegistryDomain` and `domain.State` use **value receivers only** so `hookspurity`
  (`HP001`–`HP005`) reports zero findings and `actorrt.CloneDomain` can deep-copy them.
- **FR-015** `internal/third_party/wontonsched` is untouched (byte-identical).
- **FR-016** `proofs.lock.json` records `ProcessRegistry` with the real `distinct_states` count from a
  TLC run of the pinned `tla2tools.jar`.

## 4. Non-goals

- Replacing the hand-written `internal/actor/registry` package (it is imported by 9 packages; slice
  128 adds the migrated implementation beside it so the blast radius stays empty — see
  `research.md` §1).
- `merge`/`registry` cluster composition (`129`), `SingleFlight`/`Effects` usage (this spec declares
  **zero** effects), and any MCP/IM surface.
- Changing the frozen `internal/specgen` grammar. The only generator edits are **additive**: liveness
  operator translation, `Live_*` properties in the `.cfg`, scalar map-range binding, boolean map
  domains, and per-action fairness when a liveness predicate exists.

## 5. Success criteria

- `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/process
  --tla-out verification/tla/generated` reports
  `11 action(s), 11 ctrl field(s), 11 Domain method(s), 0 Effects method(s)`.
- `go test ./internal/actor/process/... -count=1` is green, including the ctrl↔domain lockstep
  assertion on every actor test.
- `go run ./cmd/hookspurity ./internal/actor/process/domain` reports zero findings.
- `go run ./scripts/check-go-quality.go` exits `0`.
- TLC over `ProcessRegistry.cfg` reports
  `Model checking completed. No error has been found.` with every invariant and the temporal property
  holding, and the distinct-state count matches `proofs.lock.json`.
