# Tasks — Slice 051d: actor trap runtime (`human` / `timer` zero-slot suspension + `rework` routing)

TDD order: failing tests before implementation. Every item is ticked and the Red/Green/gate
evidence is recorded in the verification log.

## Phase 1 — RED (tests only)

- [x] **T001** `internal/actor/run/run_test.go`: extend the harness with `testClock`
  (`newTestClock`/`Now`/`Advance`) and wire `Clock` into `newRunHarness`,
  `rebuildColdRunActor`, `useDaprRelayMode`; add `fakeReminderScheduler.EnsureStepReminder` /
  `UnregisterStepReminder` (per-step registry map + `isRegistered`, `stepReminderSnapshot`,
  `stepUnregisters`); add idempotent `fakeNodeController.RaiseTrapDecision`.
- [x] **T002** Write `TestRunActor_TrapChainReworkRerunsFullAfterChain`
  (`after = [trap.human.review, action.github_pr.open, trap.timer.bake]`; `rework` answer →
  one epoch bump, `AfterSteps` cleared and fully re-resolved, second card raised, zero worker
  slot during the human wait).
- [x] **T003** Write `TestRunActor_TrapHumanRequireFeedbackRejectsBlank`
  (`option.require_feedback = true`; blank `answer_text` rejected wrapping
  `ErrInvalidInput`+`ErrInvalidDecision`, card stays `PENDING`, chain does not advance).
- [x] **T004** Write `TestRunActor_TrapHumanMaxReworksExhaustionFailsNode`
  (`max_reworks` reworks re-execute, the next one fails the host record and the Run with a
  `max_reworks` message and no further dispatch).
- [x] **T005** Write `TestRunActor_TrapTimerZeroSlotSuspension` (timer step `ARMED` with a
  persisted `DeadlineAt` + registered per-step reminder, zero `execute_action` calls for it,
  `ProcessRegistryActor` slot sum `0`, duplicate reconcile does not mutate, reminder fire →
  step `SUCCEEDED` with the RFC3339 trap output, reminder unregistered, host + Run
  `SUCCEEDED`).
- [x] **T006** Write `TestRunActor_TrapHumanUpstreamReworkCascades`
  (`rework.target = "worker.<upstream>"`; downstream records reset, merges cancelled, upstream
  target gets `AdvanceForRework` exactly like `StatusFallbackTriggered`).
- [x] **T007** Write `TestRunActor_TrapStepsAreDeclarative` (no `nodeStateRecord` / NodeActor
  for `trap` plan nodes, `trap` never gates `allDAGNodesSucceeded`).
- [x] **T008** `internal/actor/node/node_test.go`:
  `TestNodeActor_RaiseTrapHumanDecisionCard` (kind `trap_human`, `TrapOptions`
  `{ID,Label,RequireFeedback}`, `CommitSHA`/`Artifacts` bound, status `WAITING_HUMAN`, epoch
  unchanged).
- [x] **T009** `TestNodeActor_SubmitTrapHumanDecisionRequiresFeedback` (blank feedback rejected
  wrapping `ErrInvalidInput`+`ErrInvalidDecision`, card `PENDING`, epoch unchanged).
- [x] **T010** `TestNodeActor_SubmitTrapHumanDecisionPassOnDoesNotBumpEpoch` (card `ANSWERED`,
  `TrapAnswer` event emitted, no epoch bump / `QUEUED_SLOT` / lease clear / re-dispatch).
- [x] **T011** Run `go test ./internal/actor/node/... ./internal/actor/run/... -count=1
  -run 'Trap'` and record the expected RED output below.

## Phase 2 — GREEN: node side (`internal/actor/node`)

- [x] **T012** `types.go`: add `StatusArmed = "ARMED"`, `ErrInvalidInput`,
  `DecisionKindTrapHuman = "trap_human"`, `TrapOption{ID,Label,RequireFeedback}`,
  `DecisionCard{TrapOptions,TrapType,TrapName,Question}`, `TrapAnswer` payload,
  `RaiseTrapDecisionReq/Resp`, and the trap fields on `AfterStepRecord`
  (`TrapType`, `TrapCardID`, `DeadlineAt`, `ReworkName`, `Outcome`).
