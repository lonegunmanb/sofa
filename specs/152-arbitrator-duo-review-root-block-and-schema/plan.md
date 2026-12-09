# Implementation Plan — Slice 152: `arbitrator "duo_review"` root block, registry and `.sofaplan` export

**Feature directory**: `specs/152-arbitrator-duo-review-root-block-and-schema/`
**Spec**: `spec.md`
**Blueprint**: `docs/stage10/152-arbitrator-duo-review-root-block-and-schema.md`

## 1. Architecture

```
internal/arbitrator/spec            (new leaf package)
    registry.go   Entry{Type, New}, sync.Once bootstrap, Register/Lookup/
                  IsRegisteredType/Types
    schema.go     ArbitratorBlock (golden.PlanBlock, AddressLength 3),
                  ArbitratorConfig / DuoReviewConfig / ExpertConfig,
                  Decode / ExecuteDuringPlan / Values / Value / Clone
    json_codec.go cty-preserving JSON codec for ArbitratorConfig/ExpertConfig

internal/planner                    (registration + defaults + export)
    config.go     arbitratorspec.Register(); HasRegisteredTool helper
    defaults.go   injectArbitratorModuleDefaults -> expert1/expert2 singletons
    export.go     arbitratorPlannedBlock, export switch, encodeArbitratorConfig

internal/plan                       (node-kind level plumbing)
    model.go      validNodeKinds += "arbitrator"
    display.go    stripInternalExprFields case "arbitrator"
    skills.go     normalizePlan case "arbitrator" -> expert1/expert2 skills

internal/actor/run                  (declarative-resource whitelist only)
    run_actor.go  "arbitrator" beside "action"/"trap" in 4 whitelists
    run_test.go   nonExecKinds + declarative arbitrator assertion
```

## 2. Key decisions

### 2.1 Import direction (HARD)

`internal/worker/spec` will import `internal/arbitrator/spec` in slice 153 to type
`QCConfig.ArbitratorConfig`. Therefore `internal/arbitrator/spec` **must never import**
`internal/worker/spec` (or `internal/trap/spec` for that matter). All decode helpers that the
worker/trap packages keep private are re-implemented locally inside
`internal/arbitrator/spec` (defensive, small, and cycle-free):

`fail`, `safeLabel` check, `hasDynamicBlocks` + `block.ExpandDynamicBlocks`, `optionalKnownString`,
`optionalBlockReference`, `optionalKnownStringList`, `optionalIntMap`, `ctyToWholeInt`,
`optionalBool`, `decodeRetry`, `validateToolCallQuota`, `validateNestedBlockSchema`.

Tool-id validation is expressed as a consumer-side interface declared **in**
`internal/arbitrator/spec`:

```go
type ToolRegistry interface { HasRegisteredTool(id string) bool }
```

`internal/planner.SofaConfig` already owns `LookupRegisteredTool`; a thin
`HasRegisteredTool(id) bool` method is added to satisfy the interface without importing
`internal/worker/spec`. Blocks reach it through `golden.Block.Config()` with a checked type
assertion (absent config ⇒ validation skipped, exactly like `action`/`trap` do for their
optional registries).

### 2.2 `Values()` vs `Value()`

`ArbitratorConfig.Value() cty.Value` publishes the four address attributes. The **block** only
implements `Values() map[string]cty.Value`, mirroring `trap`: implementing `Value()` on the block
would make golden treat it as a `SingleValueBlock` and flatten the `arbitrator.<type>` level of
the evaluation tree, breaking `AddressLength() == 3` and `for_each` keys.

### 2.3 Root singleton injection at the AST level

`applyModuleDefaults` runs before golden evaluates the graph. For each `arbitrator` block it
walks the nested `expert1`/`expert2` **syntax** blocks and, when `harness`/`model_provider` is
absent (not "explicitly null"), clones the corresponding write block and injects the singleton
traversal via `setSyntaxAndWriteTraversalAttr` + `addDependsOnTraversals`. This guarantees a real
DAG edge, so evaluation order never matters. Explicit `model_provider = null` is preserved
because injection keys off attribute **absence**, not value.

### 2.4 Non-executable declarative resource

`arbitrator` is a pure Policy/declaration vertex. Registering it in the four `RunActor`
whitelists (seed, reconcile, `exprBlockAddr`, `isLocalDepSucceeded`) makes references resolvable
without ever creating a node record — identical treatment to `action`/`trap`, zero state-machine
changes.

## 3. Test matrix (Red → Green → Refactor)

| layer | file | coverage |
|-------|------|----------|
| unit (schema) | `internal/arbitrator/spec/schema_test.go` | registry order/idempotency; minimal decode + defaults; every optional attribute incl. nested `retry`; E1–E10 verbatim; `sandbox`/`enabled` rejection at both levels; duplicate/missing experts; labels on experts; `Value()` shape; `Values()` nil before plan; meta attributes/blocks pass-through; tool registry + anti-self-lock; JSON round trip; `Clone()` independence |
| unit (planner) | `internal/planner/arbitrator_test.go` | node kind/address; frozen config key set; singleton harness 0/1/≥2; singleton model_provider 1 + explicit `null`; explicit harness wins; `for_each` instances; `depends_on` edges; `precondition` failure; `.sofaplan` marshal round trip; tool registry validation; external skill packaging via `SaveArchive`/`LoadArchive` |
| unit (run) | `internal/actor/run/run_test.go` | `nonExecKinds` includes `arbitrator`; run with arbitrator + `after` chain succeeds, no arbitrator node record ever appears |

## 4. Verification gates

1. `go test ./internal/arbitrator/... ./internal/planner/... ./internal/plan/... ./internal/actor/run/ -count=1`
   — red first (compile/behaviour failures), then green.
2. `gofmt -w internal/arbitrator internal/plan internal/planner internal/actor/run`
3. `go vet ./...`
4. `go test ./... -count=1`
5. `go run ./scripts/check-go-quality.go`
6. No `web/` changes ⇒ no npm gates. `.specify/memory/constitution.md` gates (Tier 1 only; no
   new external process/network dependency is introduced).

## 5. Risks and mitigations

| risk | mitigation |
|------|-----------|
| Duplicating worker decode helpers drifts from `qc` semantics | Copy semantics 1:1 (`optionalKnownString` etc.) and pin behaviour with schema tests; slice 153 reuses the same structs. |
| AST injection corrupts `sofa fmt` output (write block without matching syntax block) | Reuse `cloneWriteBlock` + `setSyntaxAndWriteTraversalAttr` exactly as `worker`/`trap` singleton injection does. |
| `arbitrator` accidentally becoming executable | RunActor whitelists keep it in `nonExecKinds`; run test asserts no node record is created. |
| Export shape diverging from slice 153 expectations | `expert1`/`expert2` are exported as flat objects so `plan/skills.go` and `qc.arbitrator_config` inlining can rewrite `{expert1,expert2}.skill_directories`. |
