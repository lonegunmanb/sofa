# Research: DAG inline compact terminal

**Feature**: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/`

## R1 — Why `.log-table { display: flex }` must be deleted

A `<table>` with `display: flex` stops being a table box: `colgroup`/`col` widths are ignored, the
`<thead>` participates in the flex column and can overlap the first row, and the `table-layout:
fixed` algorithm no longer applies. The blueprint therefore removes the rule instead of patching
around it. Compact mode is instead expressed as `.log-viewer.is-compact .log-table { display: block }`
so `<tbody>/<tr>` become blocks; the semantic table elements remain in the DOM, which keeps every
existing `table.log-table` / `tbody` / `tr.log-row` / `td[data-testid=...]` selector valid.

## R2 — Why an identity cursor replaces `liveCursor`

`RunDetailView` keeps a per-node `shallowReactive` bucket and, past `LIVE_LOG_LIMIT = 2000`, runs
`bucket.splice(0, bucket.length - 2000)`. An index cursor equal to `items.length` then always
equals `2000`, so `items.slice(2000)` is permanently `[]`. Every WS frame constructs a fresh
`LogEvent` object (`logEventFromWSEvent`), so the previously consumed object keeps its identity in
the bucket. Scanning from the tail for that exact reference is `O(new frames)` (normally 1 step) and
survives unbounded splicing. Formatted lines are already deduplicated by `extraKeys`.

## R3 — Follow state machine and the burst race

The defect: a burst grows `scrollHeight` and fires a passive `scroll` before the scheduled rAF runs.
At that moment `scrollTop` has not moved yet, so `distance > 32` and the old handler disabled
`follow`. The fix tracks `lastScrollTop`/`lastScrollHeight`: if content grew while `scrollTop` did
not decrease, the table is still following, so a new frame is scheduled instead of pausing. Any real
upward move (distance > threshold, `scrollTop < lastScrollTop` or height unchanged) pauses and
cancels the queued frame. `flush: 'post'` makes both watchers observe the post-render row/wrap
heights.

## R4 — jsdom layout assertions

jsdom always reports `scrollHeight = clientHeight = 0`. Existing tests patch the element after
mount, which is enough for tail-growth tests but not for mount-at-bottom. For the mount assertion
the test temporarily defines `scrollHeight`/`clientHeight` getters on `HTMLElement.prototype` for
the duration of the mount, then restores the descriptors.

## R5 — Reading SFC source in specs

`web/tsconfig.json` sets `types: ["vitest/globals"]` and the repo ships no `@types/node`;
`import { readFileSync } from 'node:fs'` fails `npm run typecheck`. The established repo pattern is
Vite's `import.meta.glob('./X.vue', { query: '?raw', ... })`, already used by `LogTable.spec.ts` and
`dagLayout.spec.ts`. This slice reuses that pattern to read `LogTable.vue` / `NodeInlinePanel.vue`
and assert the CSS invariants; the assertions — not the file-reading mechanism — are the contract.

## R6 — Module address segmentation

Addresses are dotted paths where brackets may contain dots (`implement_slices[108-node-actor]`,
`files["cmd/sofa/main.go"]`). Splitting at the last `.` truncates these keys and invents a
`modulePrefix` for top-level kinds. `splitAddressSegments` only splits `.` at bracket depth 0 and
quote depth 0 (with backslash escapes), `labelOf` takes the last segment, and `prefixOf` consumes
only leading consecutive `module`, `<name>` pairs. Non-module top-levels therefore return `''`.

## R7 — Why `expandedRevisions` belongs in `v-memo`

`DagCanvas` memoizes each card on geometry/status/expanded flags. A live frame only bumps
`liveLogSeqByNode`/`nodeRefreshSeqByAddr` in the parent, so without a memo key the expanded slot
never re-renders. Adding `expandedRevisionOf(item.id)` — `0` for collapsed cards, the summed
revision for expanded ones — releases exactly the affected card while keeping camera pan/zoom
(QC-006) free of vector re-computation because the prop is stable during camera moves.

## R8 — Stale test literal

`dagLayout.spec.ts` asserted `shift === 198` (= `456 - 258`). With the approved `640` width the
derived value is `382`; the assertion stays derived-from-constants in intent but must be updated to
match the new constant. No other numeric expectation depends on the expanded size.
