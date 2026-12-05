# Implementation Plan: Issue #17 Run DAG WebUI parity

**Spec**: `spec.md` · **Research**: `research.md` · **Wire contract**:
`contracts/ws-run-events.md` · **Types**: `data-model.md`

## 1. File-by-file change map

### Workstream A — backend run events (3 files)

| File | Change |
|------|--------|
| `internal/actor/run/run_actor.go` | Add `topologyAddedNode`, `topologySnapshot`, `publishNodeStateEvent`, `publishTopologyChangedEvent` + `runEventTimestamp` next to `syncOperatorAndEvents`. Add `topologyAdded`/`topologyEpoch` to `reconcilePlanResult` and fill them in the `dynamic_worker` expansion branch. Wire publishes into `Reconcile` (planning pass, dispatch loop, enqueues loop), `OnNodeEvent`, `OnMergeCandidateResult`. |
| `internal/actor/run/after_chain.go` | Snapshot the host record and publish `node_status` after the unlock in both the failure and success branches of `OnAfterStepResult`. |
| `internal/actor/run/run_events_test.go` (**new**) | `package run_test`; A4(a)–(f) black-box tests over `fakeEventPublisher`. |

No new `EventPublisher` method, no `types.go` edit, no server edit.

### Workstream B — `web/src/lib/dagLayout.ts`

- `serializedTailByParent` map (explicit optional `slices` order, else deterministic sink), tightened
  coordinator auto-attach for `serialized_worker` children that already declare a dependency, and a
  post-closure rewrite of external dependents to the chain tail.
- Pure `edgeKindOf`, `inferEdgeState`, `inferEdgeStates` exports. `inferEdgeState` returns
  `{ state, running }` and is the **single production classifier**: the canvas maps its result onto
  the `edge-*` classes, so no second rule set exists for the DAG to drift from.
- The ten exported constants are byte-identical (NFR-1).

### Workstream C — `LogTable.vue` + `NodeInlinePanel.vue`

| File | Change |
|------|--------|
| `web/src/components/LogTable.vue` | `.log-viewer` becomes a real flex child (`flex:1 1 auto; min-height:0; max-height: var(--log-viewer-max-height, 420px); overflow:auto`). Virtualisation, follow behaviour, resizable columns and every `log-*` testid preserved. |
| `web/src/components/NodeInlinePanel.vue` | `refreshSeq` prop + watcher → `scheduleBoardRefresh()`; bounded `listDecisions` hydration gated on `WAITING_HUMAN` + no pending card + non-worker kind (NFR-6); `bubbleText` renders `selected — text`; `interject-form` moved inside the always-visible actions section; `.custom-scroll` + full flex/min-height chain; tabs stay `v-show` (NFR-5); new `inline-refresh` button. |

### Workstream D — `web/src/components/DagCanvas.vue`

- `<defs>` with `<polygon>` arrow markers in the static SVG (NFR-3), `marker-end` on both layers.
- Edge state classes come from `dagLayout.inferEdgeStates` (both endpoints resolved against live
  node statuses): `edge-pending`, `edge-waiting`, `edge-done`, `edge-failed`, and
  `edge-running-flow` on the active layer. Kind routing (`edge-kind-dynamic` green dashed,
  `edge-kind-serialized` orange solid) comes from `edgeKindOf`.
- Per-card `card-status-${status}` class and a compact 3-line `dag-node-summary`; epoch badge always
  `e{epoch}` (NFR-4). No camera ref in the template (NFR-7).

### Workstream E — `web/src/views/RunDetailView.vue`

- Full `run_id` (`data-testid="run-id-header"`) + `copy-run-id` button with
  `navigator.clipboard` fallback that never throws; remove the desktop 16rem clamp.
- Remove `NodeInspectorDrawer` import/mount (file untouched, NFR-2); card focus opens the inline
  panel only.
- `scheduleRunRefresh()` 150 ms tail debounce with timer cleanup on unmount/runId change;
  `handleWSEvent` case A (node_status patch), case B (unknown node / topology ⇒ schedule refresh),
  case C (run-level ⇒ schedule refresh). No `topics` (NFR-8).

### Workstream F — flaky spec + legacy selectors

| File | Change |
|------|--------|
| `web/src/components/DagCanvas.spec.ts` | QC-009 rewritten against a manual rAF queue + stubbed `performance.now()`; new tests for markers/edge classes/summary/status class. |
| `web/src/__tests__/run-dag-ws.spec.ts` | `wait-for-confirmation` → `inline-wait-for-confirmation`. |
| `web/src/__tests__/board-conversation.spec.ts` | Integrations migrated from drawer selectors to `inline-*` selectors without losing a scenario. |
| `web/src/views/RunDetailView.spec.ts` | New run-id/copy/debounce/drawer-removal tests. |

