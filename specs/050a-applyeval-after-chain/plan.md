# Implementation Plan — Slice 050a: `internal/applyeval` `after`-chain evaluator

**Slice**: `050a-applyeval-after-chain`
**Spec**: `specs/050a-applyeval-after-chain/spec.md`
**Scope**: pure core only — no Actor, daemon, server, or planner wiring.

## 1. Technical approach

`internal/applyeval/after.go` adds two pure functions and a small set of value builders:

1. `EvalAfterChain(ctx, host)` resolves the ordered chain by preferring an optional raw
   `AfterExpr` and otherwise reading the decoded value already stored in the plan:
   `worker`/`merge` `config.after`, or a `dynamic_worker` workers element's `after`
   located with `dynamicWorkerElementByName`. It normalizes the value (unmark, known
   check, tuple/list check, empty check) and iterates with `AsValueSlice()` preserving
   order/index. Each element must carry a known `kind == "action"` and a valid
   `action.<type>.<name>([key])` address parsed with `parseNodeAddress`.
2. `CallerValue` / `WorkerCaller` / `DynamicWorkerCaller` / `MergeCaller` render the real
   host state as the anonymous `caller` object (no dependency on
   `actionspec.CallerPlaceholder().Type()`).
3. `EvalAfterStepConfig(ctx, planned, step, caller, predecessors)` looks up the exact plan
   action node, parses its `config_expr` body wrapped as `"{\n" + body + "\n}"`, patches
   a *copy* of the `action` root with the host's `0..step.Index-1` outputs, and evaluates
   the body in `ctx.NewChild()` with only `caller` and `action` overridden.

No `golden` capability is re-implemented: this slice only evaluates `cty`/`hcl`
expressions over an already-planned `plan.Plan`, reusing the plan's decoded `after`.

## 2. Why `internal/applyeval`

`applyeval` is a pure domain package: no `os/exec`, no container CLI, no Dapr transport.
The chain resolver and step-config evaluator are deterministic functions over an
immutable `plan.Plan` and an `hcl.EvalContext`, so they belong beside the existing
`BuildEvalContext`/`EvalReadyWorker` machinery. Keeping them here lets `050b` (Actor) and
`050c` (API/UI) consume them without importing runtime infrastructure.

## 3. Dependencies

- stdlib (`fmt`, `strings`).
- `github.com/hashicorp/hcl/v2` and `hcl/v2/hclsyntax`.
- `github.com/zclconf/go-cty/cty`.
- Test-only: `github.com/stretchr/testify`.
- Existing package helpers (no new third-party module; `go.mod`/`go.sum` untouched).

## 4. Reuse map

| Need | Existing helper |
|------|-----------------|
| Parse `action.<type>.<name>[key]` | `parseNodeAddress` |
| Read decoded worker/merge `after` | `hasAttr`, `readStringAttr`, `readBoolAttr` |
| Locate a `dynamic_worker` workers element | `dynamicWorkerElementByName` |
| Host/worker node name from address | `nodeSimpleName` |
| Build `caller.artifact` object | `buildWorkerArtifactsObject` |
| Patch the action tree | `insertBlockValue`, `mergeKindValues` |
| Runtime result shapes | `WorkerRuntimeResult`, `MergeRuntimeResult`, `ArtifactRuntimeState` |
| HCL diagnostics style | `internal/applyeval/eval.go` child-context style |

## 5. Key design decisions

- **`AfterExpr` override**: the plan only stores the decoded `after`; a conditional cannot
  be re-decided from the plan alone. `AfterHost.AfterExpr` is an optional raw expression
  that wins when non-blank. Trade-off: callers that want conditional re-evaluation must
  supply the raw source; otherwise the stored value is used. `EvalAfterChain` stays
  plan-agnostic.
- **Object *or* map elements**: a conditional mixing different action object types is
  unified by HCL to `map(string)`. Element `kind`/`address` are read from either shape;
  only `action` no-ops to an object's `GetAttr`. Known string attributes survive.
- **Per-host isolation**: the parent `ctx.Variables["action"]` is only read. A fresh
  direct/indexed split plus `insertBlockValue` build the patched root; `ctx.NewChild()`
  overrides only `caller` and `action`, so `var`/`local`/`source`/`each` and functions
  still resolve through the parent chain.
- **Forward-output guard**: predecessors with `Index < 0` or `Index >= step.Index` are
  rejected, preventing a step from reading its own or a future step's output.

## 6. Test strategy

**Tier 1 only.** There are no external processes, network or filesystem side effects
beyond `t.TempDir()`, so the package's fast unit suite fully covers the slice. The test
file is `package applyeval_test` and reuses `nodeByAddress`; new helpers are prefixed
`after*` to avoid clashes with `eval_test.go`.

Coverage:
- conditional expansion (true/false), order preserved;
- stored worker/merge/dynamic_worker instance resolution; absent/empty;
- malformed/unknown value errors (verbatim diagnostics);
- `CallerValue` seven attributes, null result, empty artifact;
- caller builders and dynamic instance naming/URL fallback;
- caller config injection incl. `caller.artifact`;
- predecessor output injection;
- concurrent-instance isolation + parent immutability;
- forward predecessor, missing node, non-action node, no/blank config, unsupported kind,
  nil context/plan.

## 7. Sequencing

1. RED: write `after_test.go`; observe compile failure (`undefined: applyeval.*`).
2. GREEN: implement `after.go` value types, `EvalAfterChain`, callers, step config.
3. REFACTOR: extract `afterChainScope`, `resolveAfterValue`, `normalizeAfterChain`,
   `normalizeAfterElement`, `afterStringElementAttr`, `patchActionTree`, `splitActionTree`
   while keeping tests green.
4. Gates: `gofmt`, `go build`, `go vet`, targeted tests, full Tier 1 suite.

## 8. Constitution check

- **I Spec-First**: this slice ships `spec.md`/`plan.md`/`data-model.md`/`contracts/`/
  `tasks.md` with the code.
- **II TDD**: tests were written and observed failing before `after.go` existed.
- **III Pure core**: no external process/transport coupling.
- **IV Runtime enforcement**: forward-output guard + parent-context immutability are
  enforced in code, not prompts.
- **VI Surgical sizing**: exactly one package, two production/test files; no planner or
  actor changes; no `golden` re-implementation.

## 9. Risks

- **Unknown `after` at apply time**: a deferred conditional that is still unknown is
  rejected with "must be wholly known during apply"; `050b` must supply `AfterExpr` for
  conditional re-evaluation.
- **Forward-predecessor leakage**: mitigated by the index guard and an explicit test.
- **Parent-context mutation**: mitigated by rebuilding maps and a test asserting
  `ctx.Variables["action"]` is unchanged.
- **HCL conditional type collapse to `map(string)`**: mitigated by reading element
  attributes from objects and maps alike.
