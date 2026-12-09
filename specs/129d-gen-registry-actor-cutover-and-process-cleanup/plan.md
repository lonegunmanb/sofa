# Plan: Slice 129d — `ProcessRegistryActor` production cutover

**Spec**: [`spec.md`](./spec.md) · **Tasks**: [`tasks.md`](./tasks.md) · **Blueprint**: `docs/stage9/129d-*.md`

## 1. Architecture

```
contracts/actors/registry_spec.go          <- single source of truth (never imported by production)
        |                                   //sofa:rpc binds real Dapr methods + *regtypes.* DTOs
        +--> sofa-spec-gen --go-out ---> internal/actor/gen/registry/
        |      domain_iface.gen.go   (RegistryCtrl, outcome enums, RegistryDomainLogic)
        |      process_registry_actor.gen.go (ProcessRegistryActor state machine)
        +--> sofa-spec-gen --tla-out --> verification/tla/generated/ProcessRegistry.{tla,cfg}

internal/actor/gen/registry/                <- production package (package registry)
  types.go            Config alias, ActorType/GlobalActorID/reminder constants, LivenessSweep wire types
  logic.go            registryLogic: implements the generated RegistryDomainLogic
  effects.go          transient probe hand-off / dead-notifier adapters
  actor.go            Options, NewProcessRegistryActor, SetStateManager, ReminderCall, TransformOutgoing
  domain/state.go     rich persisted domain (ProcessRecord, SlotLease, pending queue) + Clone()
  domain/scheduler.go pure placement engine ported from legacy scheduler.go
  domain/logic.go     rich decisions returning the real production response DTOs

internal/actor/registry/                    <- FROZEN shared DTO anchor (types.go + its own tests)
internal/actor/process/                     <- DELETED
```

The generated actor owns locking, envelope persistence, outbox ordering, reminder dispatch and the
single-flight cut points. The hand-written `domain/` owns every non-trivial decision, and stays pure:
no clock, no I/O, no Dapr, no `os/exec`.

## 2. Control projection vs. rich domain

The TLA+ model can only exhaust a finite control projection, so `RegistryCtrl` keeps 12 finite fields
(worker status/capacity/slots/probe nonce, ready & suspect sets, claim held/owner, drain phase/active/
holder/epoch). The rich state — full `ProcessRecord`s, device ledgers, pending claim queue entries,
affinity data, retention timestamps — lives in the persisted domain and is never modelled.

Consequence recorded deliberately: production `ClaimSlot` / `ReportProbeResults` requests do not carry
the chosen worker, so `ClaimWorker` is a *projection* of an attribution decision, not a source of
truth. Every control mutation is therefore total and unconditional, so a projection that disagrees
with the domain can never abort a production turn. The same reasoning removes the per-worker slot
decrement on `ReleaseSlot` and makes `RegisterRefreshed` update capacity only when the worker holds no
more leases than the new capacity.

## 3. TDD sequence

1. **Spec/compiler layer** — red test for cross-package request structs in the TLA+ backend
   (`internal/specgen/gen_tla_qualified_req_test.go` + `testdata/qualifiedreq/`), then implement
   `collectQualifiedStructs`; second red for import-alias preservation in generated Go, then implement
   `importAlias` in the parser so `regtypes.` survives into the generated file.
2. **Generation** — `--go-out` produces the actor; `--tla-out` produces the model; TLC must be green
   before any hand-written file is added.
3. **Domain** — port `scheduler_test.go` expectations first, then the pure engine; then
   `registry_test.go` behaviour, then the `registryLogic` adapter.
4. **Hosts** — switch each of the six hosts one at a time, compiling after each change.
5. **Formal ledger** — regenerate committed `.tla`/`.cfg` and re-stamp `proofs.lock.json` from a real
   TLC run.
6. **Quality gate** — `gofmt`, `go vet ./...`, `hookspurity`, `-race` on the touched packages,
   `go test ./...`, `check-go-quality.go`.

## 4. Risks and mitigations

| Risk | Mitigation |
| --- | --- |
| Behaviour drift from the 1,359-line hand-written actor | Port legacy regressions to `gen/registry` tests before rewriting; keep exact error sentinels and DTO fields |
| TLA+ model blows up with rich DTOs | Only finite control fields are modelled; domain returns a total outcome enum per action |
| Model too weak (wake bits consumed once) | `SingleFlight` cut points are per-turn; the model deliberately bounds turns, documented in `summary.md` |
| Host cutover breaks in-memory integration tests | `Fallback.DeliverOutbox` delivers `OnWorkerDead` without a `RelayBus` |
| Generated files hand-edited | `--check` drift gate in the acceptance command list |

## 5. Rollout

Single atomic slice: generation, domain, actor, host wiring, CI path update and formal artifacts land
together, gated by `go test ./...` plus the formal workflow. Track E (`145`) evolves
`registry_spec.go` + `gen/registry` incrementally afterwards.