# Tasks — Slice 054b `serialized_worker` apply/eval + RunActor rolling runtime

Legend: `[ ]` pending, `[x]` done. Every story lists its **failing tests first**, then the
implementation tasks (strict Red → Green).

## Phase 0 — Spec-first artifacts

- [x] T000 `specs/054b-applyeval-and-actor-serialized-worker/spec.md`
- [x] T001 `specs/054b-applyeval-and-actor-serialized-worker/plan.md` (Constitution Check I–VI +
      Complexity Tracking)
- [x] T002 `specs/054b-applyeval-and-actor-serialized-worker/data-model.md`
- [x] T003 `specs/054b-applyeval-and-actor-serialized-worker/contracts/applyeval-serialized-worker.md`
- [x] T004 `specs/054b-applyeval-and-actor-serialized-worker/contracts/run-actor-serialized-state-machine.md`
- [x] T005 `specs/054b-applyeval-and-actor-serialized-worker/tasks.md` (this file)

## Phase 1 — applyeval runtime value (US1, US2)

### Tests first (Red)

- [x] T010 `internal/applyeval/eval_test.go`:
      `TestBuildEvalContext_SerializedWorkerValue_Shape` — exactly 8 keys; `work_branch`/`commit_sha`
      unknown before completion; after completion the last slice's pair, the per-slice `workers` map
      (`address`/`kind`/`name`), and the ordered `work_branches`.
- [x] T011 Run it and capture the failure (unknown `serialized_worker` attribute / missing kind).

### Implementation (Green)

- [x] T012 `internal/applyeval/context.go`: `SerializedWorkerRuntimeResult`,
      `RuntimeState.SerializedWorkers` (nil-safe), `serializedWorkerItemType`,
      `buildSerializedWorkerValue`, exported `SerializedWorkerRuntimeValue`, `case "serialized_worker"`
      in the per-node switch and the kind-aggregation list, `serialized_worker` in
      `hasUncompletedNodeDependency`.
- [x] T013 Re-run T010 → green.

## Phase 2 — applyeval evaluation (US1, US3, US4)

### Tests first (Red)

- [x] T020 `TestEvalSerializedWorker_InitialUpstreamAndOrderedItems` — `upstream = source.project`
      yields `(URL, Ref=main, CommitSHA=<source sha>)`; items keep declaration order; every item's
      `Config.Upstream` is non-empty (inherited) although no element declares `upstream`.
- [x] T021 `TestEvalSerializedWorker_RejectsElementUpstream` — an element that sets `upstream` fails
      with the `serialized_worker` message.
- [x] T022 `TestEvalSerializedWorker_DeferredWorkersExpr` — a `for` expression over a
      `list(object(...))` local resolves at apply time; an empty list yields zero items.
- [x] T023 Run the three tests and capture the failures (`EvalSerializedWorker` undefined).

### Implementation (Green)

- [x] T024 `internal/applyeval/eval.go`: `NamedWorkerEval`, `SerializedWorkerEval`,
      `serializedWorkerListExpr`, `EvalSerializedWorker`, `EvalSerializedWorkerItem`; add
      `serialized_worker` to `resolveSourceURLFromExprs`' producing-root case.
- [x] T025 `internal/applyeval/after.go`: `afterChainScope` + `resolveAfterValue` support
      `serialized_worker` instances.
- [x] T026 Re-run T020–T022 → green.

## Phase 3 — RunActor rolling chain (US1, US3)

### Tests first (Red)

- [x] T030 `internal/actor/run/run_actor_test.go`: `TestRunActor_SerializedWorkerSequentialChain` —
      3 slices; `slice-1`/`slice-2` stay `PENDING` while `slice-0` runs (negative ordering assertion:
      fails if the loop loses its `break`); `slice-1.lastReq.BaseSHA == sha0`; `slice-2` gets
      `slice-1`'s published pair; the parent ends `SUCCEEDED` with exactly `slice-2`'s pair; the parent
      itself is never dispatched.
- [x] T031 `TestRunActor_SerializedWorkerEmptyListPassThrough` — `workers = []`; parent `SUCCEEDED`
      with the initial upstream triple; zero instance records; run `SUCCEEDED`.
