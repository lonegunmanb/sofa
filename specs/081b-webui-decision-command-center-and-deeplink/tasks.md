# Tasks — 081b WebUI Decision Command Center & single-card deep link

Strict Red → Green → Refactor. Every RED line records the failure that was actually observed
before the matching GREEN implementation was written. All tasks are complete.

## Phase 1 — Spec-First artifacts

- [x] T001 Write `specs/081b-…/spec.md` (problem, 3 user scenarios, FR-081b-1…12, acceptance table).
- [x] T002 Write `specs/081b-…/plan.md` (constitution check: spec-first / TDD / no backend change / single-purpose slice).
- [x] T003 Write `specs/081b-…/research.md` (router realm singleton, frozen 081a contract, WS debounce, deep-link dedup, matchMedia guard, draft-preservation strategy).
- [x] T004 Write `specs/081b-…/data-model.md` (ParsedRoute, filter state, `draftsByCard`, `mobilePane` FSM, pinned selection, stash invariants).
- [x] T005 Write `specs/081b-…/contracts/router-deeplink.md` (exact `parsePath` table, href builder, encoding rules).
- [x] T006 Write `specs/081b-…/quickstart.md` (verification commands).

## Phase 2 — Router: canonical `/decisions/{card_id}` deep link

- [x] T007 **RED** Extend `web/src/router.spec.ts` with `/decisions/{id}` parsing, alias queries, decode-once, legacy compatibility.
  - Observed failure: `Tests 9 failed | 18 passed (27)` on the pre-change router — the new deep-link
    assertions failed while the legacy-router tests (plus the new “legacy route byte-identical”
    test) stayed green, proving the old contract is untouched.
- [x] T008 **GREEN** Add `decisionId?: string` to `ParsedRoute`, `safeDecode`, and the `/decisions/` branch (evaluated after the bare `/decisions` branch) reading `run`/`run_id` + `node`/`node_addr`.
  - Result: `18 passed` + the parsing half of the new block green.
- [x] T009 **RED** Add `replaceDecisionUrl` / `buildDecisionShareUrl` tests (history length unchanged, clearing to `/decisions`, bracketed `dynamic_worker.slice["a/b"]` encoding, absolute round-trip, blank segments, `%`-like input).
  - Observed failure: `TypeError: (0 , buildDecisionShareUrl) is not a function` (router.ts exported
    neither helper yet); the URL-mutation tests failed inside the same run.
- [x] T010 **GREEN** Implement the single internal `decisionHref(cardId?, runId?, nodeAddr?)` builder, `replaceDecisionUrl` (history.replaceState + `currentHref` write so `currentRoute` recomputes) and `buildDecisionShareUrl` (origin-prefixed).
  - Result: `src/router.spec.ts — 27 passed (27)`.
- [x] T011 **REFACTOR** Reuse the existing `safeDecode` / realm-singleton patterns instead of adding a second decode/state path; no behavioural change (27 still green).

## Phase 3 — DecisionsView: single-focus cockpit tests first

- [x] T012 **RED** Create `web/src/views/DecisionsView.spec.ts` with the 7 required scenario groups (14 tests): single focus/single iframe, funnel filters + sorting, `j`/`k`, WS anti-steal, submit-and-next + DAG jump + copy link, pinned deep link, narrow master-detail.
  - Observed failure: `Test Files 1 failed (1) / Tests 14 failed (14)`; e.g. `AssertionError: expected null to be truthy` for `decision-queue` / `decision-cockpit` — the old 128-line flat list exposes none of the command-center hooks, and `getDecision` was never called for a pinned deep link.

## Phase 4 — DecisionsView: implementation (GREEN)

