# Implementation Plan: default WAITING_HUMAN inline panel to the Actions/Board tab with a pending-decision badge

**Feature**: `specs/fix-issue19-inline-waiting-human-tab/`

**Issue**: #19, building on the Issue #18 server projection (`runOwnedTrapCards` merged into
`NodeDetailResponse.decision_cards`).

## Constitution Check

| Principle | Check | Result |
| --- | --- | --- |
| I. Spec-First Delivery | `spec.md`, `plan.md`, `tasks.md` authored before the production edit | PASS |
| II. Strict TDD | New assertions observed RED before `NodeInlinePanel.vue` changes; evidence recorded in `tasks.md` | PASS |
| III. Pure Core & Real Boundaries | The default-tab choice is a pure computed over the already-fetched detail; no transport or new API | PASS |
| IV. Runtime Enforcement | No trust change: the panel still only renders what the server projected | PASS |
| V. Single-Node/Distributed Parity | Presentation-only; both modes consume the same `getNode` projection | PASS |
| VI. Research-First & Surgical Sizing | One SFC plus its spec; no production backend, routing or dependency-manifest change (the only Go edit is a test-only idle-window widening needed for the gate to stop flaking) | PASS |

## Design

### State

```ts
const pendingDecisionCount = computed(
  () => (detail.value?.decision_cards ?? []).filter((card) => card.status === 'PENDING').length
)
const shouldDefaultToActions = computed(
  () => nodeStatus.value === 'WAITING_HUMAN' || pendingDecisionCount.value > 0
)
let tabChosenByOperator = false
```

- `loadDetail` applies the default after the fenced assignment, only while
  `tabChosenByOperator === false`:
  `activeTab.value = shouldDefaultToActions.value ? 'actions' : 'logs'`.
- `selectTab(tab)` sets `tabChosenByOperator = true` before assigning `activeTab`; every tab button
  and the config chip use it, so an explicit click always wins.
- `onRespond` sets `tabChosenByOperator = true` after a successful answer and before reloading, so the
  post-answer refresh of a resumed node cannot yank the board out from under the click.
- The `[runId, nodeAddr]` watcher resets `tabChosenByOperator = false` and `activeTab = 'logs'`, so a
  different node re-evaluates its own detail.

### Markup

```html
<button data-testid="inline-tab-actions" :aria-selected="activeTab === 'actions'" @click="selectTab('actions')">
  Actions
  <span v-if="pendingDecisionCount" class="tab-badge" data-testid="inline-actions-badge">
    {{ pendingDecisionCount }}
  </span>
</button>
```

The badge is styled as a compact pill on the tab strip; it is rendered only while a count exists, so
no empty decoration appears for finished nodes.

### Test plan (RED → GREEN)

1. Spec: `WAITING_HUMAN` + one pending card ⇒ Actions selected, Actions body visible, badge `1`.
2. Spec: `RUNNING` + RunActor-owned `trap_human` `PENDING` card ⇒ Actions selected, badge `1`.
3. Spec: two `PENDING` + one `ANSWERED` ⇒ badge `2`.
4. Spec: `SUCCEEDED` with only `ANSWERED` cards ⇒ Logs selected, no badge.
5. Spec: manual Logs click + `inline-refresh` returning a still-waiting detail ⇒ Logs stays selected,
   badge still reports the pending count.
6. Spec: free switching Actions → Diary → Actions keeps `aria-selected` and `v-show` in sync.
7. Spec: answering the pending card and reloading a `RUNNING` / `ANSWERED` detail keeps Actions
   selected and calls `respondDecision` once.

### Regression adjustments

Two pre-existing assertions encode the old hardcoded default and must be re-expressed against the new
contract instead of deleted:

- `keeps four v-show panels, defaults to Logs …` now mounts a non-waiting detail so it still pins the
  Logs fallback.
- `auto-scrolls the embedded table when the panel is active` (and its fullscreen sibling) now mount a
  non-waiting detail so the embedded `LogTable` is the active follower, preserving the original
  follow-the-log intent.
