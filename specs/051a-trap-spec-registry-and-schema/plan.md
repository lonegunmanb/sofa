# Implementation Plan — Slice 051a

## 1. Technical approach

Mirror `internal/action/spec` exactly for registry shape, `CustomDecode` pipeline and test harness,
but keep the trap package purely declarative: no tool registry, no planner hooks, no runtime.

Each trap block is a `golden.Block` with `AddressLength() == 3` and implements `golden.Valuable`
(`Values() map[string]cty.Value`). Golden merges `BaseValues()` (`{"id": ...}`) into the published
object, so the eval-context object is the contract object plus `id`. Golden never calls a variadic
`Value()` here because trap blocks must not implement `golden.SingleValueBlock` — doing so would key
`ctx.Variables["trap"]` by block name only and destroy `trap.<type>.<name>` addressing.

Decoding runs in `Decode(*golden.HclBlock, *hcl.EvalContext)`:

1. reset `planned`/`plannedValue`/`plannedSet`;
2. `decodeTrapBase(block, trapType, baseCtx)` — labels, registry lookup, per-type allowlists,
   `dynamic` expansion and `timeout`, returning `(TrapConfig, *golden.HclBlock, error)`;
3. `decodeHumanTrap` / `decodeTimerTrap` / `decodeProbeTrap` / `decodeGitHubPRTrap` — the
   type-specific attributes and nested blocks;
4. on success set `planned.Address = t.Address()`.

`ExecuteDuringPlan()` freezes `plannedValue = planned.Value()`; `Values()` returns
`t.plannedValue.AsValueMap()` and `nil` before `ExecuteDuringPlan` (golden aborts the plan on a
decode error, so a failed block is never published).

## 2. Files

| File | Change |
| --- | --- |
| `internal/trap/spec/registry.go` | NEW — constants, `Entry`, idempotent ordered `Register()`, `Lookup`, `Types` |
| `internal/trap/spec/schema.go` | NEW — `TrapConfig`, `ReworkConfig`, `TrapOption`, defaults, `Clone`, `Value`, `OptionIDs`, shared decode/validate helpers |
| `internal/trap/spec/human.go` | NEW — `HumanTrap` |
| `internal/trap/spec/timer.go` | NEW — `TimerTrap` |
| `internal/trap/spec/probe.go` | NEW — `ProbeTrap` |
| `internal/trap/spec/github_pr.go` | NEW — `GitHubPRTrap` |
| `internal/trap/spec/schema_test.go` | NEW — Red-phase test suite (27 test functions covering the 25 required cases plus clone and pass_on type coverage) |
| `internal/plan/model.go` | EDIT — `"trap"` in `validNodeKinds` |
| `internal/plan/display.go` | EDIT — `case "trap"` in `stripInternalExprFields` |
| `internal/plan/plan_test.go` | EDIT — trap display + kind acceptance + round-trip tests |
| `specs/051a-trap-spec-registry-and-schema/**` | NEW — this spec-first artifact set |

No existing file is deleted. `internal/plan/codec.go` is untouched: it has no node-kind allowlist
(`Kind` is an opaque string and round-trips), so no gating is invented.

## 3. Decode pipeline (shared)

```
Decode
 ├─ reset state
 ├─ decodeTrap
 │   ├─ validateTrapSurface(block)          // attribute + pre-expansion nested allowlists
 │   ├─ expandNested(block, baseCtx)        // dynamic expansion after meta filtering
 │   ├─ decodeTimeout
 │   ├─ type-specific attributes + nested blocks
 │   ├─ validatePlanEnums / option ids / rework disjointness
 │   ├─ decodeReworks
 │   └─ validateTrapName
 └─ planned.Address = t.Address()
```

`evalContextWithCaller(base)` merges `Variables`/`Functions` from the whole `Parent` chain
(root→leaf) and then sets `caller = actionspec.CallerPlaceholder()`, so `prompt`/`input`/`source`
can reference both `caller.*` and previously planned `action.*` outputs. The raw source text of each
deferred expression is stored in `PromptExpr`, `BindSHAExpr`, `ArtifactsExpr`, `InputExpr`,
`SourceExpr`, `PRNumberExpr` for runtime re-evaluation.

## 4. Constitution Check

| Principle | Assessment |
| --- | --- |
| **I — Spec-driven, slice-sized delivery** | PASS. Slice is the spec/decoding third of `051`; runtime, planner wiring and UI are explicitly deferred to `051b`–`051d`. No monolith. |
| **II — Golden is the engine, never re-implemented** | PASS. `golden.RegisterBlock`/`InitConfig`/`RunPlan` drive everything; only `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames` are consulted, never re-implemented; `for_each`, `depends_on`, `precondition`, `dynamic` are supported by delegation. |
| **III — TDD (Red → Green → Refactor)** | PASS. `schema_test.go` and `plan_test.go` additions are written and executed first; failures recorded in `tasks.md`, then production code added. |
| **IV — Two-tier testing** | PASS. Tier 1 only: pure Go unit tests, no containers, network, or Dapr. No Tier 2 adapter is introduced by this slice. |
| **V — Frozen contracts & diagnostics** | PASS. Exported names and diagnostic strings are frozen in `contracts/trap-block.md` / `contracts/trap-values.md` and asserted verbatim. |
| **VI — Runtime safety & sandboxing invariants** | PASS. No prompt-based enforcement added; no credentials, filesystem permissions or gate decisions are trusted to a model. Trap runtime logic is out of scope. |

## 5. Risks

| Risk | Mitigation |
| --- | --- |
| A trap block accidentally implements `Value()` | Tests 14/15/23 assert `trap.<type>.<name>` addressing with exact key sets; the pitfall is documented in `research.md` and in the package doc. |
| `action.*` references unavailable in `prompt` | `evalContextWithCaller` merges the whole parent chain; test 12 asserts `caller.*` + `action.*` resolve, with `depends_on` fixing DAG order. |
| `dynamic` blocks hiding illegal nested types | Nested types validated pre-expansion (meta names skipped), then expanded. |
| Expanded `option`/`rework` blocks losing their labels | Identifier argument fallback (`id` / `name`) documented in `contracts/trap-block.md` §6, `research.md` R-10 and proven by `TestTrapNestedBlockIdentifierDiagnostics`. |
| Spec/code drift | Contract docs enumerate every constant, field and message; `tasks.md` links each test to its requirement. |

## 6. Verification

`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, plus the focused
`go test ./internal/trap/spec/... ./internal/plan/... -run 'Trap|Plan|Display' -count=1 -v`.
