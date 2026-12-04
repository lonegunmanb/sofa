# Contract — WS URL, topics and reconnect

## URL grammar
`connectWS(runId?, onEvent | callbacks, opts?: { topics?: string[]; autoReconnect?: boolean })`

| runId | topics | URL |
| --- | --- | --- |
| `"run-42"` | omitted / `[]` | `/api/v1/ws?run_id=run-42` |
| `undefined` | `["sofa.run.events"]` | `/api/v1/ws?topics=sofa.run.events` |
| `"run-42"` | `["sofa.run.events","sofa-events"]` | `/api/v1/ws?run_id=run-42&topics=sofa.run.events%2Csofa-events` |

- Topics are comma-joined after `encodeURIComponent` so a comma inside a name cannot create a second topic.
- An empty `topics` array is equivalent to omitted.
- The legacy `/api/v1/ws?run_id=<id>` byte sequence MUST never gain a `topics` parameter implicitly.

## Protocols
Unchanged: `['sofa.v1', 'sofa.bearer.<base64url(token)>']` (token empty ⇒ `['sofa.v1']`).

## Reconnect
| Event | Behavior |
| --- | --- |
| `open` | attempt resets to 0, status `open` |
| `error` | status `error`; no direct timer (the closing handshake always follows) |
| `close` while `closedByUser === false` and `autoReconnect !== false` | schedule after `BACKOFF[min(attempt, 3)]` where `BACKOFF = [500, 1000, 2000, 5000]` ms, then `attempt += 1` |
| `close()` | set `closedByUser`, clear pending timer, close socket; later `onclose` never reconnects |
| unmount / run switch | call `close()` before opening the next connection |

`autoReconnect: false` disables scheduling but still reports status transitions.

## Consumers
| Consumer | topics | reconnect |
| --- | --- | --- |
| `App.vue` global feed | `['sofa.run.events']` | on |
| `RunsView.vue` | `['sofa.run.events']` | on |
| `DecisionsView.vue` | `['sofa.run.events']` | on |
| `RunDetailView.vue` | omitted (needs `sofa-events` deltas) | on |
