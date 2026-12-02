# Implementation Plan — Slice 051c: trap values + trap-aware `after`

**Slice**: `051c-applyeval-trap-context-and-after`
**Spec**: `specs/051c-applyeval-trap-context-and-after/spec.md`
**Scope**: pure core only — `internal/applyeval/{context.go,after.go,after_test.go}` plus
Spec-First artifacts. No Actor, daemon, server, planner or trap/spec changes.

## 1. Technical approach

### `context.go`

1. Add `case "trap": val = buildTrapValue(node); completed = true` to the
   `BuildEvalContext` switch (mirrors `case "action"`).
2. Add `"trap"` to the kind-publish loop so a plan without traps publishes
   `cty.EmptyObjectVal`.
3. Implement `buildTrapValue(node plan.NodeSpec) cty.Value`, mirroring
   `trapspec.TrapConfig.Value()` exactly:
   - `address` = `Config["address"]` else `node.Address`;
   - `type` = `Config["type"]` else parsed type label;
   - `name` = `nodeSimpleName(node, Config["name"])`;
   - `human`: `outcome`, `feedback` unknown strings;
   - `timer`: `completed_at` unknown string;
   - `probe`: `outcome`, `summary` unknown strings; `payload` `cty.DynamicVal`;
   - `github_pr`: `pr_number` = planned number when present/non-null (known or unknown),
     else `cty.UnknownVal(cty.Number)`, plus `outcome`, `state`, `merge_commit_sha`, `url`,
     `branch`, `commit_sha` unknown strings.
   - never emits `id` or any `*_expr`/plan-only key.
4. Do not touch `buildActionValue`, `insertBlockValue`, or `mergeKindValues` semantics.

### `after.go`

1. Add `AfterKindTrap = "trap"` and `isAfterStepKind`.
2. `normalizeAfterElement` accepts `action|trap`, requires `addr.kind == kind` and a
   non-empty type label; update diagnostics.
3. Generalize `findActionNode` → `findAfterNode(planned, step)` requiring
   `node.Kind == step.Kind`; article-correct "is not an action block"/"is not a trap block".
4. Generalize `splitActionTree` → `splitAfterTree(raw, kind)`.
5. Replace `patchActionTree` with:
   - `validateAfterPredecessors(step, predecessors)` — index guard + address/kind match,
     called once per step from `newAfterStepContext`;
   - `patchAfterRoot(raw, kind, predecessors)` — pure value builder: split, insert
     matching-kind predecessors, merge (returns `cty.EmptyObjectVal` when empty).
   - `blockArticle(kind)` renders the article-correct block noun for diagnostics.
6. Add `newAfterStepContext(ctx, step, caller, predecessors)` — validates once, patches
   **both** roots, returns `ctx.NewChild()` overriding only `caller`, `action`, `trap`.
7. Keep `EvalAfterStepConfig` signature; dispatch:
   - `action` → `evalActionStep` (byte-for-byte existing behaviour, but using the shared
     child context so it can also read `trap.*`);
   - `trap` → `evalTrapStep` (metadata + human `prompt`/`bind_sha`/`artifacts`);
   - otherwise → existing `kind %q is not supported`.
8. `evalTrapStep` helpers `evalHumanTrapPrompt`, `evalHumanTrapBindSHA`,
   `evalHumanTrapArtifacts`, `artifactsObject`, and the shared `evalAfterExpression`, using
   `hclsyntax.ParseExpression` + `expr.Value(child)` with `hcl.Pos{Line:1,Column:1}` and
   `UnmarkDeep`. `readNumberAttrOrUnknown` in `context.go` backs `github_pr.pr_number`.

No `golden` capability is re-implemented.

## 2. Why `internal/applyeval`

It is a pure domain package: no `os/exec`, container CLI, or Dapr transport. Trap value
publication and after-step evaluation are deterministic functions over an immutable
`plan.Plan` and an `hcl.EvalContext`.

## 3. Dependencies

- stdlib (`fmt`, `strings`).
- `github.com/hashicorp/hcl/v2` + `hclsyntax`.
- `github.com/zclconf/go-cty/cty`.
- Test-only: `github.com/stretchr/testify`, and (for authoritative expected values)
  `github.com/lonegunmanb/sofa/internal/trap/spec`.
- No new module; `go.mod`/`go.sum` untouched.

## 4. Reuse map

| Need | Existing helper |
|------|-----------------|
| Parse `trap.<type>.<name>[key]` | `parseNodeAddress` |
| Insert direct/indexed values | `insertBlockValue` |
| Merge type/instance trees | `mergeKindValues` |
| Node name from address | `nodeSimpleName` |
| Read config attributes | `hasAttr`, `readStringAttr` |
| Published key table | `trapspec.TrapConfig.Value()` (mirrored) |
| HCL expression parse/eval | `hclsyntax.ParseExpression` + `expr.Value` |

## 5. Key design decisions

- **Synthesize rather than read**: trap values are absent from `plan.Context()`; they are
  derived from trap nodes exactly like action values.
- **Plan-shape known / runtime leaves unknown**: locals over trap outputs evaluate to
  unknown rather than erroring.
- **Re-evaluate human expressions at Apply time**: plan-time `prompt`/`bind_sha`/`artifacts`
  may be unknown because `051a` evaluated them with `actionspec.CallerPlaceholder()`, so the
  `*_expr` sources are authoritative.
- **Shared child context**: both action and trap steps get patched `action` and `trap`
  roots; the parent context is never mutated.
- **Article-correct diagnostics** without weakening existing action assertions.

## 6. Test strategy

**Tier 1 only** (deterministic, no external processes). Extend `after_test.go`:

- `TestBuildEvalContextPublishesTrapValues`
- `TestBuildEvalContextPublishesTrapForEachInstances`
- `TestEvalAfterChainAcceptsMixedTrapAndActionSteps`
- extend `TestEvalAfterChainRejectsMalformedAndUnknown`
- `TestEvalAfterStepConfigEvaluatesHumanTrap`
- `TestEvalAfterStepConfigInjectsTrapPredecessorIntoActionAndTrapSteps`
- `TestEvalAfterStepConfigTrapErrors`
- `TestEvalAfterStepConfigTrapPredecessorIsolation`

## 7. Sequencing

1. RED: author the tests; observe failures (missing trap branch/kinds).
2. GREEN: implement context synthesis and after dispatch.
3. REFACTOR: collapse duplicated patch/kind logic; keep diagnostics stable.
4. Gates: `gofmt`, `go vet`, targeted + full Tier 1 tests, regression on
   `internal/trap/spec`, `internal/planner`, `internal/actor/run`.

## 8. Constitution check

- **I Spec-First**: spec artifacts ship with the code.
- **II TDD**: tests written and observed failing first.
- **III Pure core**: no external process/transport coupling.
- **IV Runtime enforcement**: predecessor index/kind guards and parent-context immutability.
- **VI Surgical sizing**: one package, three Go files, read-only dependencies.

## 9. Risks

- **Unknown evaluate expressions**: mitigated by explicit known/non-empty checks and
  deterministic messages.
- **Tree mutation leakage**: mitigated by fresh split/merge maps and an isolation test.
- **Missing `trap` root**: `patchAfterRoot` returns `cty.EmptyObjectVal`, never nil.
