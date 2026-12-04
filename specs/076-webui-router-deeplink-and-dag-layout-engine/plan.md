# Implementation Plan: 076 Web UI `?node=` Router + `dagLayout` Engine

**Blueprint**: `docs/stage6/076-webui-router-deeplink-and-dag-layout-engine.md`

## Technical Context

- **Frontend stack**: Vue 3.5 + TypeScript 5.7 + Vite 6 + Vitest 3 (jsdom, globals enabled).
- **Touched files**: exactly four code files plus this spec directory.
  - `web/src/router.ts` (extend)
  - `web/src/router.spec.ts` (new, colocated)
  - `web/src/lib/dagLayout.ts` (new)
  - `web/src/lib/dagLayout.spec.ts` (new, colocated)
- **New dependencies**: none.
- **Test tier**: Tier 1 pure frontend unit tests (`npm test -- --run`); no backend gate changes.

## Path decision

The task brief mentions `web/src/utils/dagLayout.ts`, but blueprint §2 and
`run-ui-dag-and-vars-design.md` §3.1 both mandate `web/src/lib/dagLayout.ts`. This plan follows the
blueprint: only `web/src/lib/dagLayout.ts` is created. No `src/utils/` directory and no re-export
shim.

## Constitution Check

| Principle | Check |
|---|---|
| I. Spec-first delivery | `spec.md`, `plan.md`, `data-model.md`, `contracts/`, `research.md`, `quickstart.md`, `tasks.md` authored before code. |
| II. Strict TDD | Both new spec files are written and observed failing before implementation; every `tasks.md` story lists RED before GREEN. |
| III. Pure core / real boundaries | `dagLayout.ts` is a pure function module with zero DOM/Vue/network coupling; `router.ts` isolates the only side effects (`history`, `location`) behind `typeof window` guards. |
| IV. Runtime enforcement over prompts | N/A — no safety gate, permission, or QC decision is touched. |
| V. Single-node/distributed parity | N/A — presentation-only slice. |
| VI. Research-first / surgical sizing | Four files, two independent pure modules; no `golden` capability is re-implemented (frontend-only). |
| Frontend sandbox rule | No renderer of untrusted HTML is added or modified. |
| Anti-monolith | Router deep-link and layout geometry are independently testable; each file is a single responsibility. |
| No golden re-implementation | N/A (no Go/HCL code edited). |
| Pure-function/no-DOM constraint | `dagLayout.ts` imports only `type { NodeRunSummary, NodeStatus }`; enforced by review and by the absence of `window`/`document`/`vue` imports. |

## Work breakdown

1. **Router (`web/src/router.ts`)**
   - Keep `RouteName`/`ParsedRoute` and add `nodeAddr?: string`.
   - `parsePath(pathname, search = '')` resolves `?node=` for `/runs/{id}` only, via
     `new URLSearchParams(search).get('node')?.trim()` (single decode).
   - Replace the `currentPath` ref with a realm-singleton `currentHref` ref holding
     `pathname + search`; `currentRoute = computed(() => parseRunHref(currentHref.value))`.
   - `navigateTo`, `replaceRunNodeQuery`, `buildRunNodeShareUrl` per contract.
   - Bind `popstate` once per realm (`globalThis`-hosted store + `bound` flag), so HMR/re-import
     cannot duplicate listeners.

2. **Layout (`web/src/lib/dagLayout.ts`)**
   - Canonicalize ids (`canonical_address || address`), dedupe, sort by id for input-order
     independence.
   - Detect dynamic children (`parent_dynamic_addr` or bracket base present) and inject the parent
     dependency.
   - For each `dynamic_worker` parent, fold `> COMPOUND_THRESHOLD` foldable `SUCCEEDED` children
     into one `${P}["+succeeded_group"]` compound node (only when `unfoldSucceededGroups` is false
     and the child is not expanded).
   - Re-sink downstream dependents of the parent onto all visible children.
   - Cycle-safe longest-path rank; rank-0 lexical order; barycenter ordering per column.
   - Per-column width `456` iff an expanded non-compound node sits there, else `258`; cumulative
     `rankX` with `RANK_GAP_X`.
   - Spine-centered vertical stacking with `maxColH = max(600, …)`.
   - Cubic-bezier edges anchored at `y + PORT_OFFSET_Y`.
   - `buildDagGeometryKey` over structural fields only.
   - `computeCausalSubgraph` with single-pass adjacency maps.

## Risk notes

| Risk | Mitigation |
|---|---|
| Double decoding `%5B`/`%22` throws on `%` sequences | `URLSearchParams.get` is the only decode; spec asserts `dynamic_worker.s["01"]`. |
| Router re-import duplicates `popstate` listeners | Realm-singleton store with a `bound` flag on `globalThis`. |
| Barycenter comparator with `Infinity` (`Infinity - Infinity === NaN`) | Explicit branch: `Infinity` sorts last, ties fall back to lexical id. |
| Expanded columns shifting later columns twice | Contract pins the shift to `+198` per expanded column; tests assert the exact deltas. |
| Cyclic `depends_on` recursing forever | `visiting` set breaks back-edges; loop test included. |
| Input order changing coordinates | Working list sorted by id before any graph pass; determinism test included. |
| Fold hiding a node the user expanded | Fold eligibility requires `!expandedAddrs.has(childId)`. |
| Geometry key invalidated by epochs/log churn | Key whitelists structural fields only; tests assert equality under visual churn. |

## Complexity Tracking

No constitutional exception is requested.
