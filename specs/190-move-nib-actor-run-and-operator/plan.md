# Implementation Plan — Slice 190

## Technical Context

- Module: `github.com/lonegunmanb/sofa`
- Target package: `nib/actor/run`
- Transitional facade: `internal/actor/run` (real aliases + forwarding values only)
- Sofa adapter: `internal/actor/run/sofahooks` (moved from `internal/sofaorchestrator`)
- Unchanged product surfaces: `MergeActor`, `diverge`, generated `publication`, `applyeval`,
  cooperative pause semantics, `web/**`, TLA+ specs

## Constitution Check

- **I. Spec-First**: this directory contains `spec.md`, `plan.md`, `tasks.md`; tasks are ticked
  after verification.
- **II. TDD**: existing run/server/cli suites are the characterization safety net; new pure
  substrate tests are written before the final facade deletion and must fail if the generic
  orchestration is broken.
- **III. Pure Core & Boundaries**: `nib/actor/run` depends on nib substrate packages and standard
  libraries only; domain evaluation crosses an explicit consumer-side `RunHooks` interface.
- **IV. Runtime Enforcement**: epoch fencing, slot leases, branch ownership and decision gates keep
  their existing implementation and tests.
- **V. Parity**: standalone and distributed modes share the same moved code; no transport or actor
  registration string changes.
- **VI. Surgical Sizing**: one package move plus the hook completion required to make the move legal;
  no merge/publication/diverge/UI work.

## Design Decisions

1. **Complete the 189 seam before moving.** `internal/actor/run` still called `applyeval`,
   `trap/spec`, `worker/spec`, `merge/spec` and `trap/runtime` directly. Those calls are converted
   into `RunHooks` methods returning nib-local DTOs, so the package becomes genuinely domain-free.
   Behaviour is preserved by `SofaRunHooks`, which converts to/from the existing sofa types.
2. **Generic DTOs mirror only the fields the orchestrator consumes.** `WorkerConfig`,
   `MergePolicy`, `TrapConfig`, runtime-state projections and after-chain descriptors live in
   `nib/actor/run` and carry `cty.Value` / `nib/...` types.
3. **Move tests with their sources.** Package-internal `run` tests move to `nib/actor/run`; external
   `run_test` integration suites stay in `internal` and exercise the façade, which pins sofa
   behaviour against the real domain adapters.
4. **Real aliases only.** The façade uses `type X = nibactorrun.X`, constant/var re-exports and
   forwarding function values. No `type X nibactorrun.X` and no copied method bodies.
5. **`SofaRunHooks` moves under `internal/actor/run/sofahooks`** per the blueprint's instruction to
   keep sofa extensions beside the façade, avoiding the package cycle that would arise inside
   `internal/actor/run` itself.

## Files

| Operation | Path |
| --- | --- |
| Create | `nib/actor/run/*.go` (moved generic actors, hooks, DTOs, tests) |
| Create | `internal/actor/run/alias_nib.go` |
| Create | `internal/actor/run/sofahooks/*.go` |
| Modify | `internal/cli/server_cmd.go` (hook import) |
| Modify | `internal/actor/run/*_test.go` (imports + facade symbols) |

## Verification

- `go build ./...`
- `go vet ./...`
- `go test ./internal/actor/run/... ./internal/server/... ./internal/cli/... -count=1`
- `go test ./nib/actor/run/... -count=1`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
