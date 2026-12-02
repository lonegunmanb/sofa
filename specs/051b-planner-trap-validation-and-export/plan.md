# Implementation Plan — Slice 051b

## 1. Technical approach

`051a` already delivers `internal/trap/spec` with four `golden.Block` types implementing
`TrapConfig() TrapConfig`. This slice adds only planner wiring plus the shared `after` generalization:

1. **Registration** — `RegisterBlocks()` calls `trapspec.Register()` inside the existing
   `sync.Once`, right after `actionspec.Register()`.
2. **Export** — `internal/planner/export.go` declares a local `trapPlannedBlock` interface and adds
   it to both type switches (`exportPlan`, `exportNode`) plus `encodeTrapConfig`/`encodeTrapReworks`/
   `encodeTrapOptions`.
3. **Mixed `after`** — `internal/worker/spec/schema.go` generalizes `OptionalAfterList` to the
   `action`/`trap` kind set; `internal/planner/action_after.go` indexes both roots, resolves both
   reference kinds, collects both output-read families, exempts both roots from R2 and applies R1 to
   both.
4. **Probe sandbox default** — `internal/planner/defaults.go` gains a `case "trap"` that only acts on
   `trap "probe"`, copying the tool-action pattern.
5. **Rework validation** — `internal/planner/config.go` calls `c.validateTrapReworkChains()` after
   `golden.InitConfig` plus a `RunPlan` override (trap decode happens during the golden plan walk); `internal/planner/worker_fallback.go` gains
   `validateReworkTargetAncestor` that wraps `ValidateWorkerFallbackTargets`.

No golden capability is re-implemented: registration, DAG construction, ancestry and `for_each`
instance addressing all come from golden.

## 2. Files

| File | Change |
| --- | --- |
| `internal/worker/spec/schema.go` | `AfterTrapKind`, allowed-kind set, generalized `OptionalAfterList`/`validateAfterElement` |
| `internal/worker/spec/worker_test.go` | Updated diagnostics + trap acceptance/rejection/indexed/round-trip/dynamic_worker tests |
| `internal/merge/spec/schema.go` | No production change expected (reuses `OptionalAfterList`); verified by tests |
| `internal/merge/spec/schema_test.go` | Mixed `after` acceptance + wrong-kind rejection |
| `internal/planner/config.go` | `trapspec.Register()`; `RunPlan` override running `validateTrapReworkChains()` after `golden.BaseConfig.RunPlan()` |
| `internal/planner/defaults.go` | `trap "probe"` sandbox default |
| `internal/planner/export.go` | local `trapPlannedBlock`, both switches, three encode helpers |
| `internal/planner/action_after.go` | mixed action/trap indexing, reads, ordering, R2 |
| `internal/planner/worker_fallback.go` | `validateReworkTargetAncestor` |
| `internal/planner/trap_test.go` | NEW — registration, plan/export, defaults, mixed after, rework |
| `docs/hcl-contract.md` | §7 generalized, new §8 `trap` |
| `specs/051b-planner-trap-validation-and-export/**` | NEW — this artifact set |

`internal/worker/spec/object_decode.go` is **not** expected to change: workers elements are
re-rendered to HCL and parsed through the same `OptionalAfterList`. The regression test in
`worker_test.go`/`dynamic_test.go`-style fixture proves it.

## 3. Execution order (TDD)

```
Red:
  worker/spec/worker_test.go      (mixed kinds, indexed, rejects, deferred, round-trip, dynamic_worker)
  merge/spec/schema_test.go       (mixed kinds, wrong kind)
  planner/trap_test.go            (registration/export/defaults/after/rework)
Green:
  worker/spec/schema.go
  planner/config.go, export.go, action_after.go, defaults.go, worker_fallback.go
Refactor:
  de-duplicate kind helpers in action_after.go, keep frozen names/messages
Docs:
  docs/hcl-contract.md
```

## 4. Constitution Check

| Principle | Assessment |
| --- | --- |
| **I — Spec-driven, slice-sized delivery** | PASS. 051b is the planner third of `051`; runtime (`051c`) and actors (`051d`) are explicitly out of scope. |
| **II — Golden is the engine** | PASS. Registration, `InitConfig`, DAG, `for_each` addressing and ancestry come from golden; no block/metadata logic is re-implemented. |
| **III — TDD** | PASS. Every test task precedes its implementation task; red output is recorded in `tasks.md`. |
| **IV — Two-tier testing** | PASS. Tier 1 only; no containers, network or Dapr. |
| **V — Frozen contracts** | PASS. Node shape and all diagnostics are frozen in `contracts/`. |
| **VI — Runtime safety** | PASS. `rework` routing is enforced in Go, never by prompt text. |

## 5. Risks

| Risk | Mitigation |
| --- | --- |
| Frozen action tests assert old action-only diagnostics | Wrong-kind/non-object messages keep the historical prefix; non-list text still contains `must be a list or tuple`. |
| `merge` host ancestry cannot use `ValidateWorkerFallbackTargets` | The generic `walkPositiveBlockTraversals` already visits `merge.upstream`/`sources`; the trap test asserts both ancestor and non-ancestor outcomes. |
| Trap referenced only from a static/conditional `after` | Host discovery reads decoded `After` values and falls back to `staticAfterChains`; wholly unknown chains are skipped. |
| Unknown `sandbox`/`prompt` values dropped during export | `encodeTrapConfig` passes values through and only normalizes `cty.NilVal`. |

## 6. Verification

`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, plus focused
`go test ./internal/planner/... ./internal/worker/spec/... ./internal/merge/spec/... ./internal/trap/spec/... ./internal/plan/... -count=1`.
