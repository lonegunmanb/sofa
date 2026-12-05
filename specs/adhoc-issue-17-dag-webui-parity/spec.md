# Feature Specification: Run DAG WebUI parity (Issue #17)

**Feature Branch**: `adhoc-issue-17-dag-webui-parity`

**Created**: 2026-12-05

**Status**: Ready for implementation

**Input**: GitHub Issue #17 — the Run detail page's DAG canvas, node panel and live event feed fall
behind the backend's actual run semantics. Authoritative contract:
`docs/stage6/issue-17-dag-webui-parity-fix.md`.

## 1. Defects and user-visible outcomes

| # | Defect | User-visible outcome (acceptance) |
|---|--------|-----------------------------------|
| D1 | `RunActor` only publishes run-level events (2 `PublishEvent` call sites). Node transitions and dynamic topology changes never reach the browser until a manual reload. | While a Run stays `RUNNING`, node cards move `PENDING -> RUNNING -> SUCCEEDED` in place, and a `dynamic_worker` expansion makes the new slice cards appear, without reloading the page. |
| D2 | `dagLayout.ts` only special-cases `dynamic_worker` for compound folding/tail routing, so a node depending on a `serialized_worker` is drawn from the chain **coordinator** instead of the last slice. Edge styling classifies an edge by the target status alone. | A `serialized_worker` chain renders as one linear lane `coordinator -> s0 -> s1 -> s2 -> dependent`; edges are coloured/animated from **both** endpoints' resolved statuses and the source block kind (green dashed fan-out, orange solid serialized chain). |
| D3 | `LogTable.vue` / `NodeInlinePanel.vue` do not form a real flex scroll chain: every ancestor keeps `min-height:auto`, so the log viewer grows the page instead of scrolling internally. | The node panel fills its docked height, the log table scrolls inside it, and the page never grows because of logs. |
| D4 | `NodeInlinePanel` re-reads the whole board only on selection change, the interject form is buried behind a tab, and a `decision_response` bubble renders only the selected option (swallowing `text`). | A `refreshSeq` bump refreshes only the board projection (de-bounced), the interject form is always visible, and a human reply shows `selected — text`. |
| D5 | `DagCanvas.vue` has no arrow markers, no per-card status class, no compact summary, and its edge state is derived only from `edgeTargetStatus`. | Edges carry arrow heads and state classes (solid/dashed, running flow), and every card carries a status class plus a 3-line compact summary; folded/expanded/compound/zoom controls keep working. |
| D6 | `RunDetailView` truncates the run id to 16rem with no copy affordance, its live feed refetches unstably on event bursts, and it mounts the now-superseded `NodeInspectorDrawer`. | The header shows the full run id with a working copy button, WS bursts cause at most one debounced refresh, and node selection opens the inline panel only. |

Cross-cutting flake: `DagCanvas.spec.ts` (QC-009) depends on real-clock `requestAnimationFrame`, so
it flakes; legacy selectors (`wait-for-confirmation`) target pre-parity DOM.

## 2. Non-functional requirements — the eight red lines

Restated from blueprint §2.2 and binding on the implementation:

1. **NFR-1** The ten exported layout constants in `web/src/lib/dagLayout.ts`
   (`CARD_COLLAPSED_W`, `CARD_COLLAPSED_H`, `CARD_EXPANDED_W`, `CARD_EXPANDED_H`, `PORT_OFFSET_Y`,
   `RANK_GAP_X`, `NODE_GAP_Y`, `PADDING_LEFT`, `PADDING_TOP`, `COMPOUND_THRESHOLD`) MUST NOT be
   renamed, retyped, reordered or re-valued.
2. **NFR-2** `web/src/components/NodeInspectorDrawer.vue` MUST NOT be deleted, and its own spec MUST
   keep passing. Only the import/mount in `RunDetailView.vue` is removed.
3. **NFR-3** SVG arrow markers use `<polygon>` only. `<path>` inside `<marker>` would be counted by
   the `QC-001` guard over `.dag-edges-static path`.
4. **NFR-4** The epoch badge always renders `e{epoch}`, including `e0`.
5. **NFR-5** `NodeInlinePanel` tab panes stay `v-show`, never `v-if` (state and scroll positions must
   survive tab switches).
6. **NFR-6** `listDecisions` MUST NEVER be called for `worker` / `dynamic_worker` /
   `serialized_worker` nodes.
7. **NFR-7** The `DagCanvas` template MUST NEVER read the non-reactive camera refs (`panX`, `panY`,
   `zoom`, `lodFar`, `isInteracting`, `animatingCamera`); `QC-006` guards this.
8. **NFR-8** `RunDetailView` MUST NEVER pass a `topics` filter to `connectWS`: the run page needs the
   run feed *and* the node log feed.

Additional invariants:

- **NFR-9 (backend locking)** `PublishEvent` is never called while `a.mu` is held. Snapshots are
  copied and topology flags computed before `a.mu.Unlock()`, then published immediately after the
  unlock and **before** any `if !shouldReconcile { return }` early return.
- **NFR-10 (backend resilience)** A failing or nil `EventPublisher` is logged and swallowed: it can
  never fail a reconcile, and a `nil` publisher means zero behaviour change.
- **NFR-11 (purity)** New `dagLayout.ts` helpers are pure (no input mutation), cycle-safe via a
  visited set, and deterministic in ordering.

## 3. Frozen contracts

- The existing `sofa.run.events` WS topic payload contract for run-level events is unchanged
  (`run_id`, `namespace`, `status`, `error_message`, `updated_at`).
- Two new `kind` values are added: `node_status` and `topology_changed`
  (see `contracts/ws-run-events.md` and `data-model.md`).
- `EventPublisher`, `PubSubName`, `EventsTopic` options are unchanged.

## 4. Out of scope

- Decision-card widgets, `DecisionCardItem.vue`, `api/types.ts`, `api/client.ts`,
  `DecisionsView.vue`, `router.ts` (owned concurrently by slice 001-081a).
- Stage 7 relay/outbox transport (`internal/actor/relay/**`), server hub changes
  (`internal/server/**`), protocol changes (`internal/protocol/**`).
- Any new REST endpoint; the run graph keeps using `getRun`.
- Re-designing the DAG canvas (pan/zoom/LOD/minimap behaviour is preserved as-is).
