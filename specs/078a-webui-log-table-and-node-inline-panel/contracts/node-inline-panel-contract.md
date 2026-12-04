# Contract — `NodeInlinePanel.vue`

## Props

```ts
defineProps<{
  runId: string
  nodeAddr: string
  liveLogs?: Array<LogEvent | FormattedLogLine>
  active?: boolean
}>()
```

- Root element is `width: 100%` (no hard-coded pixel width) so the same component works inside a
  canvas node card and inside `078b`'s mobile bottom drawer.
- No emitted events are required; every mutation is followed by a local `getNode` refresh.

## Requests

### Required on mount (exactly one of each)

1. `GET /api/v1/runs/{runId}/nodes/{nodeAddr}` through `getNode(runId, nodeAddr)`.
2. `GET /api/v1/runs/{runId}/nodes/{nodeAddr}/logs?tail_lines=500` through
   `apiRequest(...)` + `parseNDJSON(await resp.text())`; read
   `resp.headers.get('X-Sofa-Logs-Truncated')`.

### Forbidden

- `listDecisions(...)` MUST NEVER be called.
- No request to `/api/v1/decisions` (with or without query parameters) may be issued.
- The conversation and cards MUST come from `detail.conversation` / `detail.decision_cards`.

### Allowed follow-ups

| Trigger | Request |
|---------|---------|
| New live log with `kind ∈ {board_message, human_interjection}` | debounced `150ms` `getNode(runId, nodeAddr, { projection: 'board' })` |
| `log-load-all` click | log fetch without `tail_lines` (replace history) |
| Interject submit | `postBoardMessage(runId, nodeAddr, text, waitForConfirmation)` then `getNode` |
| Decision respond | `respondDecision(cardId, payload)` then `getNode` |
| Rerun submit | `rerunNode(runId, nodeAddr, { reason, clearConversation })` |

## Generation fence

```ts
let loadGen = 0
```

- Increment before every load; capture `const gen = ++loadGen`.
- Every response applies only when `gen === loadGen` and the component is still mounted.
- Increment once in `onUnmounted` so in-flight responses are discarded and no state is written.

## Tabs

`activeTab: 'logs' | 'diary' | 'actions'`, switched with `v-show` (never `v-if`) so scroll position
and drafts survive:

| Button test id | Panel test id |
|----------------|---------------|
| `inline-tab-logs` | `inline-panel-logs` |
| `inline-tab-diary` | `inline-panel-diary` |
| `inline-tab-actions` | `inline-panel-actions` |

- Logs tab embeds `<LogTable :lines="lines" :active="activeTab === 'logs' && active !== false" />`.
- `data-testid="log-fullscreen"` toggles a `<Teleport to="body">` modal
  (`data-testid="log-fullscreen-modal"`) reusing `<LogTable :active="false" />`.
- `data-testid="log-load-all"` appears only when the tail fetch reported truncation and replaces the
  log history with the untruncated archive. The archive load uses an **unbounded** accumulator
  (`maxLines: 0`) plus compaction suppression, so an archive larger than the 5,000-row live cap keeps
  every fetched row reachable through `log-load-older`.
- Archive and live data are reconciled by event identity (`epoch|kind|session_id|tool_call_id|
  event_id|timestamp|text|error`, occurrence-counted per fetch), on the initial load, on every
  subsequent frame, and after a full reload: an event delivered by both the fetch and the live buffer
  is materialised exactly once.
- The live buffer may be replaced per frame or mutated in place (reactive `shallowReactive` array,
  in-place `push`) and may be announced only by a batch revision; the panel consumes the unseen
  suffix from a revision + length + last-key signature.
- A live frame never re-copies retained history: the published array is stable and only changed
  identities (the tail row, appended extras) are rewritten.
- Log and node-detail failures are tracked **independently** (`inline-log-error` vs
  `inline-detail-error`), each cleared only when that request is retried/succeeds, so a successful
  detail response can never mask a failed log fetch (and vice versa).
- The `board` refresh for `board_message`/`human_interjection` frames is a true trailing `150ms`
  debounce (every qualifying frame reschedules) and is cancelled on unmount and on a `runId`/
  `nodeAddr` change, so a stale selection can never trigger a read for the new one.

## Diary & Artifacts tab

- Checkpoint list from `detail.checkpoints` (`seq`, `epoch`, `status`, branch/commit sha, and the
  diary groups `completed`, `decisions`, `test_evidence`, `next_steps` — the same groups the
  established inspector shows; `decisions`/`test_evidence` must never be hidden).
- `detail.outcome?.work_branch || detail.summary?.work_branch` with a copy-to-clipboard button
  (`data-testid="copy-work-branch"`).
- Per `detail.artifacts`: `ArtifactSandboxPreview` for HTML, `ArtifactTextPreview` for text-previewable,
  `ArtifactLinkActions` for the rest — same routing as `NodeInspectorDrawer`.
- The text/sandbox preview modal lives inside `<Teleport to="body">`.

## Actions tab / conversation stream

- Entries sorted by `timeline_seq` (tie-break `created_at`, then `id`).
- `human_message` → bubble `data-testid="inline-conversation-human"`.
- `agent_reply` → bubble `data-testid="inline-conversation-agent"`.
- `decision_request` → inline `DecisionCardItem` joined from `detail.decision_cards` by `card_id`
  (`data-testid="inline-decision-<card_id>"`). Unmatched entries render a read-only bubble
  (`data-testid="inline-decision-readonly"`).
- `decision_request` is the **only** kind joined to a `DecisionCard`: the actor stamps `card_id` on
  requests *and* responses, so joining by `card_id` alone would render a second interactive card for
  an answered decision.
- `decision_response` → read-only note (`data-testid="inline-conversation-decision-response"`), and a
  request/response pair sharing one `card_id` renders exactly one card plus one answer.
- `rerun_divider` → divider (`data-testid="inline-rerun-divider"`).
- `archived` entries render inside a `<details data-testid="inline-archived-toggle">` collapsed by
  default.

## Forms

Bottom `form.interject-form`:

- `textarea[data-testid="inline-message-input"]`,
  `input[type=checkbox][data-testid="inline-wait-for-confirmation"]`.
- Submits `postBoardMessage(runId, nodeAddr, text, waitForConfirmation)`; on success clears the draft
  and refreshes `getNode`.

Rerun form:

- `input[data-testid="inline-rerun-reason"]` is required (button disabled while empty).
- `input[type=checkbox][data-testid="inline-clear-conversation"]`.
- Calls `rerunNode(runId, nodeAddr, { reason, clearConversation })`.

## Teleport modality

Because `DagCanvas` applies `transform: translate(...) scale(...)` to its world layer, every
fixed-position overlay (fullscreen terminal, artifact preview) MUST be wrapped in
`<Teleport to="body">`.

## Mobile

- Tab strip is horizontally scrollable / compact.
- Interject form textarea grows and stays above the virtual keyboard (no fixed height).
