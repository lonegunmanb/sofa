# Tasks — Slice 050a: `internal/applyeval` `after`-chain evaluator

TDD order: failing tests before implementation. Every task is complete.

## Phase 1 — RED (tests only)

- [x] **T001** Write `TestEvalAfterChainConditionalExpansion` (conditional `var.push ?
  [action.tool.notify, action.github_pr.open] : []`, true→2 ordered specs, false→empty,
  non-sorted order preserved).
- [x] **T002** Write `TestEvalAfterChainReadsDecodedWorkerMergeAndDynamicWorkerInstance`
  (worker/merge stored `after`, dynamic_worker `blue`/`green`, absent/null/empty).
- [x] **T003** Write `TestCallerValueIncludesHostStateAndArtifacts` and
  `TestCallerBuilders` (seven attributes, null result, empty artifact, dynamic instance
  naming and `source_url` fallback, merge result nil).
- [x] **T004** Write `TestEvalAfterStepConfigInjectsCaller`,
  `TestEvalAfterStepConfigInjectsPredecessorOutputs`,
  `TestEvalAfterStepConfigIsolatesConcurrentInstances`, and
  `TestEvalAfterStepConfigErrorsOnForwardPredecessorAndMissingNode`.
- [x] **T005** Write `TestEvalAfterChainRejectsMalformedAndUnknown` (verbatim error
  table: unknown value, non-list, string element, wrong kind, bad address, missing
  instance/element, unsupported host kind, nil context).
- [x] **T006** Run the targeted tests and confirm the expected red: build failure with
  `undefined: applyeval.EvalAfterChain` / `undefined: applyeval.CallerValue`.
- [x] **T006a** (QC-001 repair) Add indexed-address Tier 1 coverage:
  `TestEvalAfterChainResolvesIndexedAddress` (stored `after` element
  `action.tool.notify[blue]`), `TestEvalAfterChainNormalizesMapStringElements`
  (explicit `cty.MapVal` element), and `TestEvalAfterStepConfigInjectsIndexedPredecessor`
  (indexed predecessor injection via `action.tool.notify["blue"].result`, sibling key
  `green` stays unknown, and the parent context is unmutated).

## Phase 2 — GREEN (implementation)

- [x] **T007** Implement `AfterStepSpec`, `AfterHost`, `CallerState`, `AfterStepOutput`
  and `AfterKindAction`.
- [x] **T008** Implement `EvalAfterChain` + stored/raw resolution and normalization.
- [x] **T009** Implement `CallerValue`, `WorkerCaller`, `DynamicWorkerCaller`,
  `MergeCaller`.
- [x] **T010** Implement `EvalAfterStepConfig` with child-context isolation, action-tree
  patching, predecessor index guard, and wholly-known/object validation.

## Phase 3 — REFACTOR

- [x] **T011** Extract `afterChainScope`, `resolveAfterValue`, `normalizeAfterChain`,
  `normalizeAfterElement`, `afterStringElementAttr`, `patchActionTree`, `splitActionTree`,
  `setDirect`, `valueTypeName`; keep all tests green.

## Phase 4 — Gates

- [x] **T012** `gofmt` the two new Go files; no output from `gofmt -l .`.
- [x] **T013** `go build ./...`.
- [x] **T014** `go vet ./...`.
- [x] **T015** Targeted `go test ./internal/applyeval/ -run 'TestEvalAfter|TestCaller'
  -v -count=1` green.
- [x] **T016** `go test ./internal/applyeval/... -count=1` green.
- [x] **T017** Full `go test ./... -count=1` green (no regressions).
- [x] **T018** Scope audit: touched set is exactly the seven allowed paths.

## Verification log

| Command | Result | Notes |
|---|---|---|
| `go test ./internal/applyeval/ -run 'TestEvalAfter\|TestCaller' -count=1` (RED) | FAIL (expected) | `undefined: applyeval.AfterHost/EvalAfterChain/AfterStepSpec...` — build failed before `after.go` existed |
| `go test ./internal/applyeval/ -run 'TestEvalAfter\|TestCaller' -v -count=1` | PASS | 9 top-level tests + sub-tests green (`ok ... 0.010s`) |
| `gofmt -l .` | no output | both new Go files formatted |
| `go build ./...` | success | `BUILD_OK` |
| `go vet ./...` | success | `VET_OK` |
| `go test ./internal/applyeval/... -count=1` | success | `ok github.com/lonegunmanb/sofa/internal/applyeval 0.202s` |
| `go test ./... -count=1` | success | all packages `ok` (examples 45.279s, harness/runtime 12.292s included) |
| `go test ./internal/applyeval/ -run 'TestEvalAfterChainResolvesIndexedAddress\|TestEvalAfterChainNormalizesMapStringElements\|TestEvalAfterStepConfigInjectsIndexedPredecessor' -v -count=1` | PASS | QC-001 repair: 3 indexed/map coverage tests green (`ok ... 0.010s`) |
| `gofmt -l .` (post-repair) | no output | `GOFMT_CLEAN` |
| `go build ./...` (post-repair) | success | `BUILD_OK` |
| `go vet ./...` (post-repair) | success | `VET_OK` |
| `go test ./internal/applyeval/... -count=1` (post-repair) | success | `ok ... 0.054s` |
| `go test ./... -count=1` (post-repair) | success | zero `FAIL` lines |
| `git status --short` (read-only) | exactly 7 new paths | `internal/applyeval/{after.go,after_test.go}` + 5 spec artifacts |

## Scope audit

Files created/modified by this slice:

1. `internal/applyeval/after.go` (new)
2. `internal/applyeval/after_test.go` (new)
3. `specs/050a-applyeval-after-chain/spec.md` (new)
4. `specs/050a-applyeval-after-chain/plan.md` (new)
5. `specs/050a-applyeval-after-chain/data-model.md` (new)
6. `specs/050a-applyeval-after-chain/contracts/after-eval.md` (new)
7. `specs/050a-applyeval-after-chain/tasks.md` (new)

No file outside the allowed set was changed.