- [x] **T013** `actor.go`: `RaiseTrapDecision` (validate input, idempotent re-raise of an
  identical `PENDING` card, append `PENDING` card, set `WAITING_HUMAN`, no epoch bump, no lease
  clear, no re-dispatch).
- [x] **T014** `actor.go`: `SubmitDecision` `DecisionKindTrapHuman` branch (known
  `selected_option`, `require_feedback` enforcement via `lookupTrapOption`, card `ANSWERED`,
  record answer, emit `TrapAnswer` node event, leave epoch/lease/queue untouched).

## Phase 3 — GREEN: run side (`internal/actor/run`)

- [x] **T015** `types.go`: trap fields on `AfterStepRecord`; `NodeController.RaiseTrapDecision`;
  additive `ReminderScheduler.EnsureStepReminder` / `UnregisterStepReminder` (reconcile methods
  untouched) + `daprReminderScheduler` implementation; `SubmitTrapDecisionReq/Resp`.
- [x] **T016** `run_actor.go`: `nodeStateRecord.TrapReworkCounts` (persistent, never cleared by
  rerun/reset/cascade), `persistedRunState.TrapDecisions` (merge-host cards),
  `TrapTimerReminders` (reminder name → host/step) — all archived/cold-start safe.
- [x] **T017** `run_actor.go`: treat `Kind == "trap"` exactly like `"action"` in
  `seedPlanNodesRecursive` and `reconcilePlanScopeLocked` (declarative, no record);
  `allDAGNodesSucceeded` excludes `trap`; `isLocalDepSucceeded` treats `trap` dependencies as
  satisfied; `afterStepHostKind` unchanged (`worker|dynamic_worker|merge`).
- [x] **T018** `after_chain.go`: `TrapTimerReminderName(hostCanon, stepIndex)` deterministic
  name, `isTrapTimerReminderName`, epoch-scoped `trapHumanCardID`; `mirrorAfterSteps` copies
  the trap fields.
- [x] **T019** `after_chain.go`: fix the strict-serial scheduler — `planAfterStepDispatchesLocked`
  walks hosts in deterministic order and `planAfterStepsForHostLocked` walks the chain in
  order, continuing only over `SUCCEEDED` and stopping at the first non-`SUCCEEDED` step
  (`ARMED` → expire-or-rearm, `WAITING_HUMAN` → re-raise-or-hold, `PENDING` → start); later
  steps are never dispatched out of order.
- [x] **T020** `after_chain.go`: `suspendOnTrapStepLocked` (timer → `ARMED` + `DeadlineAt` +
  `EnsureStepReminder`, human → `WAITING_HUMAN` + card; neither dispatches, allocates a process
  slot, nor bumps the host epoch), `rearmTrapTimerReminderLocked`,
  `expireTrapTimerStepLocked`, `applyTrapSuspensionActions`, `encodeTrapStepOutput`,
  `decodeTrapOptionsValue`, `decodeTrapArtifactsValue`, `buildTrapHumanCardRequest`
  (bind_sha fallback to the host `CommitSHA`), `ensureTrapHumanCardLocked` (worker host →
  `NodeActor.RaiseTrapDecision`, merge host → `persistedRunState.TrapDecisions`).
- [x] **T021** `after_chain.go`: zero-slot accounting — `hasActiveAfterStep` ignores
  `ARMED`/`WAITING_HUMAN`, `hasIncompleteAfterChain` still true, so
  `hasInFlightExecution` / PAUSING→PAUSED finalisation release the actor lock with zero
  containers and zero `sofa-worker` slots while the host stays `RUNNING`.
- [x] **T022** `run_actor.go`: `ReminderCall` routes the trap-timer name through the persisted
  reminder→step mapping (reconcile name semantics unchanged); duplicate fire is an idempotent
  no-op; timer completion marks the step `SUCCEEDED` with
  `{address, kind, type, name, completed_at}`, unregisters the reminder and advances.
