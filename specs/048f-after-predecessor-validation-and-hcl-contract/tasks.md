# Tasks — Slice 048f (Plan-time `after` predecessor validation + HCL contract)

Every task is a Red → Green step: the failing test task precedes the implementation task.
All items are ticked `[x]` on completion; Red and Green evidence is captured below.

## Phase 1 — Spec artifacts (before production code)

- [x] T001 Author `spec.md` (R1/R2 problem, scope, user stories, acceptance scenarios).
- [x] T002 Author `plan.md` (hook point, raw-AST design, change set, constitution check).
- [x] T003 Author `data-model.md` (`actionIndex`, `afterChain`, `actionOutputRead`, deferral table).
- [x] T004 Author `contracts/after-ordering.md` (frozen rules, diagnostics, case matrix).

## Phase 2 — Red tests (`internal/planner/action_test.go`)

- [x] T005 RED: `TestPlanAcceptsOrderedWorkerAfterChainReadingEarlierActionOutput`.
- [x] T006 RED: `TestPlanAcceptsOrderedMergeAfterChainReadingEarlierActionOutput`.
- [x] T007 RED: `TestPlanAcceptsOrderedDynamicWorkerAfterChainReadingEarlierActionOutput`.
- [x] T008 RED: `TestPlanAcceptsAfterChainReadingActionTwoPositionsEarlier`.
- [x] T009 RED: `TestPlanAcceptsConditionalWorkerAfterChainWithOrderedBranches`.
- [x] T010 RED: `TestPlanRejectsWorkerAfterChainReadingLaterActionOutput`.
- [x] T011 RED: `TestPlanRejectsWorkerAfterChainMissingPredecessor`.
- [x] T012 RED: `TestPlanRejectsWorkerAfterChainSelfReference`.
- [x] T013 RED: `TestPlanRejectsConditionalWorkerAfterChainWithReverseBranch`.
- [x] T014 RED: `TestPlanRejectsActionOutputReadInWorkerPrompt`.
- [x] T015 RED: `TestPlanRejectsActionOutputReadInMergeAttribute`.
- [x] T016 RED: `TestPlanRejectsActionOutputReadInDynamicWorkerElementPrompt`.
- [x] T017 RED: `TestPlanRejectsDynamicWorkerElementAfterChainMissingPredecessor`.
- [x] T018 RED: `TestPlanRejectsMergeAfterChainReadingLaterActionOutput`.
- [x] T019 RED: `TestPlanDefersAfterOrderValidationForComputedAfterList`.
- [x] T020 RED: `TestPlanAcceptsNestedGatesWithoutActionOutputReads` (R2 regression guard).
- [x] T021 Capture Red evidence: `go test ./internal/planner/ -run 'After|ActionOutput' -count=1`.

## Phase 3 — Green implementation

- [x] T022 GREEN: new `internal/planner/action_after.go` — action index + static chain collection.
- [x] T023 GREEN: `validateAfterChainOrdering` (R1 algorithm with frozen diagnostics).
- [x] T024 GREEN: `rejectActionOutputReadsOutsideAfter` (R2 recursive raw-AST scan).
- [x] T025 GREEN: hook `validateActionAfterChains` in `SofaConfig.Init` after
  `validateWorkerFallbacks`, before `scanVariableDeclarations`.
- [x] T026 Capture Green evidence: targeted run + full `internal/planner` suite.

## Phase 4 — Frozen contract documentation

- [x] T027 `docs/hcl-contract.md`: append `#### 6) action "<type>" "<name>"`.
- [x] T028 `docs/hcl-contract.md`: append `#### 7) after = [...]` contract (R1 + R2 + deferrals).
- [x] T029 Add one-line cross references at the end of sections 3, 4 and 5.

## Phase 5 — Verification gates

- [x] T030 `gofmt -l .` → no output.
- [x] T031 `go vet ./...` → clean.
- [x] T032 `go test ./internal/planner/ -run 'After|ActionOutput' -count=1` → green.
- [x] T033 `go test ./internal/planner/ -count=1` → existing 048a–048e tests still green.
- [x] T034 `go test ./... -count=1` → full Tier 1 green.
- [x] T035 Read-only `git status` captured for the host; no `git add`/`commit`/`push`/
  `checkout`/`reset`/`clean` executed.

## Red evidence

Command (validator not yet present; baseline `go test ./internal/planner/ -count=1` was
`ok github.com/lonegunmanb/sofa/internal/planner 0.450s` before the tests were added):

```
$ go test ./internal/planner/ -run 'After|ActionOutput' -count=1
--- FAIL: TestPlanRejectsActionOutputReadInDynamicWorkerElementPrompt (0.01s)
--- FAIL: TestPlanRejectsWorkerAfterChainMissingPredecessor (0.01s)
--- FAIL: TestPlanRejectsWorkerAfterChainReadingLaterActionOutput (0.01s)
--- FAIL: TestPlanRejectsActionOutputReadInMergeAttribute (0.00s)
--- FAIL: TestPlanRejectsMergeAfterChainReadingLaterActionOutput (0.01s)
--- FAIL: TestPlanRejectsActionOutputReadInWorkerPrompt (0.00s)
--- FAIL: TestPlanRejectsWorkerAfterChainSelfReference (0.00s)
--- FAIL: TestPlanRejectsConditionalWorkerAfterChainWithReverseBranch (0.01s)
--- FAIL: TestPlanRejectsDynamicWorkerElementAfterChainMissingPredecessor (0.00s)
FAIL
FAIL	github.com/lonegunmanb/sofa/internal/planner	0.029s
```

