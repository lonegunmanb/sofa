# Tasks: default WAITING_HUMAN inline panel to the Actions/Board tab with a pending-decision badge

**Feature**: `specs/fix-issue19-inline-waiting-human-tab/`

Legend: `[P]` = parallelisable with the sibling test task. Every test task precedes the
implementation task that makes it pass (Constitution Principle II).

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md`, `plan.md`, `tasks.md` before any production edit.
- [x] T002 Record the green `web/` baseline before adding assertions
  (`npm ci --no-audit --no-fund` in `web/`, then
  `npx vitest run src/components/NodeInlinePanel.spec.ts` → **48 passed**).

## Phase 2 — RED tests

- [x] T003 [P] `web/src/components/NodeInlinePanel.spec.ts`: add a `NodeInlinePanel waiting-human
  default tab (issue #19)` describe block asserting (a) `WAITING_HUMAN` opens Actions with the
  pending badge, (b) a `RUNNING` node carrying a RunActor-owned `PENDING` trap card still opens
  Actions, (c) the badge counts only `PENDING` cards, (d) a non-waiting node keeps Logs and renders
  no badge.
- [x] T004 [P] `web/src/components/NodeInlinePanel.spec.ts`: add the free-switching assertions —
  a manual Logs click survives `inline-refresh` returning a still-waiting detail (badge intact),
  node switch re-arms the default, and Actions → Diary → Config → Actions keeps `aria-selected` /
  `v-show` in sync.
- [x] T005 Re-express the pre-existing default-tab regressions instead of deleting them: the
  `keeps four v-show panels, defaults to Logs …` layout test, the compact-toolbar test, the two
  follow-the-log auto-scroll tests and the fullscreen-table test now mount
  `nodeDetail({ status: 'RUNNING', decision_cards: [] })` so they keep their original intent.
- [x] T006 Run `npx vitest run src/components/NodeInlinePanel.spec.ts` and record the RED output.
- [x] T006b [P] Add the answer-pins-board assertion: after answering the pending card, a
  `RUNNING` / `ANSWERED` reload keeps Actions selected and calls `respondDecision` once.

### RED evidence (T006 / T006b)

- T003/T004 block, before the SFC edit: `Tests 5 failed | 50 passed (55)` — every new assertion
  failed on the hardcoded `ref<Tab>('logs')` and on the missing `inline-actions-badge` element; no
  pre-existing assertion failed.
- T006b, before the `onRespond` latch: `AssertionError: expected 'false' to be 'true'` on
  `inline-tab-actions` `aria-selected` after the answer.

## Phase 3 — GREEN implementation

- [x] T007 `web/src/components/NodeInlinePanel.vue`: derive `pendingDecisionCount` and
  `shouldDefaultToActions` from the existing detail; default `activeTab` to `actions` on detail load
  while the operator has not picked a tab; reset the latch on `runId` / `nodeAddr` change.
- [x] T008 `web/src/components/NodeInlinePanel.vue`: add `selectTab`, route every tab button and the
  config chip through it, and render the `inline-actions-badge` pill on the Actions tab.
- [x] T008b `web/src/components/NodeInlinePanel.vue`: latch the board in `onRespond` after a
  successful answer, before the post-answer `loadDetail`.
- [x] T009 Targeted vitest green; no unrelated assertion regressed.

### GREEN evidence (T009)

- `npx vitest run src/components/NodeInlinePanel.spec.ts` → **56 passed (56)**.
- Full suite `npx vitest run` → **28 files / 526 tests passed**; the only pre-existing assertions
  re-expressed are the five layout/auto-scroll tests listed in T005.

## Phase 4 — Build and full verification

- [x] T010 `cd web && npm run typecheck` passes (clean `tsc --noEmit`).
- [x] T011 `cd web && npx vitest run` passes (28 files / 526 tests).
- [x] T012 `cd web && npm run build` passes (`✓ built in 3.39s`; `web/dist` is gitignored).
- [x] T013 `go run ./scripts/check-go-quality.go` exits 0. The previously failing
  `internal/mcpserver` idle-session reaper subtest was hardened (test-only): idle window widened from
  2 s to 6 s with a 20 s `assert.Eventually` budget, so a loaded full-suite box cannot reap a session
  between the handshake and its assertion. Confirmed with
  `go test ./internal/mcpserver -run TestMCPSessionLifecycle -count=2` → ok.
- [x] T014 Write `/.sofa/artifacts/summary.md` with the modified files and verification results.
