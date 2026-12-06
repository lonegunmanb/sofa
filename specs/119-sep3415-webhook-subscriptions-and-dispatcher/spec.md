# Spec: Slice 119 — SEP-3415 short-TTL webhook subscriptions and secure dispatcher

**Feature**: `specs/119-sep3415-webhook-subscriptions-and-dispatcher/`
**Blueprint**: `docs/stage8/119-sep3415-webhook-subscriptions-and-dispatcher.md`
**Design**: `docs/stage8/mcp-and-sep3415-events-design.md` §4.4
**Depends on**: slice `118` (event journal, in-process mirror, `events/list`/`poll`/`stream`).

## 1. Problem statement

A sleeping orchestrator — a top-level supervisor agent, a cloud gateway or a CI controller — cannot
hold an SSE stream open for a run that takes hours, and polling wastes reasoning budget. SEP-3415
`webhook` delivery lets the control plane push events, but a naive implementation would either
persist subscriber secrets in `ConfigActor` (polluting the write-only secret panel forever) or
introduce a new Dapr actor with unenumerable hashed ids.

Slice 119 implements the SEP-3415 Appendix A **short-TTL in-memory soft-state** model: subscriptions
live only in `internal/mcpserver` process memory for at most 30 minutes, the client re-subscribes
with its last cursor to recover after a restart, and a synchronous nonce handshake proves endpoint
ownership before any event is pushed. A contiguous safe-to-persist watermark guarantees a client
never persists a cursor past an event it has not received.

## 2. User stories

- **US1 — Subscribe**: as a remote agent I call `events/subscribe` with
  `{name, arguments?, delivery: {mode: "webhook", url, secret}, cursor, maxAgeMs?, ttlMs?}` and get
  `{resultType: "complete", id, refreshBefore, cursor, truncated, deliveryStatus?}`. Repeating the
  same tuple renews the TTL idempotently and may rotate the secret.
- **US2 — Synchronous verification**: as the control plane I POST a signed
  `{"type": "verification", "challenge": "<nonce>"}` envelope before activating a first-time
  `(principal, url)` subscription, and refuse activation when the endpoint does not echo the nonce.
- **US3 — Ordered push**: as the control plane I push each matching `EventOccurrence` over a secure
  dialer with Standard Webhooks `v1` signatures, retrying out-of-order failures without ever
  advancing the cursor the client is told to persist.
- **US4 — Recover / gap**: as a client whose server restarted, I re-subscribe with my stored cursor
  and receive the backlog from the durable journal; if the ring evicted the window I first receive
  `{"type": "gap", "cursor": "<fresh>"}`.
- **US5 — Unsubscribe**: as a client I call `events/unsubscribe({name, arguments?, delivery: {url}})`
  and the subscription is removed immediately.

## 3. Functional requirements

- **FR-001** `events/list` descriptors advertise `delivery: ["poll", "push", "webhook"]`.
- **FR-002** `events/subscribe` rejects a missing authenticated principal with JSON-RPC `-32024`
  (`Forbidden`).
- **FR-003** `delivery.url` MUST be `https://`; `http://` is accepted only when the server runs in
  `--dev` mode or `--mcp-allow-insecure-webhooks` is set. Any other scheme returns `-32602`.
- **FR-004** `delivery.secret` MUST start with `whsec_`; the remainder MUST standard-Base64 decode to
  `24..64` raw bytes. Otherwise `-32602`.
- **FR-005** `ttlMs` is clamped to `[60_000, 1_800_000]`; omitted defaults to 15m, explicit `null`
  grants the 30m maximum, and the response carries an ISO-8601 `refreshBefore`.
- **FR-006** The subscription key is `(principal, delivery.url, name, canonicalArgs)`; the stable
  handle is `"sub_" + sha256(key)[:16]`.
- **FR-007** A first-time `(principal, url)` subscription synchronously POSTs a signed
  `verification` control envelope with a `5s` timeout and compares the `2xx` JSON
  `{"challenge": "<nonce>"}` in constant time; failure returns `-32027`
  (`CallbackEndpointError`) with `data.reason` from the standard six-value enum.
- **FR-008** Renewing an existing subscription with a new secret keeps the previous secret valid for
  dual signing for `5m`; deliveries in that window carry both `v1,<old>` and `v1,<new>`.
- **FR-009** `MCPWebhookDispatcher` maintains one in-flight window per subscription and only advances
  the cursor echoed in payloads and renewal responses when every lower matching event is `2xx`, was
  rejected terminal (`410 Gone` / `413`), or exhausted `4` exponential-backoff retries.
- **FR-010** Every retry reuses the same `webhook-id` while regenerating `webhook-timestamp` and
  `webhook-signature`; each request carries `X-MCP-Subscription-Id: <id>`.
- **FR-011** HMAC-SHA256 is computed over `msgID + "." + timestamp + "." + body` using the
  **Base64-decoded raw secret bytes**, never the `whsec_` ASCII string.
- **FR-012** On ledger truncation the dispatcher first sends a signed
  `{"type": "gap", "cursor": "<fresh>"}` envelope (without any `truncated` field), then delivers
  occurrences.
- **FR-013** The secure dialer resolves DNS at dial time, validates **every** candidate IP, dials the
  validated `ip:port` directly, ignores `HTTP_PROXY`, and never follows `3xx`
  (`CheckRedirect` → `http.ErrUseLastResponse`).
- **FR-014** Unconditionally blocked: `169.254.0.0/16`, `fe80::/10`, unspecified and multicast
  addresses. Outside `--dev`: `127.0.0.0/8` and `::1`. Inside `--dev`: loopback targets whose port is
  returned by the live `BlockedLocalPorts func() []int` closure (public, internal, daprd gRPC/HTTP).
- **FR-015** `deliveryStatus.lastError` and `-32027 data.reason` use only
  `connection_refused | timeout | tls_error | http_4xx | http_5xx | challenge_failed`; DNS failures
  and blocked targets collapse to `connection_refused` and response bodies are never echoed.
- **FR-016** `events/unsubscribe` accepts only `{name, arguments?, delivery: {url}}` (never `id`) and
  returns `{resultType: "complete"}`.
- **FR-017** `internal/cli/server_cmd.go` adds `--mcp-allow-insecure-webhooks`, passes a live
  `BlockedLocalPorts` closure, and calls `MCPWebhookDispatcher.Shutdown(shutCtx)` in shutdown stage 3
  (after `StopPublic`, before `srv.Stop`).
- **FR-018** Subscriptions expire at `refreshBefore`; an expired subscription stops delivery and is
  removed from the table.

## 4. Out of scope

- No `MCPSubscriptionActor`, no durable subscription table, no `ConfigActor` secret writes.
- No multi-replica shared subscription state (single control-plane instance or session affinity).
- No `082`–`093` IM gateway types, actors or designs; zero imports from that track.
- No change to `internal/mcp` (the worker-side client package).

## 5. Success criteria

- The two mandated TDD suites pass: secure-dialer matrix and verification/dual-sign/watermark.
- `go run ./scripts/check-go-quality.go` is clean (gofmt, `go vet ./...`, `go test ./... -count=1`).
- A restarted dispatcher recovers the backlog from the journal purely from the client cursor.
