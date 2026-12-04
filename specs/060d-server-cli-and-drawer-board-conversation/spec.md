# Feature Specification: 060d — REST board conversation API, cross-epoch logs, CLI `--clear-chat`, and `NodeInspectorDrawer` board conversation

**Feature Branch**: `060d-server-cli-and-drawer-board-conversation`
**Depends on**: `060c` (`NodeActor` conversation persistence, wake-up matrix, `RunActor.RerunNode` `clear_conversation`)
**Blueprint**: `docs/stage6/060d-server-cli-and-drawer-board-conversation.md`

## 1. User stories

### US1 — REST board conversation (P0)

As an operator or external caller (CLI, dashboard) I can read and post node board messages
through semantic REST routes:

- `GET /api/v1/runs/{run_id}/nodes/{node_id}/messages` returns the node's full append-only
  conversation (`conversation`) plus `pending_unreplied_human_count`.
- `POST /api/v1/runs/{run_id}/nodes/{node_id}/messages` records a human board message and lets
  the `NodeActor` wake a `WAITING_HUMAN` (non-trap) or `FAILED` node.
- `POST .../diary-messages` remains a 100% compatible alias for the same handler.
- `GET /api/v1/runs/{run_id}/nodes/{node_id}` embeds the same conversation projection.

### US2 — Cross-epoch seamless logs (P0)

As an operator I can open a node's logs while the node is switching epochs and never see a
`404` banner or lose earlier history:

- Without `?epoch=`, all archived `e1..eN` shards are concatenated in ascending epoch order.
- With `?tail_lines=K`, the newest `K` lines are read newest-epoch-first and then emitted in
  chronological order, with `X-Sofa-Logs-Truncated: true` when older lines were dropped.
- With `?epoch=N`, the legacy single-epoch semantics are preserved (404 when absent).
- Unarchived epochs (e.g. node just entered `e2`) yield `200 OK` with an empty NDJSON body.

### US3 — CLI clear-chat and message aliases (P0)

- `sofa rerun <run> <node> --reason fix --clear-chat` sends `clear_conversation: true`.
- `sofa comment` / `sofa msg` are aliases of `sofa interject`, and the command reports whether
  the node was auto-resumed (`auto_resumed`, `epoch`, `status`).

### US4 — Dashboard board conversation (P0)

As an operator I see a `jjc`-style chat stream inside `NodeInspectorDrawer`:

- `[Human]` and `[Agent]` bubbles ordered by `timeline_seq`, inline answered/pending
  `DecisionCardItem`s, and a `rerun_divider` separating archived rounds (collapsible).
- A bottom chat input sends messages (`Ctrl+Enter` / `Cmd+Enter`) with an optional
  “Wait for confirmation after agent replies” checkbox.
- `SUCCEEDED` disables direct posting and points at the rerun controls; a pending `trap` card
  prompts approval first.
- The `Rerun Node` bar offers `Clear conversation history`.
- Agent replies pushed over WebSocket appear live without losing `e1` history.

## 2. Invariants

1. Posting a board message never bypasses a pending `trap` decision: such posts fail closed with
   `409 Conflict` and mutate nothing.
2. Terminal (`SUCCEEDED`) nodes cannot be woken by chat; `409 Conflict`, state byte-identical.
3. `RunPaused` is derived from the authoritative `RunState.ManualPaused` at request time so a
   manually paused run records messages without dispatching.
4. Cross-epoch log concatenation never emits a `404` when the run and node exist but shards are
   missing; a missing run/node still returns `404`.
5. Concatenated shards are separated by a `\n` when a shard does not end with one, so every line
   stays independently `JSON.parse`-able.
6. `?epoch=N` retains exact single-epoch semantics.
7. `clear_conversation` is passed through verbatim; the backend owns archival semantics.
8. The dashboard renders only the newest 300 log lines by default with a
   “Load earlier logs” control, and requests `tail_lines=500`.
9. `RunDetailView` mutates live-log buckets in place and batches reactivity with
   `queueMicrotask`, never copying the array per token.
10. The dashboard refreshes the drawer on `board_message` / `human_interjection` and on
    `sofa.run.events` node status/epoch changes.

## 3. Acceptance scenarios

- **AS1** `epoch-1.jsonl` holds 2 lines, node is at `CurrentEpoch = 2` with no `epoch-2.jsonl`:
  `GET .../logs` (no `?epoch=`) → `200 OK`, exactly the 2 epoch-1 lines. After writing one
  `epoch-2.jsonl` line → 3 lines in order. `?epoch=2` → 1 line. Unknown node → `404`.
- **AS2** 3 archived epochs and `?tail_lines=2` → newest 2 lines in chronological order plus
  `X-Sofa-Logs-Truncated: true`.
- **AS3** `POST .../messages` and `POST .../diary-messages` against a `WAITING_HUMAN`
  (`request_decision`) node and a `FAILED` node → `200 OK`, node wakes
  (`QUEUED_SLOT`/`RUNNING`, epoch bumped), run reaches `RUNNING`; recorded `RunPaused` mirrors
  `RunState.ManualPaused`.
- **AS4** `POST` against `SUCCEEDED` and `trap_human`/`trap_pr_closed` → `409 Conflict` with a
  readable message and unchanged state.
- **AS5** `POST .../rerun {"reason":"重来","clear_conversation":true}` reaches the backend and
  archives the previous conversation.
- **AS6** `sofa rerun ... --clear-chat` sends `clear_conversation: true`; `sofa comment` / `sofa
  msg` resolve to interject.
- **AS7** The drawer renders `human_message`, `agent_reply`, answered
  `decision_request`/`decision_response`, a `rerun_divider`, and a pending card in
  `timeline_seq` order; a live `board_message` + `assistant_message_delta` after switching to
  `e2` preserves `e1` history, shows no 404 banner, and appends the Agent reply.

## 4. Out of scope

- No HCL, plan, actor or checkpoint changes; 060c owns the actor surface.
- No `internal/actor/**`, `internal/plan/**` or `specs/030-*` edits.
- No new persistence; the conversation is the 060c append-only projection.
