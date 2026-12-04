# Implementation Plan: `ConfigActor` isolated tiered `Input Variables` store

**Feature Directory**: `specs/074-config-actor-tiered-input-vars-store/`

**Blueprint**: `docs/stage6/074-config-actor-tiered-input-vars-store.md`

## Constitution Check

| Principle | Check | Status |
|-----------|-------|--------|
| I. Spec-First Delivery | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/vars-store.md`, `quickstart.md`, `tasks.md` authored before production code | PASS |
| II. Strict TDD | `vars_actor_test.go` written first and observed failing (compile error, then behavior) before `vars_types.go` / `vars_actor.go` | PASS |
| III. Pure Core & Real-Dependency Boundaries | New logic is deterministic in-memory actor state; tests use the existing in-memory `StateManagerContext`, no daemons or network | PASS |
| IV. Runtime Enforcement | Redaction is enforced in Go (`Value` forced `nil`), never by UI convention; downgrade protection is a runtime error | PASS |
| V. Single-Node & Distributed Parity | Same RPC surface is used by standalone and Dapr modes through the shared `ConfigActor` / `ClientStub` | PASS |
| VI. Research-First | Reuses `ValidateKeyName`, `normalizeAndValidateScope`, `NormalizeNamespace`, `a.mu`, the existing state-manager helpers pattern; no `golden` capability is re-implemented | PASS |

No complexity exceptions required.

## State-Key Layout

| Key | Struct | Contents |
|-----|--------|----------|
| `config_store_v1` (unchanged) | `persistedStore` | Env/Secret `scopeBucket` per tier |
| `vars_store_v1` (new) | `persistedVarsStore` | `Global map[string]storedVar`, `Namespaces map[string]map[string]storedVar`, `Runs map[string]map[string]storedVar` |

Two independent keys, therefore two independent `load`/`save` pairs and zero collision surface.

## Locking Strategy

Reuse the existing single actor mutex `a.mu` for all four new RPCs and for the restructured
`DeleteRunScope`. `DeleteRunScope` takes the lock once and loads both stores inside the same
critical section, guaranteeing the env and vars cleanup are observed atomically by other actor
calls. No second mutex is introduced.

## Technical Approach

1. `vars_types.go` — `varsStateKey`, `ErrInvalidVarValue`, `storedVar`, `persistedVarsStore`
   (with deep `clone()` that copies `json.RawMessage` byte slices), `bucket`/`setBucket`
   helpers, and the request/response structs with the blueprint's exact JSON tags.
2. `vars_actor.go` — `loadVarsStore`/`saveVarsStore`; `UpsertVars` (validate everything, then one
   save), `DeleteVar`, `ListVars` (sorted, sensitive ⇒ `Value = nil`),
   `ResolveVarsForPlan` (overlay + sticky sensitivity + sorted `SensitiveNames`).
3. `actor.go` — `DeleteRunScope` loads both stores, deletes whichever exists, sums counts, saves
   only changed stores; `ClientStub` gains four function fields.

## Files

| File | Change |
|------|--------|
| `internal/actor/config/vars_types.go` | New types, sentinel, deep clone |
| `internal/actor/config/vars_actor.go` | New RPC implementations + store I/O |
| `internal/actor/config/vars_actor_test.go` | New RED tests (TDD first) |
| `internal/actor/config/actor.go` | `DeleteRunScope` double-store cleanup; `ClientStub` fields |

## Verification

`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`,
`go test ./internal/actor/config/... -count=1 -race`.
