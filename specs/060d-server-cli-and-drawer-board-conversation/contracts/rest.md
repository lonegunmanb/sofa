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

- `200 OK` with `node.EnqueueInterjectionResp`. `auto_resumed` is the actor-reported outcome of
  *this* request: it is `true` only when the post itself woke the node (epoch bumped and dispatched),
  `false` for an already queued/running node, a paused run, or a node that only recorded the message.
- `400 Bad Request` for invalid JSON or a blank message.
- `404 Not Found` for an unknown run/node.
- `409 Conflict` when the node is terminal (`SUCCEEDED`) or blocked by a pending
  `trap_human` / `trap_pr_closed` card — including a trap card the `RunActor` parked for this host,
  not only one already mirrored on the `NodeActor`. `{"error": "..."}` is human readable and is
  produced identically by the in-memory and Dapr transports (the gRPC boundary preserves only the
  message, never the Go sentinel identity).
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
| `tail_lines=K` (K > 0) | Newest `K` lines across archived shards, emitted chronologically. A very large `K` is accepted and simply returns every available record; the window never pre-allocates by request size. |

- `200 OK`, `Content-Type: application/x-ndjson; charset=utf-8`,
  `X-Content-Type-Options: nosniff`.
- `X-Sofa-Logs-Truncated: true` only when `tail_lines` really dropped older lines: a window that
  exactly fits the retained records of a newer epoch, with no earlier archived record, reports no
  truncation.
- Empty body with `200 OK` when every epoch is unarchived.
- `400 Bad Request` for an invalid `epoch` or `tail_lines`; a supplied `tail_lines` that is empty,
  non-numeric, zero or negative is invalid (an omitted parameter is not).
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

`decision_cards` includes the pending cards the `RunActor` parked for this host (a merge host has
no `NodeActor` of its own), so a node-scoped read is enough to render its approval gate.

Query parameter `projection=board` returns the same conversation/card view while skipping the
current epoch's log archive, so a board refresh costs one actor read and no blob read. Fields that
only the log archive can populate (the worker/QC session summary) may be omitted in that projection;
clients keep the values they already have.
