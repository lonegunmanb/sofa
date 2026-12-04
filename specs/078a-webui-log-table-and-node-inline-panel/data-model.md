# Data Model: `078a` Log Table & Inline Panel

## Existing types reused (read-only)

### `LogEvent` (`web/src/api/types.ts`)

```ts
{ timestamp, run_id, node_addr, epoch, process_id,
  event_id?, kind, tool_call_id?, tool_name?, text?, error?,
  session_role?, round?, session_id?, model?, usage? }
```

### `LogLine` (`web/src/lib/logStream.ts`)

```ts
{ key, streamKey, prefix, text, epoch, kind, role?, round?, toolName? }
```

`FormattedLogLine` is an alias of `LogLine` (no new shape).

### `NodeDetailResponse`

Fields consumed by the panel: `summary.work_branch`, `status`, `current_epoch`, `checkpoints`,
`decision_cards`, `conversation`, `artifacts`, `outcome.work_branch`.

### `ConversationEntry`

```ts
{ id, timeline_seq, epoch, checkpoint_seq?, kind, text?, wait_for_confirmation?,
  card_id?, decision_kind?, question?, context?, options?, recommended?,
  selected_option?, archived?, created_at }
```

`kind ∈ human_message | agent_reply | decision_request | decision_response | rerun_divider`.

### `DecisionCard`

Joined to `ConversationEntry.card_id` from `detail.decision_cards`; rendered by
`DecisionCardItem.vue` unchanged.

## New types (`web/src/lib/logStream.ts`)

```ts
export type FormattedLogLine = LogLine

export interface LogStreamAccumulator {
  push(events: LogEvent[]): FormattedLogLine[]
  lines(): FormattedLogLine[]
  reset(): void
}

export function createLogStreamAccumulator(opts?: { maxLines?: number }): LogStreamAccumulator
```

Internal (not exported) accumulator state:

| Field | Type | Purpose |
|-------|------|---------|
| `lines` | `LogLine[]` | Materialized history baseline + appended lines; identity stable |
| `cursor` | `number` | Count of `push` inputs already consumed |
| `seq` | `number` | Monotonic key suffix (`${streamKey}#${seq}`) |
| `open` | `Map<string, { line, index, chunks }>` | Currently accumulating stream line |
| `buffers` | `Map<string, { text, open, streamKey }>` | Per-family snapshot reconciliation |
| `lastSnapshot` | `Map<string, string>` | Duplicate-snapshot suppression |

## Component props / emitted events

### `LogTable.vue`

| Prop | Type | Default |
|------|------|---------|
| `lines` | `FormattedLogLine[]` | required |
| `active` | `boolean` | `true` |
| `windowSize` | `number` | `300` |

Local state: `visibleCount`, `prefixWidth` (220), `toolWidth` (110), `follow` toggled by a
`SCROLL_STICKY_THRESHOLD_PX = 32` distance-from-bottom test.

### `NodeInlinePanel.vue`

| Prop | Type | Default |
|------|------|---------|
| `runId` | `string` | required |
| `nodeAddr` | `string` | required |
| `liveLogs` | `Array<LogEvent \| FormattedLogLine>` | `[]` |
| `active` | `boolean` | `true` |

Emits: none required (all actions are self-contained; `mutated`-style notifications are owned by
`078b`). Local state: `detail`, `lines`, `activeTab`, `fullscreen`, preview selection, drafts.

### SSE / header contract

| Header | Meaning |
|--------|---------|
| `X-Sofa-Logs-Truncated: true` | the returned tail window omitted older events |

### Preview streaming constants

| Constant | Value | Meaning |
|----------|-------|---------|
| `MAX_PREVIEW_BYTES` | `200 * 1024` | hard byte cap before `reader.cancel()` |
