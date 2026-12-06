# Contract: SEP-3415 webhook subscription surface

`/mcp` Streamable HTTP, JSON-RPC 2.0. All methods are subject to the existing bearer-auth and
`Origin` middleware; the authenticated principal is required.

## `events/subscribe`

Request params:

```json
{
  "name": "sofa.control.event",
  "arguments": { "run_id": "run_1" },
  "delivery": { "mode": "webhook", "url": "https://agent.example/cb", "secret": "whsec_<base64>" },
  "cursor": "v1:epoch-1:12",
  "maxAgeMs": 3600000,
  "ttlMs": 900000
}
```

| Condition | Response |
| :--- | :--- |
| success / renewal | `200` `{"jsonrpc":"2.0","id":...,"result":{"resultType":"complete","id":"sub_...","refreshBefore":"<ISO-8601>","cursor":"v1:...","truncated":false,"deliveryStatus":{...}}}` |
| no authenticated principal | `-32024 Forbidden` |
| unknown `name` | `-32602 InvalidParams` |
| `delivery` missing / `mode != "webhook"` / bad `url` scheme / URL userinfo / bad secret | `-32602 InvalidParams` |
| verification failed | `-32027 CallbackEndpointError`, `data.reason ∈ {connection_refused,timeout,tls_error,http_4xx,http_5xx,challenge_failed}` |
| dispatcher shut down | `-32000` |

`Mcp-Name` handling, when present, is the same `-32020 HeaderMismatch` rule as the other `events/*`
methods.

## `events/unsubscribe`

```json
{ "name": "sofa.control.event", "arguments": { "run_id": "run_1" },
  "delivery": { "url": "https://agent.example/cb" } }
```

Always answers `{"resultType":"complete"}` when authenticated (removing an absent subscription is
idempotent). An `id` field is never accepted as the key: the params object is decoded strictly, so
a request carrying `id` alongside the tuple is rejected with `-32602` and the subscription is left
untouched (as is any other unknown member).

## Delivery

### Occurrence request

```http
POST /cb HTTP/1.1
Content-Type: application/json
webhook-id: msg_ab12cd34ef56_42
webhook-timestamp: 1765035861
webhook-signature: v1,<base64-hmac-sha256>
X-MCP-Subscription-Id: sub_0123456789abcdef

{"eventId":"evt_run_run_1_42","name":"sofa.control.event","timestamp":"...","data":{...},"cursor":"v1:epoch-1:41"}
```

### Verification request

```http
POST /cb
webhook-id: msg_verification_<rand>
webhook-timestamp: <now>
webhook-signature: v1,<base64>

{"type":"verification","challenge":"<nonce>"}
```

A `2xx` JSON body `{"challenge":"<nonce>"}` (constant-time comparison) activates the subscription.
Anything else — non-`2xx`, malformed JSON, mismatch, timeout, redirect — returns `-32027`.

### Gap request

```http
{"type":"gap","cursor":"v1:epoch-1:1200"}
```

Sent before the occurrences of a truncated window; contains no `truncated` field. The advertised
cursor is a *safe* position strictly below the first retained match (`firstSeq - 1`), never below
the subscription's current `watermark` and never at or above a still-pending sequence, so a client
that persists it cannot skip a delivery that has not settled yet. A journal epoch change is not a
truncation: it rebases the subscription (new epoch, `gap` at the new page base, fresh in-flight
state) and any completion belonging to the previous generation is ignored.

## `ttlMs`

Clamping happens in the integer-millisecond domain before any `time.Duration` conversion, so a large
`ttlMs` such as `math.MaxInt64` saturates at `30m` rather than overflowing negative and taking the
`60s` minimum. Omitted → `15m`; `null` → `30m`; `< 60000` → `60s`; `> 1800000` → `30m`. The granted
lifetime bounds network work directly: no attempt starts after `refreshBefore`, an in-flight request
timeout is capped by the remaining lifetime, and backoff never sleeps past it.

## Retry matrix

| Outcome | Action | Watermark |
| :--- | :--- | :--- |
| `2xx` | terminal success | advances |
| `410 Gone`, `413` | terminal, drop | advances |
| other `4xx` (incl. `408`), `3xx` | terminal failure (`http_4xx`) | advances |
| `5xx`, `429` | retry (max 4, exponential) | advances only after success or exhaustion |
| connection refused / DNS / blocked | retry (`connection_refused`) | as above |
| timeout | retry (`timeout`) | as above |
| TLS failure | terminal (`tls_error`) | advances |

HTTP `408 Request Timeout` is a *terminal* `4xx` — it is the origin refusing the request, not a
transport timeout. Only a transport-level timeout (no response) is the retrying `timeout` reason.

Regression matrix (as pinned by `TestSEP3415Webhook_HTTPStatusRetryMatrix`):

| Scenario | Responses | Attempts | `lastError` | Watermark |
| :--- | :--- | :--- | :--- | :--- |
| retry exhaustion | `503` x5 | 5 (stable `webhook-id`) | `http_5xx` | advances after exhaustion |
| transient then success | `429`, then `200` | 2 | — | advances after success |
| request timeout status | `408` | 1 | `http_4xx` | advances |
| gone / oversize | `410` / `413` | 1 | `http_4xx` | advances |

Every attempt of one message reuses the same `webhook-id` and re-signs a fresh
`webhook-timestamp`/`webhook-signature`.

## Dialer policy

| Target | Non-dev | `--dev` | `--dev` + blocked port on loopback |
| :--- | :--- | :--- | :--- |
| public `https://` | allowed | allowed | n/a |
| private LAN (`10/8`, `192.168/16`, `172.16/12`) | allowed | allowed | n/a |
| `169.254.0.0/16`, `fe80::/10` | blocked (`connection_refused`) | blocked | blocked |
| `127.0.0.0/8`, `::1` | blocked | allowed | blocked (`connection_refused`) |
| plaintext `http://` | `-32602` | allowed | allowed |
| any `3xx` redirect | not followed | not followed | not followed |

`delivery.url` must carry no userinfo: any `user:pass@` / `user@` form is rejected with `-32602`
before the endpoint is stored, because `net/http` would replay it as outbound Basic authorization
and the raw string would be persisted. The rejection message never echoes the credential.

The blocked-port set is read through a live `BlockedLocalPorts func() []int` closure at dial time,
never snapshotted. In the production server the closure reads the **bound** public and internal
listener addresses (`Server.publicAddr` / `Server.internalAddr` under the server mutex) rather than
the configured `host:0` placeholders, so a dev server that binds `127.0.0.1:0` still blocks the real
ephemeral ports; the CLI closure appends the live `daprd` gRPC/HTTP ports on the same terms.
