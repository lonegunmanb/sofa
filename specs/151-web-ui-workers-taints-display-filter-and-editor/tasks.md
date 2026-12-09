# Tasks — Slice 151: Web UI Worker Taints Display, Filter and Inline Editor

All tasks follow strict Red → Green → Refactor under Vitest. Every `[RED]` task was written and
observed failing before its `[GREEN]` counterpart.

## User Story 1 — read taints and drain readiness on worker cards

- [x] T001 [RED] Add the `taintWorkersFixture()` helper and the suite
      `renders worker taints, Draining vs Drained badge, and read-only DEAD taints` to
      `web/src/views/WorkersView.spec.ts`: `w-draining` shows an `upgrading` taint pill and
      `Draining (2 active)`, `w-drained` shows the `Drained` badge, and `w-dead` keeps read-only
      taints with no `open-add-taint` / `remove-taint-upgrading`.
- [x] T002 [GREEN] Add `WorkerView.taints?: string[]` and `PlacementRejectionsView.tainted?: number`
      to `web/src/api/types.ts`.
- [x] T003 [GREEN] Add `workerTaints`, `isDeadWorker`, `isDrained`, `isDraining` helpers and the
      `data-testid="worker-taints"` region with amber `.taint-pill`s, the soft `Untainted` hint and
      the `Drained` / `Draining (N active)` badges to `web/src/views/WorkersView.vue`.
- [x] T004 [GREEN] Add scoped `.taint-*` styles driven by `--warn` / `--ok` / `--border` CSS
      variables so light and dark themes both work, without touching `.runtime-pill`.

## User Story 2 — inline add, remove and clear

- [x] T005 [RED] Add the suite `adds, removes, validates and clears taints` to
      `WorkersView.spec.ts`: `bad taint!` and `a,,b` perform no fetch and show the format error;
      `upgrading, canary, upgrading` calls `patchWorkerTaints('gpu-1', { add: ['canary','upgrading'] })`;
      `remove-taint-canary` calls `patchWorkerTaints('gpu-1', { remove: ['canary'] })`;
      `clear-worker-taints` calls `putWorkerTaints('gpu-1', [])`.
- [x] T006 [GREEN] Add `WorkerTaintsResponse` to `web/src/api/types.ts`.
- [x] T007 [GREEN] Add `patchWorkerTaints` and `putWorkerTaints` to `web/src/api/client.ts`.
- [x] T008 [GREEN] Implement `parseTaintTokens` (trim, reject empty segments, regex
      `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`, dedupe, sort), the `+ Taint` inline input
      (`Enter` submit, `Escape` cancel), the per-pill `×` remove button and the `Clear Taints`
      button in `WorkersView.vue`.
- [x] T009 [GREEN] Gate editing on `status !== 'DEAD'`, disable a card's taint buttons while its
      write is in flight, and surface a readable per-card error on failure.

## User Story 3 — in-flight poll must not revert a fresh write

- [x] T010 [RED] Add the suite `survives an in-flight poll without reverting optimistic taints`:
      hold the second `listWorkers` open with an old `taints: []` payload, submit a PATCH that
      returns `['upgrading']`, release the stale GET, then assert a third GET ran via
      `pendingReload` and the card still shows `upgrading`.
- [x] T011 [GREEN] Add the `pendingReload` flag: optimistic `resp.taints` write into
      `fleet.workers`, `requestReload()` on success, and the `finally`-block re-fetch in `load()`.

## User Story 4 — taint filter and the tainted rejection funnel

- [x] T012 [RED] Add the suite `filters fleet by taint status (tainted / untainted / drained) and
      displays tainted rejection funnel`: exercise all four `taint-filter` states, keyword-by-taint
      search, and the `tainted` count in both the funnel summary and the per-claim badge.
- [x] T013 [GREEN] Add the `data-testid="taint-filter"` select with the four required labels and the
      matching `visibleWorkers` predicates; add taint tokens to the keyword haystack.
- [x] T014 [GREEN] Add the seventh `tainted` rejection dimension to `REJECTION_LABELS`, the
      aggregate `funnelSummary` computed projection and its summary badges.

## Verification

- [x] T015 [VERIFY] `npm --prefix web test -- --run` — full Vitest suite green.
- [x] T016 [VERIFY] `npm --prefix web run typecheck` and `npm --prefix web run build` — clean.
- [x] T017 [VERIFY] `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` — Go tree unchanged and
      green.
- [x] T018 [DOC] Write `/.sofa/artifacts/summary.md` with scope, TDD evidence and guardrail proof.