- [x] T032 `TestRunActor_SerializedWorkerWaitingHumanPropagates` — a slice in `WAITING_HUMAN` parks
      the parent in `WAITING_HUMAN` and never dispatches the next slice.
- [x] T033 Run T030–T032 and capture the failures.

### Implementation (Green)

- [x] T034 `internal/actor/run/types.go`: `nodeStateRecord` += `InitialRepoURL`/`InitialRef`/
      `InitialBaseSHA`; `NodeRunSummary` += `InitialRepoURL`/`InitialRef`/`InitialBaseSHA`/
      `WorkBranches`/`SerializedWorkers`; `SerializedSliceSummary`.
- [x] T035 `seedPlanNodesRecursive`: seed the coordinator parent record (`PENDING`, epoch 0).
- [x] T036 `reconcilePlanScopeLocked`: `case "serialized_worker"` — first-readiness expansion, empty
      list pass-through, strict serial dispatch with `break`, baseline triple write before
      `prepareWorkerDispatchLocked`, parent aggregation.
- [x] T037 Kind parity: `allDAGNodesSucceeded`, `areModuleChildrenSucceeded`, `hasInFlightExecution`,
      module `parallelism` accounting, `collectMergeCandidateSources` + `isCandidateKind`,
      `collectDownstreamNodes`, `ResumeRun`, fallback/trap-rework cascades,
      `updateSerializedAggregateStatus`.
- [x] T038 `GetRunState`: expose the new summary fields (including per-slice summaries).
- [x] T039 Re-run T030–T032 → green.

## Phase 4 — `after` / trap merge chaining (US2)

### Tests first (Red)

- [x] T040 `TestRunActor_SerializedWorkerAfterTrapMergeChaining` — `slice-0` has
      `after = [trap.github_pr.ship]`; `slice-1` stays `PENDING` while the trap step is
      `ARMED`/`WAITING_HUMAN` and after the trap step succeeded; the delivered poll adopts
      `("main", "sha-pr1-merged")`; `slice-1.lastReq.BaseSHA == "sha-pr1-merged"` and
      `BasedSource == "main"`; the parent `commit_sha` is `slice-1`'s commit.
- [x] T041 Run it and capture the failure.

### Implementation (Green)

- [x] T042 `internal/actor/run/after_chain.go`: `afterStepHostKind` += `serialized_worker`;
      `locateNodeScope` matches serialized instance canonicals; `dynamicInstanceAfterExpr` →
      `expandedInstanceAfterExpr` accepting both kinds; `callerForHost` `case "serialized_worker"`.
- [x] T043 Confirm per-slice chains are seeded at expansion (`seedExpandedInstanceChainLocked`) and that
      `applyFinalAfterStepOutcome` chains the merge pair (no change needed beyond the kind parity).
- [x] T044 Re-run T040 → green.

## Phase 5 — Rerun cascade (US4)

### Tests first (Red)

- [x] T050 `TestRunActor_SerializedWorkerRerunCascadeReset` — 3 slices `SUCCEEDED`;
      `RerunNode("serialized_worker.impl[slice-1]")`; `slice-0` record and `startCalls` untouched (no
      `ResetForRerun`), `slice-1` `PENDING` re-dispatched from `slice-0`'s output, `slice-2` `PENDING`
      with `BaseSHA == ""` and `AfterSteps == nil` and later dispatched from `slice-1`'s NEW commit;
      parent back to `SUCCEEDED` with the new pair.
- [x] T051 `TestRunActor_SerializedWorkerParentRerunRestartsChain` — parent rerun keeps the initial
      triple and restarts the chain from slice 0.
- [x] T052 Run T050/T051 and capture the failures.

### Implementation (Green)

- [x] T053 `RerunNode`: `case "serialized_worker"` → `resetSerializedParentForCascade`; an instance
      whose `ParentDynamicAddr` is a `serialized_worker` → `resetSerializedSliceForCascade`.
- [x] T054 Re-run T050/T051 → green.

## Phase 6 — Tier 2 real-Git integration

