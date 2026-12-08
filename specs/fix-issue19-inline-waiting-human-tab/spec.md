# Feature Specification: default WAITING_HUMAN inline panel to the Actions/Board tab with a pending-decision badge

**Feature Directory**: `specs/fix-issue19-inline-waiting-human-tab/`

**Created**: 2026-12-08

**Status**: Implemented by this slice

**Issue**: GitHub Issue #19 — `fix(webui): default WAITING_HUMAN NodeInlinePanel to Actions/Board tab and show pending decision badge`

## Problem

`web/src/components/NodeInlinePanel.vue` initialises `const activeTab = ref<Tab>('logs')` and never
revisits that choice when the node detail arrives. A node parked in `WAITING_HUMAN`, or a node whose
host carries a `PENDING` decision card projected by Issue #18 (`runOwnedTrapCards` →
`detail.decision_cards`, e.g. a merge-host `trap_human` / `trap_pr_closed` gate), therefore opens on
the Logs tab. The operator must first guess that a question is pending and then click the Actions
tab to answer it. The Actions tab button also renders no pending-decision count, so a waiting node
is indistinguishable from a finished one in the tab strip.

## Scope

In scope — exactly these files:

- `web/src/components/NodeInlinePanel.vue`
- `web/src/components/NodeInlinePanel.spec.ts`
- `specs/fix-issue19-inline-waiting-human-tab/{spec,plan,tasks}.md`

Out of scope: every Go package (`internal/`, `cmd/`, `scripts/`), `web/src/api/**`,
`web/src/components/DecisionCardItem.vue`, `DagCanvas.vue`, `RunDetailView.vue`, routing, and the
generated `web/dist` / `internal/webui/dist` bundles (rebuilt by their own scripts). No new
dependency, no API or schema change.

**Incidental gate fix (test-only, no production Go change)**: the required
`go run ./scripts/check-go-quality.go` gate flaked on
`internal/mcpserver/mcpserver_session_test.go`'s idle-session reaper subtest, whose 2 s idle window
could be exceeded between the handshake response and its assertion on a loaded full-suite run. The
subtest now uses a 6 s idle window with a 20 s `assert.Eventually` budget; the reaper in
`internal/mcpserver/server.go` is untouched.

## User Scenarios & Testing

### User Story 1 — a waiting node opens on the question (Priority: P0)

As an operator who expands a DAG node that is parked for a human decision, I need the inline panel to
open on the Actions/Board tab so the question and its controls are visible immediately.

**Acceptance**

1. When the node detail reports `status === 'WAITING_HUMAN'`, the panel selects the Actions tab on
   its own as soon as that detail lands, even if no card is pending (the card may be answered while
   the node waits on something else).
2. When the node detail reports any other status but `decision_cards` contains at least one card with
   `status === 'PENDING'` (including Issue #18's RunActor-owned `trap_human` / `trap_pr_closed` cards),
   the panel selects the Actions tab.
3. Every other node keeps the historical default: the Logs tab.

### User Story 2 — the pending count is visible on the tab strip (Priority: P0)

As an operator scanning an expanded node, I need to know how many decisions are waiting without
opening the tab.

**Acceptance**

1. The Actions tab renders a badge (`data-testid="inline-actions-badge"`) with the number of
   `PENDING` cards whenever that number is greater than zero.
2. The badge counts only `PENDING` cards; `ANSWERED` and `INVALIDATED` cards are excluded and an
   absent/empty list renders no badge at all.

### User Story 3 — free switching is never hijacked (Priority: P0)

As an operator, once I deliberately pick a tab I expect it to stay picked while the panel keeps
polling the board and replaying live log frames.

**Acceptance**

1. The default applies only while the operator has not chosen a tab by hand: clicking Logs, Config,
   Diary or Actions permanently wins for the lifetime of that mounted panel.
2. A board-projection refresh (`inline-refresh`, or the debounced live board poll) that still returns
   `WAITING_HUMAN` / pending cards must not pull the operator back to Actions.
3. Switching node (`runId` / `nodeAddr` prop change) re-arms the default and restores Logs as the
   fallback until the new detail lands.
4. All four tab bodies stay mounted (`v-show`); answering a card does not unmount the interject form.

## Functional Requirements

- **FR-1** `activeTab` MUST be derived, not hardcoded: after a node-detail load, an untouched panel
  with `status === 'WAITING_HUMAN'` or `pendingDecisionCount > 0` selects `'actions'`.
- **FR-2** An untouched panel on any other node selects `'logs'` (unchanged behaviour).
- **FR-3** `pendingDecisionCount` counts `DecisionCard.status === 'PENDING'` only.
- **FR-4** The Actions tab button MUST render the count badge when `pendingDecisionCount > 0`.
- **FR-5** Manual tab clicks (`data-testid="inline-tab-*"`, config chips) disable auto-selection for
  the rest of the mount.
- **FR-6** Answering a pending card (`DecisionCardItem` `respond`) counts as an operator
  interaction: the board stays selected when the node resumes on the post-answer refresh.
- **FR-7** No additional API request is introduced: the decision comes from the existing
  `getNode` payload (`status`, `decision_cards`).

## Success Criteria

- Every acceptance scenario above is pinned by a Vitest / Vue Test Utils assertion that was observed
  RED before the implementation edit.
- `npm run typecheck`, `npx vitest run`, `npm run build` (in `web/`) and
  `go run ./scripts/check-go-quality.go` pass.
