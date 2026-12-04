# Tasks: 076 Web UI `?node=` Router + `dagLayout` Engine

Legend: every story lists RED (failing test) tasks before GREEN (implementation) tasks.
Status: `[ ]` pending, `[x]` done.

## Story 1 — Router deep-link parsing (`web/src/router.ts`)

- [x] T1.1 RED: `web/src/router.spec.ts` — node query parses into `runId + nodeAddr` (plain address).
- [x] T1.2 RED: `web/src/router.spec.ts` — percent-encoded quoted address decodes exactly once.
- [x] T1.3 RED: `web/src/router.spec.ts` — legacy single-argument routes unchanged, no `nodeAddr`.
- [x] T1.4 Confirm RED: `npm test -- --run src/router.spec.ts` fails before implementation.
- [x] T1.5 GREEN: `parsePath(pathname, search = '')` + `nodeAddr` field.

## Story 2 — Router focus mutation, share URL, popstate reactivity

- [x] T2.1 RED: `replaceRunNodeQuery` rewrites the address bar via `replaceState` without growing
      `history.length`, and updates `currentRoute.value.nodeAddr`.
- [x] T2.2 RED: blank / whitespace address clears `?node=`.
- [x] T2.3 RED: `popstate` after `pushState` resynchronizes `currentRoute`.
- [x] T2.4 RED: `buildRunNodeShareUrl` is absolute and omits the query for a blank address.
- [x] T2.5 GREEN: realm-singleton `currentHref`, `navigateTo`, `replaceRunNodeQuery`,
      `buildRunNodeShareUrl`, single `popstate` binding.
- [x] T2.6 REFACTOR: legacy `src/__tests__/waiting-human-contract.spec.ts` still green.

## Story 3 — Fan-out compound fold / unfold (`web/src/lib/dagLayout.ts`)

- [x] T3.1 RED: `web/src/lib/dagLayout.spec.ts` — 1 parent + 11 `SUCCEEDED` + 1 `RUNNING` +
      1 `FAILED` + `merge`; default folds into one compound node labelled `11`/`已完成`.
- [x] T3.2 RED: `RUNNING`/`FAILED` children stay independent; all three visible children feed
      `merge`; the raw `merge -> parent` edge is gone.
- [x] T3.3 RED: `unfoldSucceededGroups = true` shows all 13 children, no compound node.
- [x] T3.4 RED: children auto-link to the parent when `depends_on` omits it
      (`parent_dynamic_addr` and bracket-base paths).
- [x] T3.5 Confirm RED: `npm test -- --run src/lib/dagLayout.spec.ts` fails before implementation.
- [x] T3.6 GREEN: dynamic-child detection, parent injection, fold, re-sink, rank, ordering, columns,
      rows, edges, world bounds.

## Story 4 — Zero overlap under multi-card expansion

- [x] T4.1 RED: two expanded nodes in one column + one in the left column ⇒ every box pair disjoint.
- [x] T4.2 RED: the column right of an expanded column shifts by exactly `198`.
- [x] T4.3 RED: `sy - src.y === 44` and `ty - dst.y === 44` before and after expansion.
- [x] T4.4 GREEN: per-column width switch and cumulative `rankX`.

## Story 5 — Causal subgraph, geometry key, cycle tolerance, determinism

- [x] T5.1 RED: `computeCausalSubgraph` returns transitive ancestors + descendants and excludes a
      sibling parallel branch.
- [x] T5.2 RED: `buildDagGeometryKey` stable under `current_epoch`/`work_branch`/`commit_sha`/
      `error_message` and non-`SUCCEEDED` status churn; changes on structural edits.
- [x] T5.3 RED: cycle `a -> b -> a` terminates; longest-path ranks; monotonic `rankGuides` x;
      `worldWidth/worldHeight` strictly bound every box.
