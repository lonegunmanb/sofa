# WebSocket Contract: 060d

The dashboard consumes the existing `/api/v1/ws?run_id=<id>` feed. Slice 060d does not add a
new topic; it defines how the drawer reacts to two existing streams.

## `sofa-events` (log stream)

Each frame is mapped by `logEventFromWSEvent` into a `LogEvent`. Node board activity is
published as log events whose `kind` is:

- `board_message` — the agent called `sofa_post_message`; the drawer must refresh the node
  conversation (debounced 150 ms) and render the new `[Agent]` bubble.
- `human_interjection` — a human posted a board message through the REST API; the drawer
  refreshes the conversation for the selected node.

Frames also carry `node_addr`, `epoch`, `event_id`, `timestamp`, and `text`. Live log lines are
bucketed by both `node.address` and `node.canonical_address` in `RunDetailView`.

## `sofa.run.events` (run/node state stream)

```json
{
  "topic": "sofa.run.events",
  "type": "node_status",
  "run_id": "run-42",
  "node_addr": "worker.plan",
  "epoch": 2,
  "timestamp": "2026-12-04T10:00:00Z",
  "payload": { "node_addr": "worker.plan", "status": "RUNNING", "epoch": 2 }
}
```

- `RunDetailView` updates the node card `status` and `current_epoch` in place.
- When the selected node changes status or epoch, `NodeInspectorDrawer` performs a debounced
  (150 ms) `getNode` refresh, so a `FAILED -> QUEUED_SLOT` wake or an `e1 -> e2` transition is
  reflected without a full page reload.
- An epoch bump never triggers a `404` log banner: the log request omits `?epoch=` and the
  server returns `200 OK` with the archived prefix.

## Ordering and dedupe (drawer)

- Conversation bubbles sort by `timeline_seq`.
- Combined logs sort by `(epoch, timestamp)` and dedupe by `(epoch, event_id)` (falling back to
  a stable feature key for legacy events without `event_id`).
