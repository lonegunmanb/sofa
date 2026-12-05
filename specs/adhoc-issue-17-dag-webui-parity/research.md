# Research: Issue #17 Run DAG WebUI parity

## R1 — Where does `RunActor` publish today, and what does the hub already understand?

- `run_actor.go` has exactly two `PublishEvent` call sites: `syncOperatorAndEvents` (run-level frame,
  no `kind`) and the terminal-run publisher. There is no node-status or topology publisher.
- `internal/server/ws_hub.go` `HandlePubSubEvent` already decodes `kind`, `run_id`, `node_addr`,
  `epoch`, `status`, `timestamp`, `updated_at` from any raw pubsub payload and maps
  `kind -> WSEvent.type`. **Therefore no server change is needed** — which matches the write-scope
  lock that forbids `internal/server/**`.
- Decision: publish two new `kind` values on the existing topic. Do not touch `internal/server`.

## R2 — Lock discipline inside `RunActor`

- Every mutating RPC takes `a.mu.Lock()`, loads state, mutates, calls `saveStateLocked`, then
  `a.mu.Unlock()`. `PublishEvent` is a network call, so publishing under the lock would serialise the
  whole actor behind the pubsub RPC (and deadlock a fake publisher that re-enters the actor).
- The existing code already follows this pattern for `syncOperatorAndEvents`, but several paths
  `return` early right after the unlock (`if a.opts.ClientProvider != nil && shouldReconcile`, terminal
  reminder teardown, `if failedRun`). Publishing must therefore sit **immediately after the unlock**
  and before those branches, otherwise live node updates would be skipped exactly when the run is
  healthy.
- Decision: snapshot the record (`recCopy := *rec`) and compute the topology flag before the unlock;
  publish right after it.

## R3 — Why `Address` and not `CanonicalAddress` for `node_addr`?

- `nodeStateRecord.Address` is built as `fmt.Sprintf("%s[%s]", parent.Address, dynamicKey)` for
  instances (plan address form `name[index]`), while `CanonicalAddress` is the internal actor key
  (which can differ for module-scoped nodes).
- `RunDetailView` matches events with `n.canonical_address === nodeAddr || n.address === nodeAddr` and
  `NodeRunSummary.address` is the plan address (`summary.Address = inst.Address`). Using `Address`
  keeps the frame wire-compatible with the rendered graph and with the issue's wording ("plan address
  form").
- Decision: `node_addr = rec.Address`, fallback `rec.CanonicalAddress`; also emit `node_id` with the
  canonical address when it is non-empty.

## R4 — Epoch `0` must survive JSON

- `merge` nodes start at `current_epoch = 0`, and the canvas contract requires the badge `e0`
  (NFR-4). `omitempty` on an integer drops `0`, so the field is a plain `int64` in a
  `map[string]any` (never omitted) and the TS reader keeps `0` (`nextEpoch > 0 ? … : n.current_epoch`
  is only for *patch* decisions, the badge always prints the stored number).
- Decision: always include `epoch`; consumers never treat `0` as "missing" when rendering.

## R5 — `serialized_worker` tail routing in `dagLayout`

- `buildDagLayout` special-cases only `parent.kind === 'dynamic_worker'` when collecting
  `childrenByParent`/`visibleChildrenByParent`. Downstream nodes depending on a
  `serialized_worker` therefore attach to the coordinator card, painting a fan-out that does not
  exist.
- `NodeRunSummary` has no `slices` field, so the blueprint's "explicit declaration order" branch
  cannot be relied on. The sink heuristic (a child no sibling depends on; last by `compareIds`) is
  sufficient and deterministic. A defensive optional `slices` lookup is kept for future plan payloads
  but is not required for correctness.
- Every `serialized_worker` slice after index 0 already depends on its predecessor, so auto-attaching
  the coordinator to slices with a non-empty `depends_on` would add a bogus cross-column edge; the
  auto-attach is tightened accordingly.
- Decision: build `serializedTailByParent`, tighten auto-attach, rewrite external dependents to the
  tail (post fan-out/fan-in closure, so compound folding still works), never touch the ten exported
  constants.

## R6 — Edge state must read both endpoints

- `DagCanvas.vue` currently splits layers by `edgeTargetStatus(edge) !== 'RUNNING'` only. A merged
  chain whose target already succeeded is still drawn as an idle line even though the whole path is
  complete, and a failing source is invisible.
- Decision: classify in `dagLayout.ts` (pure, unit-testable) from `sourceStatus` **and**
  `targetStatus`, and keep the layer split keyed on `animated` so the QC-001 expectation
  ("static layer has no `.edge-running-flow`") is preserved.

## R7 — SVG markers without breaking QC-001

- QC-001 asserts `.dag-edges-static path` equals the layout edge paths exactly. A marker drawn with
  `<path>` inside `<defs>` is also a `<path>` descendant of the static `<svg>` and would break the
  count (and the equality assertion).
- Decision: `<marker>` children are `<polygon>` only (NFR-3); markers live inside the static SVG's
  `<defs>`, and every edge path gets `marker-end`.

## R8 — Camera refs must stay out of the template

- `panX`, `panY`, `zoom`, `lodFar`, `isInteracting`, `animatingCamera` are deliberately non-reactive:
  the camera is committed inside a single `requestAnimationFrame` job and applied to the DOM
  imperatively (`publishCamera`). Reading them in the template would re-introduce a render per frame
  and fail QC-006.
- Decision: only add class/text bindings derived from `statusOf`/`epochOf`/`edge state`, never from
  camera refs.

## R9 — `RunDetailView` live refresh

- Today every `sofa.run.events` frame either patches one node or calls `loadRun()` immediately; a
  burst of frames therefore triggers a refetch storm. `topology_changed` has no node to patch.
- Decision: patch `node_status` in place when the node exists, otherwise schedule
  `scheduleRunRefresh()` (150 ms tail debounce, cleared on unmount/runId change). Never pass `topics`
  (NFR-8) — the byte-exact URL is part of the published WS contract.

## R10 — Flaky QC-009 test

- The test relies on the real `requestAnimationFrame` clock, so the ease progress (`16 ms` of a
  `380 ms` animation) races with the event loop.
- Decision: stub `performance.now()` with a controllable clock and install a manual rAF queue, then
  drive exactly one frame. The expected pan becomes deterministic:
  `160 + (targetPanX - 160) * (1 - (1 - 16/380)^3)`.