- [x] T5.4 RED: shuffled input yields identical coordinates and key.
- [x] T5.5 GREEN: `buildDagGeometryKey`, `computeCausalSubgraph` (`O(V + E)` adjacency maps).

## Story 6 — Gates

- [x] T6.1 `cd web && npm test -- --run` — all frontend specs green.
- [x] T6.2 `cd web && npm run typecheck` — clean.
- [x] T6.3 `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` — clean (repo-wide gate).
- [x] T6.4 Confirm only the four code files + this spec directory changed.

## RED → GREEN evidence log

| Gate | RED (before implementation) | GREEN (after) |
| --- | --- | --- |
| `src/router.spec.ts` | `Test Files 1 failed`, `Tests 10 failed \| 3 passed` — missing exports `replaceRunNodeQuery` / `buildRunNodeShareUrl` and `nodeAddr` absent from `parsePath` results. | `Tests 13 passed (13)` |
| `src/lib/dagLayout.spec.ts` | `Failed to resolve import "./dagLayout" from "src/lib/dagLayout.spec.ts". Does the file exist?` — whole file failed to collect. | `Tests 18 passed (18)` |
| `npm test -- --run` (repo-wide) | n/a (RED is per-file) | `Test Files 12 passed (12)`, `Tests 116 passed (116)` |
| `npm run typecheck` | `TS2307 Cannot find module 'node:fs'` / `TS2591 Cannot find name 'process'` in the first `dagLayout.spec.ts` draft (source-shape assertion) | exit 0 — replaced Node builtins with Vite `?raw` import |
| `gofmt -l .` | n/a | no output |
| `go vet ./...` | n/a | exit 0 |
| `go test ./... -count=1` | n/a | all packages ok |

Note on T5.5: the `O(V + E)` shape is guarded by a source-shape assertion inside
`dagLayout.spec.ts` (imports `./dagLayout.ts?raw`, asserts the body builds
`depsById` / `dependentsById` in one pass and contains no `.includes(` scan in the walk).

## QC round 1 — accepted blocker repairs

- [x] QC-001 R1: barycenter restricted to `depRank === r - 1` (`web/src/lib/dagLayout.ts`);
      `contracts/dag-layout.md` §7 and `data-model.md` aligned to the blueprint's
      "immediately preceding column"; mixed-rank fixture
      `a,b,c / u(a),v(c) / x(v,a),y(u,c)` asserts rank 2 orders `[y, x]`.
- [x] QC-002 R1: downward causal walk uses an independent `downVisited` set; cycle fixture
      `focus -> ancestor -> focus` + `ancestor -> tail` returns all three node ids and all
      three edge keys while sibling-branch exclusion stays green.
- [x] QC-003 R1: `web/src/router.spec.ts` seeds `window.location` with `/runs/run-3?node=worker.a`
      before a `vi.resetModules()` + dynamic `import('./router')`, asserting the initial
      address-bar deep link (plus the no-query seed); `web/src/lib/dagLayout.spec.ts` covers the
      fold cutoff at exactly 6 (no fold) vs 7 (one compound labelled `7`/`已完成`) and an
      expanded `SUCCEEDED` child remaining a real `CARD_EXPANDED_W` card excluded from the fold.

Regression proof (fix temporarily reverted, then restored):

| New test | Against old code | Against fixed code |
| --- | --- | --- |
| mixed-rank barycenter | `expected [ 'x', 'y' ] to deeply equal [ 'y', 'x' ]` | pass |
| cycle with outgoing tail | `expected [ 'cycle.ancestor', 'cycle.focus' ] to deeply equal [ 'cycle.ancestor', …(2) ]` | pass |
| initial address-bar deep link | `expected { name: 'runs' } to deeply equal { name: 'run-detail', …(2) }` | pass |

Post-repair gates: `npm test -- --run` → 12 files / 123 tests passed; `npm run typecheck` → exit 0;
`gofmt -l .` empty; `go vet ./...` exit 0; `go test ./... -count=1` all green.
