# Quickstart — Slice 128 `ProcessRegistry`

## 1. Regenerate both backends from the spec

```bash
go run ./cmd/sofa-spec-gen \
  --spec contracts/actors/registry_spec.go \
  --go-out internal/actor/process \
  --tla-out verification/tla/generated
```

Expected:

```
wrote /workspace/verification/tla/generated/ProcessRegistry.tla
wrote /workspace/verification/tla/generated/ProcessRegistry.cfg
wrote internal/actor/process/domain_iface.gen.go
wrote internal/actor/process/process_registry_actor.gen.go
ProcessRegistry: /workspace/contracts/actors/registry_spec.go OK
  (11 action(s), 11 ctrl field(s), 11 Domain method(s), 0 Effects method(s))
```

## 2. Fast gates (no container, no network)

```bash
gofmt -l internal cmd
go vet ./...
go test ./internal/actor/process/... -count=1          # domain + generated actor
go run ./cmd/hookspurity ./internal/actor/process/domain
go run ./scripts/check-go-quality.go                   # gofmt + vet + full suite
```

## 3. Check the formal model

Containerised (supported on CI):

```bash
UPDATE_LOCK=1 bash scripts/verify-tla.sh
```

Without a container runtime, run the same pinned jar directly:

```bash
bash scripts/fetch-tla2tools.sh
cd verification/tla/generated
java -cp ../../../tools/tla/tla2tools.jar tlc2.TLC -workers auto \
     -config ProcessRegistry.cfg ProcessRegistry.tla
# Model checking completed. No error has been found.
# 5113033 states generated, 107364 distinct states found, depth 21
```

Formal-tagged tests (skip gracefully when the jar or a runtime is missing):

```bash
go vet -tags formal ./internal/actor/process/
go test -tags formal ./internal/actor/process/ -run TestFormal -count=1 -v
```

## 4. Drive the actor from a test

```go
a := process.NewRegistryActor(process.GlobalActorID, process.NewConfig(...))
_, _ = a.OnRegisterProcess(ctx, process.RegisterProcessRequest{
    WorkerID: "w1", MaxConcurrency: 2, MilliCPU: 4000, MemoryBytes: 8 << 30,
})
ack, _ := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c1", WorkerID: "w1"})
place, _ := a.QueryPlacePlacement(ctx, process.PlacePlacementRequest{ClaimKey: "c2", MilliCPU: 1000})
notices, _ := a.PendingDeadNotices(ctx) // owner-facing dead notices, drained after ack
```

## 5. Debugging checklist

| Symptom | Cause | Fix |
| :--- | :--- | :--- |
| `actorrt: domain outcome violated BranchRequire contract` | a guard compares against `"none"`/`"NONE"`, which Go never produces | use `ClaimHeld`/`DrainActive` or a triple `!=` disjunction (`research.md` §R2) |
| `assertLockstep: slots drift` | the domain mutated capacity/epoch on a path the ctrl branch does not | make the domain a function of the persisted ctrl (`research.md` §R6) |
| `Temporal properties were violated` from TLC | a stuttering run satisfies the safety spec but not the `~>` claim | confirm `Spec` carries per-action `WF_vars` (`research.md` §R7) |
| `proofs.lock.json is stale` | the spec changed without a new TLC run | `UPDATE_LOCK=1 bash scripts/verify-tla.sh` |
| `hookspurity HP005` | a pointer receiver on a type with map/slice fields | switch the method to a value receiver |
| `PlacePlacement = no_capacity` | the worker registered without an allocatable vector | pass `MilliCPU`/`MemoryBytes`/`GPUCount` on register |