- [x] T060 `internal/actor/run/run_integration_test.go`:
      `TestIntegration_SerializedWorkerSequentialGitChaining` — real bare repo + real `daprd`, guarded
      by `requireAfterChainITRuntime(t)` (SKIP, never fail, when unavailable). `slice-0` writes
      `pkg/foo/foo.go`; `slice-1` must **read** `pkg/foo/foo.go` inside its session (fail the run if
      absent) and writes `pkg/foo/bar.go`; assert `slice-1.BaseSHA == slice-0`'s published commit, the
      start order (`slice-0` fully `SUCCEEDED` before `slice-1` starts), and both files present in the
      parent's final `commit_sha` tree (`git ls-tree` on the bare repo).
- [x] T061 Run `go test -tags integration -run 'TestIntegration_SerializedWorker' ./internal/actor/run/ -count=1 -v`
      → pass or SKIP.

## Phase 6b — Harness & observability extensions found during TDD

- [x] T062 `itAfterChainOptions.onTurn` — let a Tier-2 test drive per-slice workspace behaviour
  (read a file published by the previous slice, fail the turn when it is missing) instead of the
  fixed `allowed/after_chain.txt` writer.
- [x] T063 `SerializedSliceSummary` += `BasedSource`/`BaseSHA` so `GetRunState` proves a slice was
  dispatched from the locked predecessor commit rather than an independently resolved branch tip.
- [x] T064 `TestRunActor_SerializedWorkerSliceElementAttributesDecode` — pin the Tier-2 HCL shape
  (slice elements accept ordinary worker attributes such as `writable_paths`) and assert the
  coordinator record exists with epoch 0, no work branch, and `startCalls == 0`.

## Phase 7 — Verification gates

- [x] T070 `gofmt -l .` → empty.
- [x] T071 `go vet ./...` → clean.
- [x] T072 `go test ./... -count=1` → green.
- [x] T073 `go test ./internal/applyeval/... ./internal/actor/run/... -count=1` → green.
- [x] T074 Confirm every task above is ticked `[x]` and only this slice's files changed.
- [x] T075 Write `/.sofa/artifacts/summary.md`.

## Phase 8 — QC round-1 blocker repairs (red-first)

Every repair below was accepted after re-verifying the finding against the §3.2/§3.3 blueprint and the
source; none was disputed.

- [x] T080 (QC-002) `EvalSerializedWorkerList`'s unknown verdict must never fold into an empty chain:
      `SerializedWorkerEval.Unknown` is surfaced, `reconcilePlanScopeLocked` keeps the coordinator
      `PENDING` (no instances, no pass-through), and the ordered names are frozen at expansion time.
      Tests: `TestRunActor_SerializedWorkerUnknownWorkersListStaysPending`.
- [x] T081 (QC-002) Dispatch-time materialization is name-filtered: `EvalSerializedWorkerSlice`
      materializes only the ready slice, so a later slice's deferred element expressions are never
      evaluated before their predecessor finishes. Test: unknown/deferred coverage above plus
      `TestRunActor_SerializedWorkerPlannedPauseSettlesBetweenSlices`.
- [x] T082 (QC-001) A branch/tag-only upstream is resolved and persisted once
      (`initial_repo_url`/`initial_ref`/`initial_base_sha`), preserved across an explicit chain rerun,
      and the empty-chain pass-through publishes that pinned triple instead of an empty pair.
      Test: `TestRunActor_SerializedWorkerBranchOnlyUpstreamPinsOnce`, `..._EmptyChainPinsBase`.
- [x] T083 (QC-001) `prepareWorkerDispatchLocked` takes a `*workerDispatchBaseline`: a serialized slice
      receives the locked `(url, ref, sha)` derived from the pinned triple or the predecessor's
      published pair, and never falls back to `mat.UpstreamSHA`/a fresh branch lookup. An incomplete
      predecessor pair refuses dispatch with an explicit error.
      Test: `TestRunActor_SerializedWorkerPredecessorWithoutPairRefused`, plus the
      `countResolvedRefs` assertions in the rerun tests (no Git re-resolution for a locked pair).
- [x] T084 (QC-003) `hasInFlightExecution` measures real slice/after-step activity
      (`QUEUED_SLOT`/`RUNNING`/`WAITING_HUMAN`/`ARMED` instances and non-terminal after steps) instead
      of the coordinator aggregate, and a quiescent chain under `ManualPaused`/`PAUSING`/`PAUSED`
      projects a non-`RUNNING` aggregate so `PAUSING` can settle.
      Test: `TestRunActor_SerializedWorkerPlannedPauseSettlesBetweenSlices`.
