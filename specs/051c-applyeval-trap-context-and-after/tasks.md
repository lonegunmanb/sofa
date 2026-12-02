# Tasks — Slice 051c: trap values + trap-aware `after`

TDD order: failing tests before implementation. Every item is ticked and the Red/Green/gate
evidence is recorded in the verification log.

## Phase 1 — RED (tests only, `internal/applyeval/after_test.go`)

- [x] **T001** Add `afterTrapNode(address, trapType, name string, extra map[string]cty.Value)`
  building trap nodes with `encodeTrapConfig` key names, plus the assertion helpers
  `ctyObjectKeys` and `assertTrapObjectMatches` (compares against
  `trapspec.TrapConfig.Value()`).
- [x] **T002** Write `TestBuildEvalContextPublishesTrapValues` (human/timer/probe/github_pr,
  exact key set/types vs `trapspec.TrapConfig.Value()`, no `id`, no `*_expr`, no-trap plan →
  `cty.EmptyObjectVal`).
- [x] **T003** Write `TestBuildEvalContextPublishesTrapForEachInstances`
  (`trap.human.review[blue]`/`[green]`, per-instance `address`).
- [x] **T004** Write `TestEvalAfterChainAcceptsMixedTrapAndActionSteps` (worker,
  dynamic_worker instance, merge; ordered `[trap, action, trap]`).
- [x] **T005** Extend `TestEvalAfterChainRejectsMalformedAndUnknown` (new wrong-kind wording,
  trap/action address mismatch cases, unsupported kind now `worker`, positive trap case).
- [x] **T006** Write `TestEvalAfterStepConfigEvaluatesHumanTrap` (prompt interpolation,
  bind_sha, artifacts, wholly known, parent unmutated).
- [x] **T007** Write `TestEvalAfterStepConfigInjectsTrapPredecessorIntoActionAndTrapSteps`.
- [x] **T008** Write `TestEvalAfterStepConfigTrapErrors` (missing node, action/trap node
  mismatch, forward predecessor, blank/unknown prompt, blank artifacts → empty tuple, timer
  metadata only).
- [x] **T009** Write `TestEvalAfterStepConfigTrapPredecessorIsolation` (two calls do not leak;
  parent trap/action roots unmutated).
- [x] **T010** Run `go test ./internal/applyeval/ -run 'Trap' -count=1 -v` and record the
  expected RED output below.

## Phase 2 — GREEN (implementation)

- [x] **T011** `context.go`: add `case "trap"` + `"trap"` to the publish loop.
- [x] **T012** `context.go`: implement `buildTrapValue` mirroring `TrapConfig.Value()`
  (plus `readNumberAttrOrUnknown` for `github_pr.pr_number`).
- [x] **T013** `after.go`: add `AfterKindTrap` + `isAfterStepKind`; update `AfterStepSpec.Kind`
  comment.
- [x] **T014** `after.go`: generalize `normalizeAfterElement` (action|trap, kind/address
  diagnostics).
- [x] **T015** `after.go`: generalize `findActionNode` → `findAfterNode`; `splitActionTree` →
  `splitAfterTree`; add `validateAfterPredecessors` + `patchAfterRoot`.
- [x] **T016** `after.go`: add `newAfterStepContext` overriding only `caller`/`action`/`trap`.
- [x] **T017** `after.go`: dispatch `EvalAfterStepConfig` on kind; implement `evalActionStep`
  (behaviour preserved) and `evalTrapStep` (+ `evalHumanTrapPrompt`,
  `evalHumanTrapBindSHA`, `evalHumanTrapArtifacts`, `evalAfterExpression`,
  `artifactsObject`).

## Phase 3 — REFACTOR

- [x] **T018** Collapse duplicated tree/patch/kind logic: one `splitAfterTree` /
  `patchAfterRoot` / `validateAfterPredecessors` trio serves both roots; predecessor
  validation happens exactly once in `newAfterStepContext`, so `patchAfterRoot` became a pure
  value builder. Diagnostics unchanged; tests stayed green.

## Phase 4 — Gates

- [x] **T019** `gofmt -l .` → empty.
- [x] **T020** `go vet ./...` → clean.
- [x] **T021** `go test ./internal/applyeval/ -run 'Trap' -count=1 -v` green.
- [x] **T022** `go test ./internal/trap/spec/ ./internal/planner/ ./internal/actor/run/ -count=1`
  green.