- [x] T013 **GREEN** Implement the 5/12 triage queue: namespace pill bar with pending counts + P0 pulse dot, priority pills, status select, six category chips, search (`question`/`context`/`node_addr`/`run_id`/`#tags`/`snapshot.work_branch`), and the P0 > P1 > P2 → `blocking_count` desc → `created_at` asc → `card_id` asc ordering.
- [x] T014 **GREEN** Implement the compact queue rows (`decision-queue-row-{id}`, `role=button`, Enter/Space, priority stripe, `阻塞 N 节点`, namespace/node, wait label, two-line question, clickable category/tag chips, `含概念图`, `★ 荐`, `未提交草稿`) without mounting `DecisionCardItem`.
- [x] T015 **GREEN** Implement the mount-once cockpit stash: `v-for` over `filteredCards` keyed by `card_id`, non-focused slots hidden with `v-show`, `:visible` drives 081a's iframe teardown, one `decision-cockpit-card` and N `decision-cockpit-stash` wrappers.
- [x] T016 **GREEN** Implement cockpit header actions: `copy-decision-link` (`buildDecisionShareUrl` via optional-chained clipboard, never throws) and `goto-dag-node` (the exact 078b `/runs/{run}?node={node}` deep link).
- [x] T017 **GREEN** Implement `j`/`k` focus stepping with editable-target / modifier / repeat guards, mirroring every switch into `replaceDecisionUrl`.
- [x] T018 **GREEN** Implement submit-and-next: drop the answered card locally, reload, focus the next highest-priority `PENDING` card, clear the URL when the queue empties.
- [x] T019 **GREEN** Implement WS anti-steal refreshes: keep `connectWS(undefined, cb, {topics:['sofa.run.events']})` + 300 ms debounce, keep focus/draft, surface `decision-new-cards-banner`.
- [x] T020 **GREEN** Implement the pinned deep link: `resolveDeepLink` dedups per `(id, run, node)` triple, focuses a queued card, pins a filtered-out/absent card after exactly one `getDecision`, renders `decision-cockpit-pinned` read-only (`:submitting="true"`) with `decision-deeplink-banner` + `decision-deeplink-back`, and re-fetches once when a focused card vanishes elsewhere.
- [x] T021 **GREEN** Implement the narrow master-detail panes behind a guarded `matchMedia('(max-width: 1023px)')`, the `mobile-decision-nav` back/prev/next bar, deep links entering the detail pane, and `onUnmounted` teardown of timer, socket, keydown and media-query listeners.
  - Result after T013–T021: `src/views/DecisionsView.spec.ts — 14 passed (14)`.
- [x] T022 **REFACTOR** Keep `<script setup lang="ts">`, `shallowRef` for the card array/pin, width-independent `visible` gating (`active && (!isNarrow || pane==='detail')`) so desktop keeps the widget mounted, and CSS-only responsive layout.

## Phase 5 — Gates

- [x] T023 `npm --prefix web install --no-audit --no-fund` (`web/node_modules` was absent; lockfile unchanged).
- [x] T024 `npm --prefix web run typecheck` → clean (`tsc --noEmit`).
- [x] T025 `npm --prefix web test -- --run src/router.spec.ts src/views/DecisionsView.spec.ts` → 44 passed (27 router + 17 view).
- [x] T026 `npm --prefix web test -- --run` → 27 files / 474 tests passed.
- [x] T027 `npm --prefix web run build` + `go run ./scripts/build-webui.go` → `Synced /workspace/web/dist -> /workspace/internal/webui/dist`; `internal/webui/dist/.keep` survives.
- [x] T028 `gofmt -l .` → no output; `go vet ./...` → clean.
- [x] T029 `go test ./... -count=1` → every package `ok`, no failures.
- [x] T030 Write `/.sofa/artifacts/summary.md` with modified files, commands and the one deliberate deviation.

- [x] T031 **RED** (QC-001) Add `DecisionsView.spec.ts` — "funnel changes re-anchor the cockpit": focus `ux-p2`, click the `payments` namespace pill; focus `sec-p0`, search `canvas`; focus `ux-p2`, search a never-matching needle.
  - Observed failure: `Tests 3 failed | 14 passed (17)` — `AssertionError: expected [] to have a length of 1 but got +0` (zero `decision-cockpit-card` while the queue still had rows), `expected '' to be 'ux-p2'`, and `expected 'ux-p2' to be undefined` (the URL stayed stranded on the filtered-out card). Exactly the QC-001 defect.
- [x] T032 **GREEN** Add `ownsDecisionUrl()` plus a watcher on the filtered-card identity that re-anchors `selectedCardId` to the first/highest-priority survivor and mirrors it through `replaceDecisionUrl`, clears selection + URL when the funnel empties, and never rewrites a foreign (pinned/pending) deep link; the pinned read-only card is exempt so only `decision-deeplink-back` clears it.
  - Result: `src/views/DecisionsView.spec.ts — 17 passed (17)`; no draft loss because the fallback card is an already-mounted stash slot.
- [x] T033 **REFACTOR** Give the cockpit's empty state its own `decision-cockpit-empty` test id so `decision-empty` is not duplicated when the queue is empty; no behavioural change (17 still green).

## Deliberate deviation

- Cockpit `:visible` uses `isCockpitActive(card) = !pinned && card_id === selected && cockpitVisible`
  instead of the literal `card.card_id === selectedCardId && mobilePane === 'detail'`. On desktop
  `mobilePane` stays `'list'` (it is a narrow-only pane), so the literal expression would keep every
  desktop widget dormant and contradict required test 1 (“expand the widget on the focused card”).
  `cockpitVisible` collapses to `true` on desktop, preserving the intended single-iframe cap.
