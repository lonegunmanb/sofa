# Spec: Slice 118 — MCP event journal and SEP-3415 `poll` / `stream`

**Feature**: `specs/118-mcp-event-journal-and-sep3415-poll-stream/`
**Blueprint**: `docs/stage8/118-mcp-event-journal-and-sep3415-poll-stream.md`
**Design**: `docs/stage8/mcp-and-sep3415-events-design.md` §4.1–§4.3
**Depends on**: slice `116` (Streamable HTTP surface).

## 1. Problem statement

Clients need to observe control-plane progress without polling dozens of REST endpoints. Slice 118
adds a bounded, idempotent, single-actor event ledger plus an in-process read mirror and the
standard single-subscription `SEP-3415` (`io.modelcontextprotocol/events`) `events/list`,
`events/poll` and `events/stream` primitives. Existing `RunActor`, `NodeActor` and
`ProcessRegistryActor` code MUST NOT change: events are derived by state diffing at the read
boundary, so no producer is aware of the ledger.

## 2. User stories

- **US1 — Poll**: as a CLI or agent, I poll `events/poll` with a cursor and receive every new
  fine-grained event exactly once, plus `truncated`/`hasMore`/`nextPollMs` guidance.
- **US2 — Stream**: as a dashboard bridge, I open one `events/stream` subscription (single
  subscription per request) and receive `notifications/events/active`, live
  `notifications/events/event` frames and silent-period heartbeats, then a final
  `StreamEventsResult` on shutdown.
- **US3 — Aggregate**: as a client that cannot multiplex subscriptions, I subscribe to
  `sofa.control.event` and receive every fine-grained event through one cursor.

## 3. Functional requirements

- **FR-001** `internal/actor/mcpjournal` exposes `MCPEventJournalActor("global")` persisting one
  state key `{JournalEpoch, NextSeq, Entries, RecentDedup}`.
- **FR-002** The ledger is bounded by `MaxJournalEntries = 2048` and `MaxJournalAge = 72h`; entries
  are appended with a monotonic `Seq` starting at `1`.
- **FR-003** Append is idempotent per `EventID`: a repeated `EventID` returns the originally assigned
  `Seq` and does not grow the ledger.
- **FR-004** Cursors are encoded `v1:<journal_epoch>:<seq>`. A syntactically invalid cursor is a
  JSON-RPC `-32602`; an expired/epoch-mismatched cursor is a normal result with `truncated: true`.
- **FR-005** `EventIngestor` maintains a bounded in-process mirror (`2048` entries) so `events/poll`
  and heartbeats never contend on the singleton actor during steady state.
- **FR-006** `EventIngestor` derives six fine-grained events by state diff only:
  `sofa.run.state_changed` (status changes only), `sofa.decision.requested` (new `PENDING`),
  `sofa.decision.resolved` (`PENDING` → `ANSWERED`/`INVALIDATED`),
  `sofa.node.attention_needed` (`FAILED`, `FALLBACK_TRIGGERED`, or `CurrentEpoch` increment),
  `sofa.node.board_replied` (`kind == "board_message"` only) and
  `sofa.cluster.capacity_alert` (15s `WorkerLister` sampling, 5m same-key cooldown,
  `process_id = "global"` for queue blockage).
- **FR-007** `events/list` advertises seven descriptors, each with `delivery: ["poll", "push"]` and no
  `x-mcp-header`.
- **FR-008** The `initialize` handshake declares
  `capabilities.extensions["io.modelcontextprotocol/events"] = {"listChanged": false}` and mirrors it
  under `capabilities.experimental`.
- **FR-009** Every `events/*` request validates `Mcp-Name` against `params.name` when present; a
  mismatch returns HTTP `400` with JSON-RPC error `-32020` (`HeaderMismatch`).
- **FR-010** `events/poll` accepts `{name, arguments?, cursor, maxAgeMs?, maxEvents?}` and returns
  `{resultType: "complete", events, cursor, truncated, hasMore, nextPollMs}`; `cursor: null` yields
  `events: []` plus the current tail cursor; occurrence items never serialize `cursor`.
- **FR-011** `nextPollMs` is `5000` while an active (non-terminal) run exists and `30000` otherwise.
- **FR-012** `events/stream` accepts `{name, arguments?, cursor, maxAgeMs?, heartbeatMs?}`, sends
  `notifications/events/active` first (and on a mid-stream gap) with
  `_meta["io.modelcontextprotocol/subscriptionId"] == req.id`, streams
  `notifications/events/event` with per-item `cursor`, and heartbeats every `heartbeatMs`
  (default `30000`, clamped to `[5000, 60000]`).
- **FR-013** No `events/unstream` method exists; cancellation happens via HTTP disconnect,
  `notifications/cancelled`, or `Server.StopPublic`.
- **FR-014** `Server.StopPublic` writes a final `StreamEventsResult` and closes every active stream in
  under `100ms`.
- **FR-015** Payload minimality: event data never contains `question`, `context`, `widget_html`,
  message body text, or `error_message`.
- **FR-016** Board-message handling must classify `sofa-events` by `kind` before decoding the full
  payload and skip every `*_delta` / `tool_*` frame with zero actor calls.

## 4. Out of scope

- Webhook delivery (`events/subscribe` / `events/unsubscribe`) — slice `119`.
- CLI `sofa events watch` and `sofa runs wait` — slice `121`.
- Any change to `RunActor`, `NodeActor`, `ProcessRegistryActor` state machines or their RPCs.
- Every `082`–`093` IM gateway artefact, type, actor and design (suspended; never referenced).

## 5. Success criteria

- The three mandatory tests from the blueprint pass:
  `TestMCPEventJournal_IdempotentDedupEvictionAndTruncatedCursor`,
  `TestEventIngestor_StateDiffBoardReplyAndCapacityCooldown`,
  `TestSEP3415_PollStreamUmbrellaEventAndStopPublicDrain`.
- `gofmt`, `go vet ./...` and `go test ./... -count=1` pass.
- Journal state stays under `2048` entries / `72h` at all times.
