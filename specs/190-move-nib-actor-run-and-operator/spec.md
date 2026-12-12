# Feature Specification — Slice 190: `nib/actor/run` extraction

## Summary

Move the already-decoupled, domain-agnostic Run orchestrator (`RunActor`) and Operator actor
(`OperatorActor`) from `internal/actor/run` into the public substrate package
`github.com/lonegunmanb/sofa/nib/actor/run`, leaving a transitional real-alias facade plus the
sofa-specific host hook implementation in `internal/`. No observable `sofa` behaviour may change.

## Goals

- `nib/actor/run` owns the generic DAG orchestration: static dependency advancement, dynamic worker
  expansion with parallelism limits, serialized `after` chains and slot management, reminder
  reconciliation, cooperative pause/resume, `WAITING_HUMAN` propagation, async `DeleteRun` and the
  operator override dispatch path.
- `nib/actor/run` imports only `nib/...`, `pkg/...`, the standard library and third-party modules.
  It has zero imports of `sofa/internal/...`, `sofa/cmd/...` or `sofa/tools/...`, including tests.
- All sofa-only dependencies (HCL evaluation through `internal/applyeval`, trap semantics, worker
  configuration materialization, merge policy, publication controller and Git branch cleanup) enter
  through the `RunHooks` seam implemented by `SofaRunHooks` in `internal/`.
- `internal/actor/run` exposes real Go type aliases (`type X = nibactorrun.X`) and forwarding
  values, never defined types or wrappers with copied semantics.

## Non-Goals

- No change to Dapr actor type names or persisted state keys.
- `MergeActor`, `diverge`, `publication` state machine, `applyeval` HCL evaluation and `web/**` stay
  where they are.
- No behaviour change to CLI, REST/WS JSON, `.sofaplan`, MCP, Web UI or TLA+ contracts.

## User Stories

### US1 — Generic RunActor lives in the substrate

As a downstream consumer (e.g. `r42`), I can import `nib/actor/run`, implement `RunHooks` for my
domain and run a multi-node DAG without importing any `sofa/internal` package.

Acceptance:
- `go list -deps ./nib/actor/run` contains no `github.com/lonegunmanb/sofa/internal|cmd|tools`.
- A pure `nib/actor/run` test advances a static two-worker DAG, expands a dynamic worker list under a
  parallelism cap and executes an ordered `after` chain using only a minimal `RunHooks` stub.

### US2 — Sofa behaviour is unchanged

As a sofa operator, every existing run behaviour (merge, serialized workers, pause/resume, human
cards, async delete) remains identical.

Acceptance:
- `internal/actor/run`, `internal/server` and `internal/cli` suites pass unchanged through the
  facade.
- The only production wiring change is the hook injection site; actor names and state keys are
  identical.

### US3 — Clean quality gate

Acceptance:
- `go run ./scripts/check-go-quality.go` exits 0, including `nibboundary ./nib/...`.

## Requirements

- FR-001: `nib/actor/run` defines `RunActor`, `OperatorActor`, their DTOs, status constants and
  `RunHooks`/`NoopRunHooks`.
- FR-002: every domain-specific evaluation is expressed as an opaque `RunHooks` method with
  nib-local request/result DTOs.
- FR-003: `SofaRunHooks` implements the full hook set by delegating to the existing sofa packages
  with byte-identical outputs.
- FR-004: `internal/actor/run` keeps only real aliases, forwarding values and the sofa hook wiring.
- FR-005: new pure substrate tests cover static DAG advancement, dynamic expansion limits,
  cooperative pause/resume and `WAITING_HUMAN` propagation/cancellation cleanup.

## Success Criteria

- `go build ./...`, `go vet ./...`, `go test ./... -count=1` green.
- `go run ./cmd/nibboundary ./nib/...` reports zero warnings.
- No JSON tag, actor type string or state key changed.
