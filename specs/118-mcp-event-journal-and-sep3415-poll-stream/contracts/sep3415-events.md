# Contract: SEP-3415 events over Streamable HTTP

All methods are JSON-RPC 2.0 `POST /mcp` requests with the same bearer/Origin guards as every other
MCP call. Responses are plain JSON for `list`/`poll` and `text/event-stream` for `stream`.

## Handshake

`initialize` result `capabilities` includes:

```json
{
  "extensions": {"io.modelcontextprotocol/events": {"listChanged": false}},
  "experimental": {"io.modelcontextprotocol/events": {"listChanged": false}}
}
```

## `events/list`

Request: `{"jsonrpc":"2.0","id":1,"method":"events/list"}`

Result:

```json
{"resultType":"complete","events":[{"name":"sofa.run.state_changed","inputSchema":{...},"delivery":["poll","push"]}]}
```

Exactly seven descriptors, in this order: `sofa.run.state_changed`, `sofa.decision.requested`,
`sofa.decision.resolved`, `sofa.node.attention_needed`, `sofa.node.board_replied`,
`sofa.cluster.capacity_alert`, `sofa.control.event`. No descriptor carries `x-mcp-header`.

## `events/poll`

Request:

```json
{"jsonrpc":"2.0","id":2,"method":"events/poll","params":{
  "name":"sofa.control.event","arguments":{"run_id":"run_1"},"cursor":null,"maxAgeMs":3600000,"maxEvents":100}}
```

Result (`resultType: "complete"`):

```json
{"resultType":"complete","events":[],"cursor":"v1:<epoch>:<tail>","truncated":false,"hasMore":false,"nextPollMs":5000}
```

Rules:

- `cursor: null` (or absent) → `events: []` + tail cursor.
- Event occurrence: `{eventId, name, timestamp, data}`; **never** `cursor`.
- `maxEvents` clamps to `[1, 500]`, default `100`.
- `truncated: true` when the cursor predates the retained window (`MaxJournalAge = 72h`), sits past
  the tail, or names another epoch. The returned `cursor` is then the real journal tail, so the next
  poll can see new events; records older than the retention window are never replayed.
- `nextPollMs`: `5000` if any non-terminal run is known to the ingestor, else `30000`.
- Malformed cursor → `{"code":-32602,...}` and no result.

## `events/stream`

Request:

```json
{"jsonrpc":"2.0","id":7,"method":"events/stream","params":{
  "name":"sofa.control.event","cursor":null,"heartbeatMs":30000}}
```

SSE frames (`event: message`, one JSON-RPC notification per `data:` line):

1. `notifications/events/active`
   `{"cursor":"v1:<epoch>:<tail>","truncated":false,"heartbeatMs":30000,"_meta":{"io.modelcontextprotocol/subscriptionId":"7"}}`
2. `notifications/events/event`
   `{"eventId":"...","name":"...","timestamp":"...","data":{...},"cursor":"v1:<epoch>:<seq>","_meta":{"io.modelcontextprotocol/subscriptionId":"7"}}`
3. `notifications/events/heartbeat`
   `{"cursor":"v1:<epoch>:<seq>","_meta":{"io.modelcontextprotocol/subscriptionId":"7"}}`
4. On shutdown/cancel the handler writes the final JSON-RPC result
   `{"resultType":"complete","StreamEventsResult":true,"reason":"...","cursor":"..."}` and closes the
   stream. `reason` names the real cause: `server_shutdown` (`StopPublic`), `client_cancelled`
   (`notifications/cancelled`) or `client_disconnected` (dropped SSE connection).

`_meta["io.modelcontextprotocol/subscriptionId"]` carries the request id's **logical** value: a string
id `"7"` is reported as `7`, not as the quoted JSON literal.

Streams are keyed by `(Mcp-Session-Id, typed requestId)`. Two sessions may reuse id `7`, and the
string id `"7"` and the numeric id `7` are distinct requests, so a cancellation only terminates the
matching stream. Admission happens before any SSE byte is flushed and under the lock `Close` takes,
so a stream is either drained or refused with HTTP `503`.

Admission is also **exclusive**: a second `events/stream` for a key that already has a live stream is
refused, never admitted. JSON-RPC forbids reusing an id while a request is pending, and replacing the
registry entry would orphan the running stream — it would keep running outside the drain set and
never receive its final `StreamEventsResult`. The refusal is a JSON-RPC error with no SSE body:

```json
{"jsonrpc":"2.0","id":7,"error":{"code":-32600,"message":"Invalid Request: request id 7 already has an open events/stream on this session"}}
```

The already-admitted stream is untouched: it keeps its registry entry and stays reachable by
`StopPublic` drain, `notifications/cancelled` and disconnect.

`heartbeatMs` defaults to `30000` and is clamped to `[5000, 60000]`. `notifications/events/active`
is re-sent with `truncated: true` when a gap is detected mid-stream. There is no `events/unstream`.

## `Mcp-Name` header

Every `events/*` request validates `Mcp-Name` against `params.name`:

- absent → allowed;
- equal → allowed;
- different → HTTP `400`, body
  `{"jsonrpc":"2.0","id":<id>,"error":{"code":-32020,"message":"HeaderMismatch: ..."}}`.

## Errors

| Condition | Code | HTTP |
| :--- | :--- | :--- |
| `Mcp-Name` mismatch | `-32020` | `400` |
| malformed/unsupported cursor | `-32602` | `200` |
| missing/unknown `name` | `-32602` | `200` |
| unknown `events/*` method | `-32601` | `200` |
| JSON body malformed | `-32700` | `400` |
| server shutting down | `-32603` | `503` |
