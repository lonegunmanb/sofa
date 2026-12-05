# Contract — mobile run workspace

## Breakpoint
`window.matchMedia('(max-width: 767px)')`, feature-detected; absent matchMedia ⇒ desktop behavior.
Listener removed on unmount.

## Runs list
- `>= 768px`: 5-column table inside `.table-scroll-wrap { overflow-x: auto; }`.
- `< 768px`: one rounded card per run (`thead` hidden), row 1 = truncated clickable Run ID + status
  badge, row 2 = Namespace + compact timestamp, action row = primary `Inspect` and `更多 ▾` holding
  Pause (Planned), Pause (Immediate), Resume and Delete.

## Run workspace
- Desktop top bar keeps all controls; `< 768px` moves Pause/Resume/Delete into `操作 ▾`, replaces the
  deep-link input with a `🔗` copy button and makes the beacon rail one horizontally scrollable row.
- Node click on `< 768px` focuses the node on the canvas but does **not** expand the scaled card;
  instead it mounts:
  ```
  <Teleport to="body">
    <div data-testid="mobile-node-sheet" style="height: 78dvh">
      <header class="sheet-handle" />   <!-- tap toggles 78dvh <-> 94dvh -->
      <button aria-label="Close">✕</button>
      <NodeInlinePanel :run-id :node-addr />
    </div>
  </Teleport>
  ```
- Sheet rules: full width, `border-radius` top corners, `padding-bottom: calc(0.75rem + env(safe-area-inset-bottom))`,
  scrollable body, background `var(--bg-1)`, above canvas (`z-index`), `overscroll-behavior: contain`.

## Global viewport
`<meta name="viewport" content="width=device-width, initial-scale=1.0, viewport-fit=cover" />`,
`100dvh` shell height, safe-area variables, and 16px form controls under
`@media (max-width: 767px) and (hover: none)`.
