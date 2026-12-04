# Contract — `LogTable.vue`

## Props

```ts
withDefaults(defineProps<{
  lines: FormattedLogLine[]
  active?: boolean
  windowSize?: number
}>(), { active: true, windowSize: 300 })
```

## Root DOM

- Root element: `<div class="custom-scroll log-scroll" data-testid="node-log-viewer">`.
- A `<table class="log-table">` with `table-layout: fixed; width: 100%; border-collapse: collapse`
  and a sticky `<thead>`.
- `<colgroup>`: `col.log-col-prefix` (`prefixWidth` px, initial `220`), `col.log-col-tool`
  (`toolWidth` px, initial `110`), `col.log-col-message` (remainder).

## Rows

Exactly three `<td>` cells per row:

| Cell | Class | Test id | Style |
|------|-------|---------|-------|
| Source / Event | `.log-prefix` | `log-prefix` | `white-space: nowrap; overflow: hidden; text-overflow: ellipsis` |
| Tool | `.log-tool` | `log-tool` | `white-space: nowrap; overflow: hidden; text-overflow: ellipsis` |
| Message | `.log-message` | `log-message` | `white-space: pre-wrap; word-break: break-word` |

- Prefix text = `line.prefix`; tool text = `line.toolName ?? ''` (never split into per-character
  lines); message text = `line.text`.
- Each `<tr>` is keyed by `line.key`.
- Empty state text (when `lines.length === 0`): `No log events yet.`

## Windowing math

Let `N = lines.length`, `V = visibleCount` (initial `windowSize`), `S = windowSize`.

- `N <= S`: render all `N` rows, no banner.
- `N > S`: render the newest `min(V, N)` rows. If `V < N`, prepend one banner row:
  ```html
  <tr><td colspan="3">
    <button data-testid="log-load-older">Show older logs ({{ N - V }} hidden)</button>
  </td></tr>
  ```
- Clicking the banner: `V = min(V + 500, N)`.
- Invariant: `tbody tr count <= V + 1 <= N + 1`, and for the default window `<= 301` while
  `N = 2000`.

## Column resizers

- Two handles: `button`/`span` `.col-resizer` with
  `data-testid="log-col-resizer-prefix"` and `data-testid="log-col-resizer-tool"`, rendered inside
  the corresponding `<th>`.
- `pointerdown` records `startX = event.clientX` and the current width, whitelists pointer capture
  free window listeners (`pointermove` / `pointerup`), and calls `preventDefault` +
  `stopPropagation` so the canvas pan layer never starts a drag.
- `pointermove`: `width = max(80, startWidth + (event.clientX - startX))`; the matching `<col>`
  receives `style="width: <width>px"`.
- `pointerup`: remove both window listeners.
- `onUnmounted`: remove both window listeners and cancel any pending frame.
- `@media (max-width: 639px)`: hide `.col-resizer`, set `col { width: auto !important }`,
  `table-layout: auto`, and lay each row out as a two-line block — `prefix` + `tool` badge on line
  one, full-width wrapping message on line two.

## Auto-scroll

- `active === false` ⇒ never measure or mutate `scrollTop`, and never schedule a frame.
- The follower observes the **rendered tail**, not just `lines.length`: a
  `length : lastKey : lastTextLength` signature, so a growing open delta line (or a capped buffer
  whose length is pinned) still follows the bottom.
- `active === true` ⇒ coalesce into at most one `requestAnimationFrame` per frame; skip entirely
  while the user is `> 32px` away from the bottom (`scrollTop` is then never overwritten).
- The `active`/follow state is re-checked **inside** the frame callback, so a queued frame never
  scrolls after the table became inactive or after the operator scrolled away; flipping `active` to
  false cancels any pending frame.
- The host MUST deactivate an embedded table whenever a second table follows the same stream (the
  panel passes `active && !fullscreen`), so exactly one table owns the scroll position.

## Test ids summary

`node-log-viewer`, `log-load-older`, `log-col-resizer-prefix`, `log-col-resizer-tool`,
`log-prefix`, `log-tool`, `log-message`.
