# Tasks: `adhoc-issue-17-dag-webui-parity`

**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/ws-run-events.md`

Strict Red → Green → Refactor. Every RED task precedes its GREEN task and must fail for the intended
reason before production code exists. Write scope is locked to the files listed in `plan.md` §1.

## Phase 0 — Spec-First artifacts

- [x] T000 Create `spec.md`, `plan.md`, `research.md`, `data-model.md`, `quickstart.md`,
      `contracts/ws-run-events.md`, `tasks.md` (this file).

## Phase 1 — Workstream A: backend run events (RED)

- [x] T001 Create `internal/actor/run/run_events_test.go` (`package run_test`) with the
      `fakeEventPublisher` read helpers (`eventsOfKind`, `countOfKind`) and
      `TestRunEvents_NodeStatusPublishedExactlyOnce`: drive one `PENDING -> RUNNING` dispatch through
      `Reconcile`, assert exactly one `node_status` with the exact `node_addr` (plan form
      `dynamic_worker.x[k]`), `status`, `prior_status`, `epoch`; re-deliver the same terminal ack and
      assert the count stays at one (dedupe).
- [x] T002 Add `TestRunEvents_ReconcilePublishesAfterUnlock`: `queued -> running` and
      `running -> failed` transitions publish after the call returns, with a publisher that re-enters
      the actor read-only (`GetRunState`) and a promptness guard (no deadlock).
- [x] T003 Add `TestRunEvents_DynamicWorkerExpansionPublishesTopologyOnce`: exactly one
      `topology_changed` with `reason == "dynamic_worker_expanded"` and every expanded
      `name[index]` in `added`.
- [x] T004 Add `TestRunEvents_MergeCandidateResultPublishesNodeStatus` and
      `TestRunEvents_AfterStepResultPublishesNodeStatus`.
- [x] T005 Add `TestRunEvents_NilOrFailingPublisherDoesNotFail`: `EventPublisher == nil` and a
      publisher returning an error both leave `Reconcile` error-free.
- [x] T006 Run `go test ./internal/actor/run/ -run TestRunEvents -count=1` and record the intended
      RED failures (no `node_status`/`topology_changed` frames exist yet).

## Phase 2 — Workstream A: backend run events (GREEN)

- [x] T007 `run_actor.go`: add `topologyAddedNode`, `topologySnapshot`, `runEventTimestamp`,
      `publishNodeStateEvent` (always-present integer `epoch`, `prior_status`, RFC3339Nano `ts`,
      status+error dedupe) and `publishTopologyChangedEvent` (reason + `added[]`), both nil-safe and
      failure-swallowing.
- [x] T008 `run_actor.go`: add `topologyAdded`/`topologyEpoch` to `reconcilePlanResult` and capture
      the added `dynamic_worker` instances in the expansion branch.
- [x] T009 `run_actor.go`: wire publishes in `Reconcile` (planning-pass topology, per-dispatch
      `node_status` with `priorStatus` captured before mutation, enqueues-loop topology), always
      immediately after `a.mu.Unlock()` and before every early return.
- [x] T010 `run_actor.go`: wire `OnNodeEvent` (`recCopy`, `topologyTouched` before unlock) and
      `OnMergeCandidateResult` (`mRecCopy`, merge topology).
- [x] T011 `after_chain.go`: snapshot the host record and publish `node_status` after the unlock in
      both the failure and success branches of `OnAfterStepResult`.
- [x] T012 Re-run `go test ./internal/actor/run/ -run TestRunEvents -count=1` → green; then
      `go test ./internal/actor/run/... ./internal/server/... -count=1`.

## Phase 3 — Workstream B: `dagLayout.ts` (RED → GREEN)

- [x] T013 RED: extend `web/src/lib/dagLayout.spec.ts` with
      `dagLayout.ts — serialized_worker chain routing` (chain coordinator must not fan out to the
      merge; the merge attaches to the last slice; deterministic sink selection).
- [x] T014 RED: add `dagLayout.ts — source-aware edge state inference` covering an empty graph,
      start-node-only, unknown/empty status, `serialized_worker` tail, `dynamic_worker` tail and a
      mixed-kind graph; assert `inferEdgeStates(...).size === edges.length` and input immutability.
- [x] T015 Run `npx --prefix web vitest run src/lib/dagLayout.spec.ts` and confirm the intended RED
      failures (missing exports / coordinator fan-out).
- [x] T016 GREEN: implement `serializedTailByParent`, the tightened coordinator auto-attach and the
      external-dependent tail rewrite in `buildDagLayout`; add pure `edgeKindOf`, `inferEdgeState`,
      `inferEdgeStates`.
- [x] T017 Re-run the spec → green; assert the ten exported constants are untouched.

## Phase 4 — Workstream C: `LogTable.vue` + `NodeInlinePanel.vue`

- [x] T018 RED: extend `web/src/components/LogTable.spec.ts` with the real scroll-chain contract
      (`min-height: 0`, `--log-viewer-max-height` honoured, `custom-scroll` class, windowing still
      capped).
- [x] T019 RED: extend `web/src/components/NodeInlinePanel.spec.ts` with `refreshSeq` board-only
      refresh, no `listDecisions` for `worker`/`dynamic_worker`/`serialized_worker`,
      `decision_response` rendering `selected — text`, always-visible `interject-form`, `v-show` tab
      persistence and the `inline-refresh` control.
- [x] T020 Run both specs and confirm the intended RED failures.
- [x] T021 GREEN: `LogTable.vue` flex/min-height/max-height chain.
- [x] T022 GREEN: `NodeInlinePanel.vue` `refreshSeq` watcher + `scheduleBoardRefresh`, gated
      `maybeHydrateHostTrapCards`, `bubbleText` fix, `interject-form` moved inside the actions
      section, `custom-scroll`/flex CSS, `inline-refresh` button.
- [x] T023 Re-run both specs → green.

## Phase 5 — Workstream D: `DagCanvas.vue`

- [x] T024 RED: extend `web/src/components/DagCanvas.spec.ts` with polygon-only markers
      (`markers.length > 0`, `.dag-edges-static marker path` count `0`), `marker-end` on edges,
      `edge-kind-dynamic`/`edge-kind-serialized`/`edge-state-*` classes, `card-status-*` classes and
      the `dag-node-summary` 3-line summary.
- [x] T025 Run the spec and confirm the intended RED failures.
- [x] T026 GREEN: implement `<defs>` polygon markers, edge state/kind classes via the new helpers,
      per-card status class and compact summary; keep every `dag-*` testid and both SVG layers.
- [x] T027 Re-run the spec → green; verify `e0` still renders and no camera ref appears in the
      template.

## Phase 6 — Workstream E: `RunDetailView.vue`

- [x] T028 RED: extend `web/src/views/RunDetailView.spec.ts` with the full run-id header
      (`run-id-header`), the copy button (clipboard mock + missing-clipboard fallback, never throws),
      the 150 ms debounced single refresh for a WS burst, no `node-inspector-drawer` mount, and no
      `topics` argument on `connectWS`.
- [x] T029 Run the spec and confirm the intended RED failures.
- [x] T030 GREEN: `run_id` header + copy + style changes; remove the `NodeInspectorDrawer`
      import/mount; add `scheduleRunRefresh()` and the case A/B/C `handleWSEvent`; add
      `nodeRefreshSeqByAddr`/`nodeRefreshFor` wiring to the inline panel.
- [x] T031 Re-run the spec → green.

## Phase 7 — Workstream F: flake and legacy selectors

- [x] T032 RED/GREEN: rewrite the QC-009 ease test in `DagCanvas.spec.ts` against a manual
      `requestAnimationFrame` queue plus a stubbed `performance.now()`; assert the exact cubic-ease
      pan and a single camera commit.
- [x] T033 Migrate `web/src/__tests__/run-dag-ws.spec.ts` from `wait-for-confirmation` to
      `inline-wait-for-confirmation`, preserving the scenario.
- [x] T034 Migrate `web/src/__tests__/board-conversation.spec.ts` integration selectors from the
      drawer (`board-conversation`, `conversation-*`, `rerun-divider`, `board-stream`) to the
      `inline-*` panel, keeping every scenario meaningful.
- [x] T035 Run `npx --prefix web vitest run src/components/DagCanvas.spec.ts` five times in a row and
      record 5/5 green.

## Phase 8 — Verification and gate

- [x] T036 `go test ./internal/actor/run/... ./internal/server/... -count=1`.
- [x] T037 `npm --prefix web test -- --run`.
- [x] T038 `npm --prefix web run typecheck`.
- [x] T039 `go run ./scripts/build-webui.go` (last web-affecting step; `internal/webui/dist` is never
      hand-edited).
- [x] T040 `go test ./internal/webui/... ./cmd/... -count=1`, then read-only `git status`.
- [x] T041 `gofmt -l .` (touched files clean), `go vet ./...`, `go test ./... -count=1`.
- [x] T042 Audit the eight red lines and confirm `git status` lists only in-scope files; write the
      implementation summary artifact.

## Phase 9 — QC round 1 repairs

- [x] T043 QC-001 `RUN-EVENT-ERROR-DEDUPE`: RED test
      `TestRunEvents_ErrorOnlyTransitionPublishesNodeStatus` failed against the tautological
      `errMsg == rec.ErrorMessage` guard (2 events instead of 3). Fixed by threading the
      pre-transition error (`priorErr`) through `publishNodeStateEvent` at every call site
      (`Reconcile` dispatch loop, `OnNodeEvent`, `OnMergeCandidateResult`, both `after_chain.go`
      publishes); the guard now suppresses only when `priorStatus == status` **and**
      `priorErr == errMsg`.
- [x] T044 QC-002 `RUN-EVENT-ERROR-FIELD`: RED test "applies the live node error carried in the
      contract `error` field". `RunDetailView.handleWSEvent` now prefers `payload.error`, falls back
      to legacy `payload.error_message`, then keeps the rendered value.
- [x] T045 QC-003 `TOPOLOGY-REASON-CONTRACT`: `contracts/ws-run-events.md` declares all five emitted
      reasons (`dynamic_worker_expanded`, `serialized_worker_expanded`, `merge_candidate_enqueued`,
      `merge_candidate_result`, `node_event`), documents `reason` as an opaque refresh trigger, and
      `data-model.md` mirrors the union; `TestRunEvents_SerializedWorkerExpansionPublishesDeclaredReason`
      pins the serialized expansion to exactly one `topology_changed` with
      `serialized_worker.chain[slice-0|slice-1]` in `added[]`.
- [x] T046 QC-004 `RUN-EVENT-EPOCH-ZERO`: RED test "honours an explicit epoch 0 instead of treating it
      as missing". Epoch patching now distinguishes a missing/non-numeric field from an explicit
      numeric value, so `e0` is preserved.
- [x] T047 Re-ran the full ordered gate set after the repairs (backend, web 442 tests, QC-009 ×5,
      typecheck, dist rebuild, embed, `gofmt`/`go vet`/`go test ./...`).

## Phase 10 — QC round 2 repairs

- [x] T048 QC-003 `TOPOLOGY-REASON-CONTRACT`: re-verified that the active contract and data model
      declare the complete emitted reason set, and pinned the doc to the code with
      `TestTopologyChangedReasonsMatchTheDeclaredContract`, which parses the contract's
      "Declared reasons" table and fails when it drifts from the five `topologyReason*` constants.
      Drift was proven detectable by temporarily deleting a declared reason (RED) and restoring it.
- [x] T049 QC-005 `RUN-EVENT-ERROR-CLEAR`: a contract-shaped `node_status` frame (one carrying
      `prior_status` or a numeric `epoch`) now treats an omitted `error` as "cleared" and patches
      `error_message` to an empty string, while legacy partial frames still retain the cached text
      and an explicit `error`/`error_message` still wins. RED tests: FAILED → RUNNING without
      `error` clears the card text; an error-only clear (same status, new epoch, no `error`) clears
      it too; a legacy partial frame keeps it.
- [x] T050 QC-006 `DAG-EDGE-DUPLICATE-CLASSIFICATION`: `dagLayout.inferEdgeState` now implements the
      blueprint's canvas rules (done only when BOTH endpoints succeeded, failed for a failed source
      or a failed/fallback target, waiting for `WAITING_HUMAN`/`ARMED`, else pending, plus an
      orthogonal `running` inflow flag), and `DagCanvas.vue` paints exclusively from
      `inferEdgeStates` — the canvas-local rule set is deleted. `dagLayout.spec.ts` was rewritten to
      the reconciled rules (RED first: 7 failures) and `DagCanvas.spec.ts` gained a rendered
      assertion for the two formerly divergent cases.
- [x] T051 Re-ran the full ordered gate set after the round-2 repairs.

## Verification evidence (final run)

| Gate | Command | Result |
| --- | --- | --- |
| Backend | `go test ./internal/actor/run/... ./internal/server/... -count=1` | ok / ok |
| Web | `npm --prefix web test -- --run` | 26 files / 442 tests passed |
| QC-009 flake | `npx --prefix web vitest run src/components/DagCanvas.spec.ts` ×5 | 46/46 passed on all five consecutive runs |
| Types | `npm --prefix web run typecheck` | clean |
| Dist | `go run ./scripts/build-webui.go` | rebuilt from final `web/` sources |
| Embed | `go test ./internal/webui/... ./cmd/... -count=1` | ok / ok |
| Format/lint/build | `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` | clean / clean / pass |

Red-line audit (all intact): 10 `dagLayout` constants unchanged; `NodeInspectorDrawer.vue` still on
disk with its own passing spec; arrowheads are `<polygon>` inside `<marker>`; the epoch badge always
renders `e{epoch}` (including `e0`); panel tabs are `v-show`; the panel never calls `listDecisions`
for any node kind; the canvas template reads no camera ref (they live only in `defineExpose`); the
run view calls `connectWS(runId, { onEvent, onStatusChange })` with no `topics`.
