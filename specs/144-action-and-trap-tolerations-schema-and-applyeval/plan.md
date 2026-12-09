# Implementation Plan 144 — Action & Poll-Trap `tolerations` Schema and Apply-Time Evaluation

Blueprint: `docs/stage9/144-action-and-trap-tolerations-schema-and-applyeval.md`.
Design context: `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.1–§2.2.

## 1. Approach

Slice 143 already centralised the vocabulary in `internal/spec/taints.go::EvalTolerationsValue`.
Slice 144 is a thin, mechanical extension of that single source of truth to two new block families,
plus the apply-time evaluation entry points that Slice 146 will call. No new validation logic is
introduced: static tokens and dynamic expressions both flow through the same helper as `worker`,
`serialized_worker` and `merge`.

Three invariants drive the design:

1. **Plan-time totality** — a plan must be produced even when the toleration list depends on runtime
   data. Unknown values therefore do not fail decoding; they are recorded as `tolerations_expr` only.
2. **Apply-time strictness** — `applyeval` re-evaluates with `allowUnknown = false`; anything still
   unknown or syntactically invalid fails closed instead of silently scheduling onto an arbitrary
   worker.
3. **Determinism / replay** — the normalised `tolerations` list and the verbatim expression text are
   both persisted into `.sofaplan`, so a checkpoint replay sees exactly what the original apply saw.

## 2. Data flow

```
HCL block ──decode (action/trap spec)──▶ Tolerations []string (normalised, may be empty)
                                    └──▶ TolerationsExpr string (verbatim source)
        │
        ├─ planner.export ──▶ .sofaplan node config { tolerations, tolerations_expr }
        │
        └─ applyeval.Eval{AfterAction,PollTrap}Tolerations
                 │  expr == ""  → return static tolerations
                 │  expr != ""  → eval in caller/action|trap/each ctx
                 └─▶ spec.EvalTolerationsValue(val, scope, false) → []string
```

Scope strings follow the existing convention: actions use the action flat scope
(`action.<type>.<name>`), traps use `trap.<type>.<name>` so diagnostics name the owning block.

## 3. Contracts

### 3.1 Action schema (`internal/action/spec`)

* `ActionConfig.Tolerations []string` / `TolerationsExpr string`; `Clone()` uses `slices.Clone`.
* `actionSharedAttributes` gains `"tolerations": {}` — available to `tool`, `git_push`, `github_pr`.
* Decoding happens after `timeout`/`env_refs`, inside the caller-bound child context
  (`decodeConfigBlock`-style context) so `caller.*` is bound to `CallerPlaceholder()`.
* `validateToolActionConfig` adds, **only** for `name == "tolerations"`, the suffix
  `" (move tolerations to the top level of the action block)"`.

### 3.2 Trap schema (`internal/trap/spec`)

* `TrapConfig.Tolerations []string` / `TolerationsExpr string`; `Clone()` uses `slices.Clone`.
* `"tolerations"` added to `probeAttributes`, `githubPRAttributes` and the union
  `knownTrapAttributes`.
* `validateTrapSurface` checks the human/timer rejection **first** inside the attribute loop so the
  message is not shadowed by the generic "does not accept the %s argument" branch:
  `unsupported argument "tolerations" in trap %q block: %s traps run on the control plane without scheduling onto a worker`.
* `decodeProbeTrap` / `decodeGitHubPRTrap` share one helper (declared in `schema.go`) that sets
  `Tolerations`/`TolerationsExpr`.

### 3.3 Planner export (`internal/planner/export.go`)

`encodeActionConfig` and `encodeTrapConfig` both add:

```go
"tolerations":      stringListVal(cfg.Tolerations),
"tolerations_expr": cty.StringVal(cfg.TolerationsExpr),
```

`trapConfigKeys()` in `internal/planner/trap_test.go` is extended (frozen key-set contract).

### 3.4 Applyeval (`internal/applyeval/after.go`)

```go
func EvalAfterActionTolerations(baseCtx *hcl.EvalContext, currentPlan *plan.Plan, step AfterStepSpec, caller CallerState, predecessors []AfterStepOutput) ([]string, error)
func EvalPollTrapTolerations(baseCtx *hcl.EvalContext, currentPlan *plan.Plan, step AfterStepSpec, caller CallerState, predecessors []AfterStepOutput) ([]string, error)
```

Both resolve the node via `findAfterNode`, return the static list when `tolerations_expr` is empty,
otherwise evaluate with `evalAfterExpression` in `newAfterStepContext(...)` and normalise via
`spec.EvalTolerationsValue(val, step.Address, false)`.

## 4. File-level change map

| File | Change |
|---|---|
| `internal/action/spec/schema.go` | fields, `Clone`, shared attribute, decode + normalise |
| `internal/action/spec/tool_action.go` | `tolerations` hint in input-type diagnostic |
| `internal/action/spec/schema_test.go` | static/dynamic/invalid/hint tests |
| `internal/trap/spec/schema.go` | fields, `Clone`, attribute maps, human/timer rejection, helper |
| `internal/trap/spec/probe.go` | decode tolerations |
| `internal/trap/spec/github_pr.go` | decode tolerations |
| `internal/trap/spec/schema_test.go` | probe/github_pr static+dynamic, human/timer rejection |
| `internal/planner/export.go` | export `tolerations` / `tolerations_expr` |
| `internal/planner/action_test.go` | export assertions |
| `internal/planner/trap_test.go` | key-set + export assertions |
| `internal/applyeval/after.go` | two evaluators |
| `internal/applyeval/after_test.go` | static, action-ref, caller-derived, invalid token |
| `docs/hcl-contract.md` | task-level tolerations contract |

## 5. Risks & mitigations

* **Trap rejection message shadowed** → rejection is placed before the generic known-attribute branch
  and asserted verbatim in tests.
* **Tool config regression** → the hint is appended only for the exact attribute name `tolerations`;
  existing diagnostics keep their bytes (asserted by the untouched existing tests).
* **Dynamic values rejected at plan time** → `allowUnknown = true` at decode, `false` at apply.
* **Silent partial lists** → when any element is unknown the helper reports `known = false`, so the
  decoder stores an empty static list and relies on `tolerations_expr`.

## 6. Verification

```bash
go test ./internal/action/spec/... ./internal/trap/spec/... ./internal/planner/... ./internal/applyeval/... -count=1
go vet ./...
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

Red evidence is captured before the Green implementation: the new tests fail with
`cfg.Tolerations undefined` / key-set mismatch / missing attribute errors.

## 7. Constitution compliance

* Spec-first: this directory is the active feature specification for the slice.
* TDD: tests are committed before implementation in the task order below.
* No generated files (`internal/actor/gen/**`) touched; no actor, server, CLI or web changes.
* Tier 1 only — everything here is pure decoding/export/evaluation logic.
