# Contract: CLI event pipeline commands

Base transport: raw JSON-RPC 2.0 `POST /mcp` with the standard `Authorization: Bearer` token, plus
`Accept: application/json` for `events/poll` and `Accept: text/event-stream` for `events/stream`.
The CLI never sends `Origin`.

## `sofa runs wait [run_id]`

```
sofa runs wait [run_id] [--output json|outputs] [--reveal-sensitive]
               [--timeout <duration>] [--server <url>] [--token <tok>]
```

1. Resolve `run_id`: positional argument, or when omitted/`-`, the first line of `stdin` (plain id
   or `{"run_id":"..."}`).
2. Tail anchor:

```json
{"jsonrpc":"2.0","id":1,"method":"events/poll","params":{
  "name":"sofa.run.state_changed","arguments":{"run_id":"r1"},"cursor":null}}
```

3. Startup snapshot: `GET /api/v1/runs/r1` with `Cache-Control: no-cache`
   (and `?reveal_sensitive=true` only when `--reveal-sensitive` was passed).
   `404` → no `stdout`, exit `1`.
4. Terminal snapshot → emit and settle. Otherwise stream:

```json
{"jsonrpc":"2.0","id":2,"method":"events/stream","params":{
  "name":"sofa.run.state_changed","arguments":{"run_id":"r1"},"cursor":"v1:abc:7"}}
```

5. `notifications/events/heartbeat` and `notifications/events/active{truncated:true}` trigger a
   `no-cache` snapshot re-check. `404` at that point means `DELETED`. Disconnect reconnects from the
   last cursor, and so does an abrupt disconnect; a stream refusal falls back to `events/poll` with
   the same cursor. Every request id starts from its own random 62-bit seed, because the frozen
   handler admits a stream per `(session="", requestID)` key and a sessionless CLI has no session.
6. Final snapshot on terminal state, then exactly one compact JSON line:

```json
{"run_id":"r1","namespace":"default","status":"SUCCEEDED","nodes":[...],"outputs":{...}, ...}
```

`--output outputs` prints only the `outputs` object (`{}` when deleted). A run deleted mid-wait is
synthetic: it has no namespace, plan hash or timestamps, so it prints exactly
`{"run_id":"r1","status":"DELETED"}` rather than a zero-valued detail document.

Exit: `SUCCEEDED=0`; `FAILED`/`DELETED=1`; usage `2`; timeout `124`; `SIGINT 130`.

## `sofa events watch`

```
sofa events watch [--event <name>[,<name>...]] [--namespace <ns>] [--run <id>]
                  [--target-state <S>] [--cursor <v1:...>] [--once]
                  [--count <N>] [--timeout <duration>] [--server <url>] [--token <tok>]
```

Event names (validated locally, no network call on failure):

`sofa.run.state_changed`, `sofa.decision.requested`, `sofa.decision.resolved`,
`sofa.node.attention_needed`, `sofa.node.board_replied`, `sofa.cluster.capacity_alert`,
`sofa.control.event`.

Subscription selection:

| Flags | `params.name` | `arguments` |
| :--- | :--- | :--- |
| one fine-grained `--event`, no `--target-state` | that name | `namespace?`, `run_id?` |
| none / multiple / `--target-state` | `sofa.control.event` | `event_names?`, `namespace?`, `run_id?`, `target_states?` |

Stream request (cursor omitted or supplied `--cursor`):

```json
{"jsonrpc":"2.0","id":3,"method":"events/stream","params":{
  "name":"sofa.control.event","arguments":{"event_names":["sofa.run.state_changed"],"target_states":["FAILED"]},
  "cursor":"v1:abc:9"}}
```

Each matched `notifications/events/event` is emitted immediately as one compact line:

```json
{"eventId":"...","name":"sofa.run.state_changed","timestamp":"...","cursor":"v1:abc:10","data":{...}}
```

Exit: count reached `0`; `--timeout` first `124`; invalid `--event` `2`; `SIGINT 130`.

## Error matrix

| Condition | stdout | stderr | exit |
| :--- | :--- | :--- | :--- |
| unknown run at startup | — | one error | 1 |
| run FAILED | final JSON line | one error | 1 |
| run deleted mid-wait | deleted JSON line | one error | 1 |
| `--event sofa.bad` | — | one usage error | 2 |
| timeout | — (unless terminal already settled) | one timeout error | 124 |
| stream reconnects | — | — | — |