## 2. Run-event contract summary

Two new `kind` values on `sofa.run.events`, both always carrying `run_id`, `epoch` (plain int, `0`
included) and `ts` (RFC3339Nano UTC):

- `node_status`: `node_addr` (plan form), `node_id?`, `block_kind`, `status`, `prior_status`,
  `error?`. Deduped when the status and error did not change.
- `topology_changed`: `reason`, `added[]` of `{node_addr, node_id?, kind, parent?}`.

Full field tables: `contracts/ws-run-events.md`.

## 3. Test matrix — which test proves which fix

| Fix | Test file | Test |
|-----|-----------|------|
| D1 node transitions | `internal/actor/run/run_events_test.go` | `TestRunEvents_NodeStatusPublishedExactlyOnce` (exact count 1 + dedupe), `TestRunEvents_ReconcilePublishesAfterUnlock` (queued→running, running→failed, re-entrant publisher), `TestRunEvents_MergeCandidateResultPublishesNodeStatus`, `TestRunEvents_AfterStepResultPublishesNodeStatus`, `TestRunEvents_NilOrFailingPublisherDoesNotFail` |
| D1 topology | same | `TestRunEvents_DynamicWorkerExpansionPublishesTopologyOnce` |
| D2 serialized routing | `web/src/lib/dagLayout.spec.ts` | `dagLayout.ts — serialized_worker chain routing` |
| D2 edge state | `web/src/lib/dagLayout.spec.ts` | `dagLayout.ts — source-aware edge state inference` (empty graph, start-node-only, unknown status, serialized tail, dynamic tail, mixed kinds) |
| D3 scroll chain | `web/src/components/LogTable.spec.ts` | flex/min-height/`--log-viewer-max-height` assertions; existing windowing tests stay green |
| D4 refresh/bubble/forms | `web/src/components/NodeInlinePanel.spec.ts` | `refreshSeq` board-only refresh, `listDecisions` gate for worker kinds, `decision_response` text, always-visible interject form, `v-show` tabs |
| D5 markers/cards | `web/src/components/DagCanvas.spec.ts` | polygon markers, edge-kind/state classes, `card-status-*`, `dag-node-summary`, `e0` |
| D6 run id/copy/debounce | `web/src/views/RunDetailView.spec.ts` | full id + clipboard fallback, one refresh per burst, no drawer mount |
| F1 legacy selector | `web/src/__tests__/run-dag-ws.spec.ts` | migrated assertion |
| F2 board selectors | `web/src/__tests__/board-conversation.spec.ts` | migrated scenario |
| F3 QC-009 flake | `web/src/components/DagCanvas.spec.ts` | deterministic ease over a manual rAF queue |

## 4. Verification order

1. `npm --prefix web ci` (already done: `web/node_modules` was absent).
2. RED: add backend tests → `go test ./internal/actor/run/ -run TestRunEvents -count=1` must fail for
   the intended reason; add web tests → the targeted vitest files must fail.
3. GREEN: implement A → F per workstream, re-running the targeted suite after each.
4. `go test ./internal/actor/run/... ./internal/server/... -count=1`
5. `npm --prefix web test -- --run`; then five consecutive
   `npx --prefix web vitest run src/components/DagCanvas.spec.ts`.
6. `npm --prefix web run typecheck`
7. `go run ./scripts/build-webui.go` (**last** web-affecting step).
8. `go test ./internal/webui/... ./cmd/... -count=1`, then read-only `git status`.
9. Final gates: `gofmt -l .` (only touched files must be clean), `go vet ./...`,
   `go test ./... -count=1`.

## 5. Risk register

| Risk | Mitigation |
|------|-----------|
| Publishing under `a.mu` deadlocks the re-entrant fake publisher | Snapshot before unlock; publish after; test (b) uses a publisher that calls back into the actor read-only |
| Extra frames break existing event assertions in `run_test.go` | New frames always carry `kind`; existing assertions look at run-level maps without `kind`, and the new frames are filtered by kind in the new tests |
| Serialized tail rewrite breaks compound folding | Rewrite runs after `visibleChildrenByParent` closure and skips same-group children |
| `marker-end` refs break the static-path equality assertion (QC-001) | Markers use `<polygon>`; edge `d` attributes are unchanged |
| Camera refs leak into the template (QC-006) | Only status/edge-state derived bindings are added |
