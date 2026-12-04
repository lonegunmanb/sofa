# Research: 076 Router Deep-Link + Deterministic Layout

## R1 — Why simplified Sugiyama instead of a force-directed layout?

A force layout is iterative and history-dependent: adding one node or expanding one card perturbs
the whole simulation, so cards visibly drift and re-settle on every status tick. Stage 6 requires the
opposite: the canvas is driven by a high-frequency WebSocket stream (`sofa.run.events`) and a single
`current_epoch` bump must never move a card.

A layered Sugiyama pipeline gives a closed-form, deterministic result:

1. Longest-path ranking fixes the left-to-right column of every node from `depends_on` alone.
2. Barycenter ordering minimizes crossings using only the previous column's final order.
3. Row stacking with fixed card sizes and gaps produces a total order of non-overlapping rectangles
   per column.

Consequences we rely on:

- **Stable geometry**: any visual-only field change leaves `x/y/w/h/rank` untouched, so
  `buildDagGeometryKey` can gate `O(V + E)` recomputation in `077`.
- **Testability**: no randomness, no timers, no simulation tolerance; assertions can be exact.
- **Predictability for humans**: the same run always renders identically across reloads and browsers.

Force layouts would additionally need physics parameters, collision resolution, and a settle
timeout — all unverifiable in a pure unit test.

## R2 — Why no DOM / Vue / `window` in `dagLayout.ts`?

- The module must be callable from a `computed`, a Web Worker, or a plain Node test with zero jsdom
  overhead. jsdom cannot measure real text or font metrics anyway, so any DOM-driven sizing would be
  both slower and less deterministic.
- Keeping the module pure means `dagLayout.spec.ts` runs in milliseconds and every invariant
  (zero overlap, port offset, column shift) is asserted on plain numbers.
- The only inputs are `NodeRunSummary[]`, `ReadonlySet<string>`, and a boolean — serializable,
  cacheable, and diffable.

## R3 — Why `URLSearchParams` is the single decode point?

`encodeURIComponent('dynamic_worker.s["01"]')` → `dynamic_worker.s%5B%2201%22%5D`. If the parser
decoded a second time, a malformed `%` sequence would throw `URIError`, and a legitimate address
containing `%` would be corrupted. `URLSearchParams.get('node')` already returns the decoded value,
so `parsePath` only trims it.

## R4 — Why `replaceState` for in-app focus, `pushState` for navigation?

Focusing a node is a view state change, not a location change. Using `replaceState` keeps the browser
back button meaningful (one entry per run, not one per node click) while still making the URL
copy-pasteable. Cross-view navigation (`/runs` → `/decisions`) still pushes history so Back works.

## R5 — Why a realm-singleton store for `currentHref`?

Vite HMR (and any `vi.resetModules()` call) re-executes the module. A module-local `let bound`
would not survive that, and a naive `window.addEventListener('popstate', …)` at module top level
would accumulate one listener per re-execution. Hosting `{ href, bound }` on `globalThis` under a
single key makes the reactive href shared and the listener registration idempotent.

## R6 — Why fold only `dynamic_worker` children?

`serialized_worker` slices form a chain, so collapsing a middle slice would break the causal order
(`slice[i]` depends on `slice[i-1]`). `dynamic_worker` children are siblings sharing one parent and
one downstream sink, so a compound summary node is semantically lossless: the parent still fans out
and the merge still fans in. `COMPOUND_THRESHOLD = 6` keeps small fan-outs legible without a summary
node.

## R7 — Why re-sink downstream dependents?

The persisted topology records `merge.main.depends_on = ['dynamic_worker.fanout']`. Drawing that edge
directly would leave the 13 parallel children dangling at the edge of the graph. Re-sinking the edge
onto every *visible* child (including the compound node) closes the fan-out/fan-in hourglass without
mutating backend state.

## R8 — Cycle tolerance

`depends_on` is generated from a validated plan and should be acyclic, but a partially persisted run
or a malformed fixture must never freeze the dashboard. The rank walk carries a `visiting` set and
returns `0` for a back-edge, which terminates in `O(V + E)` with finite ranks. `computeCausalSubgraph`
uses explicit visited sets for the same reason.