9 negative tests failed; selection of the captured messages:

```
action_test.go:776: An error is expected but got nil.            # worker chain read later action output
action_test.go:795: An error is expected but got nil.            # worker chain missing predecessor
action_test.go:958: An error is expected but got nil.            # conditional reverse branch
action_test.go:881: ... "merge \"integrate\" target_branch must be known during plan" ...
                    does not contain "merge \"integrate\" target_branch reads action.github_pr.open output outside after"
                    # decode-time error instead of the R2 diagnostic
action_test.go:821: ... "Unsupported attribute; This object does not have an attribute named \"result\"" ...
                    does not contain "worker \"w\" after element 0 (action.tool.notify)"
                    does not contain "reads its own action.tool.notify output"
                    # self-reference surfaced by decode, not by R1
```

The 7 accepting tests (T005–T009, T019, T020) and every pre-existing 048a–048e planner test
(`TestWorkerAfterActionListRoundTripsThroughSofaPlan`, `TestMergeAfterActionListRoundTripsThroughSofaPlan`,
`TestDynamicWorkerAfterActionListRoundTripsThroughSofaPlan`, `TestPlanRejectsWorkerAfterWithNonActionKind`)
already passed — they encode the permissive baseline that the negative tests pin down.

## Green evidence

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/planner/ -run 'After|ActionOutput' -count=1
ok  	github.com/lonegunmanb/sofa/internal/planner	0.022s

$ go test ./internal/planner/ -run 'After|ActionOutput' -v -count=1
--- PASS: TestPlanRejectsActionOutputReadInDynamicWorkerElementPrompt (0.00s)
--- PASS: TestPlanRejectsDynamicWorkerElementAfterChainMissingPredecessor (0.00s)
--- PASS: TestPlanRejectsMergeAfterChainReadingLaterActionOutput (0.00s)
--- PASS: TestPlanRejectsWorkerAfterChainMissingPredecessor (0.00s)
--- PASS: TestPlanRejectsActionOutputReadInWorkerPrompt (0.00s)
--- PASS: TestPlanRejectsActionOutputReadInMergeAttribute (0.00s)
--- PASS: TestPlanRejectsWorkerAfterChainReadingLaterActionOutput (0.00s)
--- PASS: TestPlanRejectsConditionalWorkerAfterChainWithReverseBranch (0.00s)
--- PASS: TestPlanRejectsWorkerAfterChainSelfReference (0.00s)
--- PASS: TestPlanRejectsWorkerAfterWithNonActionKind (0.00s)
--- PASS: TestPlanDefersAfterOrderValidationForComputedAfterList (0.01s)
--- PASS: TestWorkerAfterActionListRoundTripsThroughSofaPlan (0.01s)
--- PASS: TestPlanAcceptsNestedGatesWithoutActionOutputReads (0.01s)
--- PASS: TestPlanAcceptsOrderedWorkerAfterChainReadingEarlierActionOutput (0.01s)
--- PASS: TestDynamicWorkerAfterActionListRoundTripsThroughSofaPlan (0.00s)
--- PASS: TestPlanAcceptsConditionalWorkerAfterChainWithOrderedBranches (0.01s)
--- PASS: TestMergeAfterActionListRoundTripsThroughSofaPlan (0.00s)
--- PASS: TestPlanAcceptsAfterChainReadingActionTwoPositionsEarlier (0.01s)
--- PASS: TestPlanAcceptsOrderedMergeAfterChainReadingEarlierActionOutput (0.00s)
--- PASS: TestPlanAcceptsOrderedDynamicWorkerAfterChainReadingEarlierActionOutput (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/planner	0.021s

$ go test ./internal/planner/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/planner	0.452s

$ go test ./... -count=1
(all packages ok; one unrelated flaky websocket test
 TestWebSocket_GlobalAndRunFilteredPubSubFanOut failed once under load and passed on re-run)
```

## Notes and deviations

- **Conditional fixtures use homogeneous action types.** `hclsyntax.ConditionalExpr.Value`
  always unifies both branch types, even when the condition is known. A conditional whose
  branches mix `github_pr` and `tool` action objects unifies to `list(map(string))` and is
  rejected earlier by the 048e shape check (`after element 0 must be an action block
  reference, got map of string`), so T009/T013 use two `action "tool"` blocks
  (`publish` / `audit`) whose published object types are identical. The branch-wise walking
  behaviour under test is unchanged; T013 additionally sets `default = false` so the reverse
  branch is not the evaluated one, proving the validator inspects raw AST branches.
- **No `require.Len(exported.Nodes(), N)` assertions.** Exported plans also contain
  `source` / `sandbox` / `harness` / `model_provider` / `go_tool` nodes, so the accepting tests
  assert on the exported node addresses (`worker.w`, `merge.integrate`,
  `dynamic_worker.impl`) and on the `after` tuple order instead.
- **Documented gap.** An `action` block that appears in no `after` chain is never scanned by R1;
  its `config {}` reads stay unchecked at Plan time. 050's runtime caller injection closes this.