- [x] T085 (QC-004) One ordered-suffix helper (`serializedSliceSuffix`) drives both the manual rerun and
      the trap `rework = caller` branch, so a caller rework resets exactly `k+1..N-1` and leaves
      `0..k-1` untouched. Test: `TestRunActor_SerializedWorkerCallerReworkResetsSuffix`.
- [x] T086 (QC-004) A confirmed external PR merge is tracked distinctly: `externalMergedPair` records
      `ExternalMergedBranch`/`ExternalMergedSHA` from a succeeded `github_pr` trap (matched through
      `step.TrapType`, since `parseActionBlockAddress` only accepts `action.` references) or a
      `github_pr` action step, and `anyMergedIntoSharedBranch` refuses a rerun covering it.
      Test: `TestRunActor_SerializedWorkerRerunRefusesExternalMerge`.
- [x] T087 (QC-005) `lookupFallbackSpec` resolves a serialized slice's own element fallbacks (by frozen
      slice key, then by declaring element for a deferred name) and, when the archived element omits
      `max_reworks`, defaults the budget to 2 exactly like `fallbackSpec` decoding and
      `lookupMergeMaxReworks`. The cascade adds the failing slice's suffix and, when the rewind target
      belongs to another parent, the whole coordinator so the chain restarts from the pinned triple.
      Test: `TestRunActor_SerializedWorkerSliceFallbackRewinds`.
- [x] T088 (QC-006) `collectMergeCandidateSources` gates the coordinator on a COMPLETE
      (`work_branch`, `commit_sha`) pair (FR-16) and `advanceSerializedMergeReworkLocked` handles a
      merge rework locally — no `NodeController.AdvanceForRework` RPC to the coordinator, which has no
      `NodeActor` or dispatch state.
      Tests: `TestCollectMergeCandidateSources_SerializedRequiresCompletePair` (mutation-verified:
      dropping the `CommitSHA` clause fails it) and `TestRunActor_SerializedWorkerMergeSourcePair`.
- [x] T089 (QC-007) `buildSerializedWorkerValue` projects an ordered `work_branches` list whose
      published positions are concrete and whose unpublished positions are typed unknown (the final
      `work_branch`/`commit_sha` stay unknown until the chain succeeds), and
      `SerializedWorkerCaller(node, instance, res, runtimeURL)` prefers the resolved runtime repository
      URL over the plan attributes so a deferred `upstream` never yields an empty `caller.url`.
      Tests: `internal/applyeval` serialized fixture (partial-list knownness, deferred-upstream caller).
- [x] T090 (QC-008) Trap-park interval: `TestRunActor_SerializedWorkerTrapParksSuccessor` holds the
      merge trap `ARMED` across reconciles, asserts zero successor starts and a still-`RUNNING` run,
      then drives the second poll through `TrapPollReminderName` + clock advance and asserts the
      successor chains onto the published merge commit.
- [x] T091 (QC-008) Rerun invariants: `TestRunActor_SerializedWorkerRerunClearsSuccessorState` asserts
      every cleared successor field (`commit_sha`, `work_branch`, after steps, slice `base_sha`/
      `based_source`), byte-for-byte predecessor preservation (`record`, `startCalls`, `resetCalls`,
      epoch), the tail's start count unchanged until the reran slice finishes, and no Git re-resolution
      of a valid locked predecessor pair.
- [x] T092 (QC-007) Lock the deferred-upstream and partial-progress guarantees with tests:
      `TestBuildEvalContext_SerializedWorkerPartialProgress` (published position concrete,
      undispatched position `cty.UnknownVal`, chain pair unknown until completion, finished slice's own
      pair visible) and `TestSerializedWorkerCaller_UsesResolvedRuntimeURL` (the resolved runtime URL
      wins, and an empty runtime URL falls back to the deferred — empty — plan attributes). Both
      mutation-verified: ignoring `runtimeURL` and folding partial knownness back to the completed-only
      rule each fail the suite.
- [x] T093 Full gate re-run after the QC repair round: `gofmt` clean, `go vet ./...` and
      `go vet -tags integration ./...` clean, `go test ./... -count=1` green.
