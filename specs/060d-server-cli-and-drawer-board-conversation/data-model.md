# Data Model: 060d

## ConversationEntry (REST projection of `session.ConversationEntry`)

| JSON field | Go type | Notes |
|------------|---------|-------|
| `id` | string | Stable entry identity; queue identities carry the interjection id. |
| `timeline_seq` | uint64 | Monotonic global node timeline; the chat stream sort key. |
| `epoch` | uint64 | Execution epoch the entry belongs to. |
| `checkpoint_seq` | uint64 (omitempty) | Present when the entry is tied to a checkpoint. |
| `kind` | `human_message` \| `agent_reply` \| `decision_request` \| `decision_response` \| `rerun_divider` | Rendering discriminator. |
| `text` | string (omitempty) | Bubble body / divider label. |
| `wait_for_confirmation` | bool (omitempty) | Human asked to confirm after the agent replies. |
| `card_id` | string (omitempty) | Links a decision entry to its `DecisionCard`. |
| `decision_kind` | string (omitempty) | `request_decision`, `pause_for_human`, `trap_human`, `trap_pr_closed`. |
| `question` | string (omitempty) | Decision question. |
| `context` | string (omitempty) | Decision context. |
| `options` | []string (omitempty) | Generic option ids. |
| `recommended` | string (omitempty) | Recommended option id. |
| `selected_option` | string (omitempty) | Answer on a `decision_response`. |
| `archived` | bool (omitempty) | Pre-rerun history; collapsed behind the rerun divider. |
| `created_at` | RFC3339 timestamp | Creation time. |

Ordering: ascending `timeline_seq`; archived entries render only when the operator expands the
rerun divider.

## NodeDetailResponse additions

| Field | Type | Notes |
|-------|------|-------|
| `conversation` | `ConversationEntry[]` (omitempty) | Full append-only conversation. |
| `pending_unreplied_human_count` | int | Human messages the agent has not answered. |

## Board messages

### `GET /api/v1/runs/{run_id}/nodes/{node_id}/messages`

```json
{
  "conversation": [ { "id": "msg-1", "timeline_seq": 4, "kind": "human_message", "text": "progress?" } ],
  "pending_unreplied_human_count": 1
}
```

### `POST /api/v1/runs/{run_id}/nodes/{node_id}/messages` (alias `.../diary-messages`)

Request (`node.EnqueueInterjectionReq`):

```json
{ "message": "请汇报进度", "wait_for_confirmation": false, "id": "optional-id" }
```

`run_paused` is server-derived from `RunState.ManualPaused`; a client-supplied value is ignored.

Response (`node.EnqueueInterjectionResp`):

```json
{ "id": "inj-3", "wait_for_confirmation": false, "status": "PENDING", "queued_count": 1, "epoch": 2 }
```

## Rerun

```json
POST /api/v1/runs/{run_id}/nodes/{node_id}/rerun
{ "reason": "重来", "clear_conversation": true }
```

## Logs

- Unarchived epochs contribute no bytes; the response is `200 OK` with an empty body.
- Concatenated output is `application/x-ndjson; charset=utf-8`.
- `X-Sofa-Logs-Truncated: true` signals that `?tail_lines=K` dropped older lines.
