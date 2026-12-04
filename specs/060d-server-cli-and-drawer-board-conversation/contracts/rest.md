# REST Contract: 060d

All routes are under `/api/v1`, require the existing bearer token, and return JSON unless noted.

## `GET /runs/{run_id}/nodes/{node_id}/messages`

- `200 OK`
  ```json
  {
    "conversation": [
      { "id": "e1", "timeline_seq": 1, "epoch": 1, "kind": "human_message", "text": "hi" },
      { "id": "e2", "timeline_seq": 2, "epoch": 1, "kind": "agent_reply", "text": "done" }
    ],
    "pending_unreplied_human_count": 0
  }
  ```
- `404 Not Found` when the run or node does not exist.
- `503 Service Unavailable` when the node state is unavailable.
- Conversation is ascending `timeline_seq` and includes archived entries.

## `POST /runs/{run_id}/nodes/{node_id}/messages`

Alias: `POST /runs/{run_id}/nodes/{node_id}/diary-messages` (identical semantics).

Request:

```json
{ "message": "请汇报进度", "wait_for_confirmation": false }
```

- `200 OK` with `node.EnqueueInterjectionResp`.
- `400 Bad Request` for invalid JSON or a blank message.
- `404 Not Found` for an unknown run/node.
- `409 Conflict` when the node is terminal (`SUCCEEDED`) or blocked by a pending
  `trap_human` / `trap_pr_closed` card. `{"error": "..."}` is human readable.
- `RunPaused` is populated from `RunState.ManualPaused`; a paused run records the message
  without waking or dispatching.

## `POST /runs/{run_id}/nodes/{node_id}/rerun`

```json
{ "reason": "重来", "clear_conversation": true }
```

- `200 OK` with `run.RerunNodeResp`.
- `clear_conversation` is optional and defaults to `false`.

## `GET /runs/{run_id}/nodes/{node_id}/logs`

Query parameters:

| Param | Semantics |
|-------|-----------|
| none | Concatenate archived shards `e1..CurrentEpoch` in order. |
| `epoch=N` | Legacy exact single shard; `404` when absent. |
| `tail_lines=K` (K > 0) | Newest `K` lines across archived shards, emitted chronologically. |

- `200 OK`, `Content-Type: application/x-ndjson; charset=utf-8`,
  `X-Content-Type-Options: nosniff`.
- `X-Sofa-Logs-Truncated: true` when `tail_lines` dropped older lines.
- Empty body with `200 OK` when every epoch is unarchived.
- `400 Bad Request` for an invalid `epoch` or `tail_lines`.
- `404 Not Found` only when the run or node does not exist (or `?epoch=N` is absent).
- Shards that do not end with `\n` are separated by a single appended newline.

## `GET /runs/{run_id}/nodes/{node_id}`

`NodeDetailResponse` gains:

```json
{
  "conversation": [ ... ],
  "pending_unreplied_human_count": 1
}
```