- [x] **T023** `run_actor.go`: `OnNodeEvent` handles `TrapAnswer` before the status/dedup
  switch (`applyTrapAnswerLocked`) — `pass_on` → step `SUCCEEDED` + trap output + advance /
  promote via `applyFinalAfterStepOutcome`; `rework` → counter increment, `max_reworks`
  exhaustion fails step + host + Run, `caller` target clears the chain and calls
  `AdvanceForRework` with the latest managed checkpoint, `worker.<upstream>` target reuses the
  `StatusFallbackTriggered` cascade (`collectDownstreamNodes`, merge cancellation,
  `reset*ForCascade`, `clearFallbackCascadeActions`, `completeFallbackAdvance`); unknown
  outcome → `ErrInvalidInput` and the card stays `PENDING`; cascade resets clear the trap
  fields but never `TrapReworkCounts`.
- [x] **T024** `run_actor.go`: `ListDecisions` merges the RunActor-owned trap cards and
  `SubmitTrapDecision` resolves them (server/UI wiring deferred to 053 — no REST routes).
- [x] **T025** `run_actor.go`: `probe` / `github_pr` trap steps at runtime return a deterministic
  "unsupported until 052" error instead of silently succeeding.

## Phase 3b — QC round 1 rework: frozen `max_reworks` default

- [x] **T033** Add `TestRunActor_TrapHumanDefaultMaxReworksExhaustionFailsNode`
  (`rework "revise" { on = ["reject"] }` with **no** `max_reworks`): the first five accepted
  reworks each bump the host epoch once and re-raise the card, and the sixth fails the host
  record plus the Run with `max_reworks (5)`, no further dispatch.
- [x] **T034** `decodeTrapReworksValue` now applies the frozen default independently of the
  planner: `max_reworks_set == false` (or absent/unknown) keeps
  `trapspec.DefaultMaxReworks`; an explicit positive `max_reworks` replaces it. Added
  `trapReworkSpec.budget()` so the exhaustion gate is enforced unconditionally — a zero
  `maxReworks` can no longer degrade into an unbounded budget.
- [x] **T035** Re-ran the gates after the fix: `go test ./internal/actor/node/...
  ./internal/actor/run/... -count=1` green (7 run trap tests), `gofmt -l .` empty,
  `go vet ./...` clean, `go test ./... -count=1` green.

## Phase 4 — REFACTOR

- [x] **T026** Collapse the duplicated trap lookups into `findTrapPlanNode` /
  `findPlanNodeOfKind` / `findTrapPlanNodeOrErr` and the duplicated option/rework decoding into
  `decodeTrapOptionsValue` / `decodeTrapReworksValue`; the serial walk and the expiry path share
  `expireTrapTimerStepLocked`. Diagnostics unchanged; tests stayed green.
- [x] **T027** Remove the temporary `internal/actor/run/tmp_debug_test.go` debug scaffold and the
  inline `t.Logf` debug line; `TestRunActor_TrapTimerZeroSlotSuspension` now relies on the
  harness' inline `action` completion instead of racing it with a manual
  `OnAfterStepResult`.

## Phase 5 — Gates

- [x] **T028** `go test ./internal/actor/node/... ./internal/actor/run/... -count=1` green.
- [x] **T029** `gofmt -l .` → empty.
- [x] **T030** `go vet ./...` → clean.
- [x] **T031** `go test ./... -count=1` → green (no skips added).
- [x] **T032** Scope audit: only `internal/actor/node/{types.go,actor.go,node_test.go}`,
  `internal/actor/run/{types.go,run_actor.go,after_chain.go,run_actor_test.go,run_test.go}` and
  `specs/051d-actor-trap-human-and-timer-runtime/**` changed. No `internal/server` change was
  needed: the trap feedback error message contains "required", so the existing
  `handleRespondDecision` mapping already yields HTTP 400. No Git write commands were run.

## Verification log

| Command | Result | Notes |
|---|---|---|
| `go test ./internal/actor/node/... ./internal/actor/run/... -run 'Trap' -count=1` (RED) | FAIL | see excerpt below |
| `go test ./internal/actor/node/... ./internal/actor/run/... -count=1` (GREEN) | ok | 9 trap tests + full packages |
| `gofmt -l .` | empty | no formatting drift |
| `go vet ./...` | clean | no findings |
| `go test ./... -count=1` | ok | every package green, no skips added |