- [x] **T023** `go test ./... -count=1` green (no skips added).
- [x] **T024** Re-read shipped code against `contracts/after-eval.md` and
  `specs/051a-.../contracts/trap-values.md`; fixed drift by documenting the retained `050a`
  non-object-element diagnostic in the contract.
- [x] **T025** Scope audit: only `internal/applyeval/{context.go,after.go,after_test.go}` and
  `specs/051c-.../` changed.

## Verification log

| Command | Result | Notes |
|---|---|---|
| `go test ./internal/applyeval/ -run 'Trap' -count=1 -v` (RED) | FAIL | see excerpt below |
| `go test ./internal/applyeval/ -run 'Trap' -count=1 -v` (GREEN) | ok | 7 top-level tests + 8 subtests pass |
| `gofmt -l .` | empty | no formatting drift |
| `go vet ./...` | clean | no findings |
| `go test ./internal/applyeval/ -count=1` | ok | full package |
| `go test ./internal/trap/spec/ ./internal/planner/ ./internal/actor/run/ -count=1` | ok | all three packages pass |
| `go test ./... -count=1` | ok | every package green, no skips added |

### Red evidence (T010)

Missing trap branch in `BuildEvalContext` → the published `trap` variable stays `cty.NilVal`,
so the new assertions panic:

```
--- FAIL: TestBuildEvalContextPublishesTrapForEachInstances (0.00s)
panic: object is null [recovered, repanicked]
github.com/zclconf/go-cty/cty.Value.GetAttr
	/workspace/internal/applyeval/after_test.go:881
FAIL	github.com/lonegunmanb/sofa/internal/applyeval	0.009s
```

Chain/config evaluation failures (run per-test so the panic above does not mask them):

```
--- FAIL: TestEvalAfterStepConfigEvaluatesHumanTrap (0.00s)
	Error: Received unexpected error:
	       applyeval: after step "trap.human.review" kind "trap" is not supported
--- FAIL: TestEvalAfterChainAcceptsMixedTrapAndActionSteps (0.00s)
	Error: Received unexpected error:
	       worker "build" after element 0 must reference an action block, got kind "trap"
--- FAIL: TestEvalAfterStepConfigInjectsTrapPredecessorIntoActionAndTrapSteps (0.00s)
	Error: Received unexpected error (same unsupported-kind rejection)
FAIL	github.com/lonegunmanb/sofa/internal/applyeval	0.010s
```

Both are the expected missing-feature reasons: no trap synthesis in the eval context and no
trap branch in chain/step evaluation.

### Green evidence (T021)

```
--- PASS: TestBuildEvalContextPublishesTrapValues (0.00s)
--- PASS: TestBuildEvalContextPublishesTrapForEachInstances (0.00s)
--- PASS: TestEvalAfterChainAcceptsMixedTrapAndActionSteps (0.00s)
--- PASS: TestEvalAfterStepConfigEvaluatesHumanTrap (0.00s)
--- PASS: TestEvalAfterStepConfigInjectsTrapPredecessorIntoActionAndTrapSteps (0.00s)
--- PASS: TestEvalAfterStepConfigTrapErrors (0.00s)   (8 subtests)
--- PASS: TestEvalAfterStepConfigTrapPredecessorIsolation (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/applyeval	0.050s
```

### Regression evidence (T022/T023)

```
ok  	github.com/lonegunmanb/sofa/internal/trap/spec	0.022s
ok  	github.com/lonegunmanb/sofa/internal/planner	0.539s
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.262s
go test ./... -count=1 → all packages ok
```

### Implementation drift found and fixed during T024

`prompt_expr` holds the **raw HCL expression source**, including quotes for a template
(`"Review ${caller.commit_sha}"`). The red test initially passed an unquoted template body;
it was corrected to the real exported form before the green run, so the shipped evaluator
parses `prompt_expr`/`bind_sha_expr`/`artifacts_expr` with
`hclsyntax.ParseExpression` exactly as the planner exports them.

## Scope audit

Allowed paths only, and only these were written:

1. `internal/applyeval/context.go`
2. `internal/applyeval/after.go`
3. `internal/applyeval/after_test.go`
4. `specs/051c-applyeval-trap-context-and-after/**`

No `internal/actor/*`, `internal/plan/*`, `internal/planner/*`, `internal/trap/spec/*`,
`docs/hcl-contract.md`, or `go.mod`/`go.sum` changes. No Git commands were run.