### QC round 1 evidence (T033–T035)

QC-001 claimed an omitted `max_reworks` becomes unlimited. The end-to-end probe refutes the
unlimited half of the finding — the planner already exports the schema-defaulted
`max_reworks = 5` (`internal/trap/spec/schema.go` `decodeMaxReworks` →
`internal/planner/export.go` `encodeTrapReworks`), so
`TestRunActor_TrapHumanDefaultMaxReworksExhaustionFailsNode` was green against the pre-fix
runtime. The runtime layer nevertheless did not itself apply the documented default (it trusted
`max_reworks` and ignored `max_reworks_set`, and only enforced while `maxReworks > 0`), so the
invariant depended on the planner. T034 removes that dependency and makes the gate
unconditional; T033 locks the observable behaviour (budget of 5 when the attribute is omitted).

### Red evidence (T011)

Before the runtime existed the new tests failed for the expected missing-feature reasons:

```
--- FAIL: TestRunActor_TrapChainReworkRerunsFullAfterChain (0.00s)
    Error: Received unexpected error:
           run: after step "trap.human.review" kind "trap" was dispatched to a worker
--- FAIL: TestRunActor_TrapTimerZeroSlotSuspension (0.00s)
    Error: Received unexpected error:
           run: trap type "timer" is not supported by the after chain runtime
--- FAIL: TestRunActor_TrapStepsAreDeclarative (0.00s)
    Error: Not equal: expected: 0 actual: 1   (a nodeStateRecord existed for trap.timer.bake)
--- FAIL: TestNodeActor_RaiseTrapHumanDecisionCard (0.00s)
    Error: Received unexpected error: node: invalid trap type ""
```

### Green evidence (T028)

```
--- PASS: TestRunActor_TrapChainReworkRerunsFullAfterChain (0.01s)
--- PASS: TestRunActor_TrapHumanRequireFeedbackRejectsBlank (0.00s)
--- PASS: TestRunActor_TrapHumanMaxReworksExhaustionFailsNode (0.01s)
--- PASS: TestRunActor_TrapHumanDefaultMaxReworksExhaustionFailsNode (0.02s)
--- PASS: TestRunActor_TrapTimerZeroSlotSuspension (0.02s)
--- PASS: TestRunActor_TrapHumanUpstreamReworkCascades (0.01s)
--- PASS: TestRunActor_TrapStepsAreDeclarative (0.00s)
--- PASS: TestNodeActor_RaiseTrapHumanDecisionCard (0.00s)
--- PASS: TestNodeActor_SubmitTrapHumanDecisionRequiresFeedback (0.00s)
--- PASS: TestNodeActor_SubmitTrapHumanDecisionPassOnDoesNotBumpEpoch (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/actor/node	0.024s
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.179s
```

### Implementation drift found and fixed during T027

`TestRunActor_TrapTimerZeroSlotSuspension` initially submitted the `action` step result by hand
after `awaitAfterDispatches`, but the harness `ActionDispatcher` completes an `action` step
inline inside `Reconcile` (`executeAfterStep`). The manual `OnAfterStepResult` therefore raced the
inline completion and was rejected (`Accepted == false`). The test was rewritten to wait for the
armed timer directly (which implies the human step and the action step already succeeded), and
the timer output is decoded with `ctyjson.ImpliedType` instead of
`cty.DynamicPseudoType`.

## Scope audit

Allowed paths only, and only these were written:

1. `internal/actor/node/types.go`
2. `internal/actor/node/actor.go`
3. `internal/actor/node/node_test.go`
4. `internal/actor/run/types.go`
5. `internal/actor/run/run_actor.go`
6. `internal/actor/run/after_chain.go`
7. `internal/actor/run/run_actor_test.go`
8. `internal/actor/run/run_test.go`
9. `specs/051d-actor-trap-human-and-timer-runtime/**`

No `internal/server`, `internal/plan`, `internal/planner`, `internal/trap/spec`,
`internal/applyeval`, `web/`, `docs/hcl-contract.md`, or `go.mod`/`go.sum` changes. No Git
commands were run.
