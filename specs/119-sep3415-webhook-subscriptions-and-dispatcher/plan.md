# Plan: Slice 119 — SEP-3415 short-TTL webhook subscriptions and secure dispatcher

**Blueprint**: `docs/stage8/119-sep3415-webhook-subscriptions-and-dispatcher.md`
**Depends on**: `118` (`EventIngestor.Poll`/`ResolveCursor`, `events/list|poll|stream`).

## Constitution check

| Gate | Verdict |
| :--- | :--- |
| Pre-task investigation | Done: read `docs/stage8/README.md`, design §4.4, slice blueprint, `internal/mcpserver` (events RPC, ingestor, handler lifecycle), `internal/server` MCP wiring, `internal/cli/server_cmd.go` shutdown, `mcpjournal` cursor semantics, `daprhost.Manager` port getters. |
| No spec, no code | `spec.md` authored before any RED test; RED tests precede production code. |
| Anti-monolith | One dialer file, one dispatcher file, one RPC file; three small wiring edits. |
| TDD | Every production phase is preceded by a failing test task. |
| `golden` reuse | No HCL/DAG capability is touched or re-implemented. |
| Actor intrusion | No new actor; `RunActor` / `NodeActor` / `ProcessRegistryActor` untouched. |
| 082–093 | Zero imports, zero references. |
| Runtime safety | No prompt-level enforcement; delivery is fenced by IP/port validation and signature checks. |

## File plan

| File | Action | Responsibility |
| :--- | :--- | :--- |
| `internal/mcpserver/webhook_dialer.go` | create | `WebhookDialer`: dial-time DNS validation of all candidate IPs, hard-blocked ranges, dev loopback port blocking, no redirect, no proxy, six-value error classification, URL policy. |
| `internal/mcpserver/webhook_dispatcher.go` | create | `MCPWebhookDispatcher`: short-TTL in-memory subscription table, verification cache, Standard Webhooks signing (incl. dual sign), contiguous safe-to-persist watermark, bounded retries, `gap` envelope, reaper/`Shutdown`. |
| `internal/mcpserver/events_webhook_rpc.go` | create | `events/subscribe` / `events/unsubscribe` JSON-RPC handlers, principal and parameter validation, `-32024` / `-32602` / `-32027` mapping. |
| `internal/mcpserver/events_rpc.go` | modify | Advertise `webhook` delivery, extend params with `delivery`/`ttlMs`, extend error payload with `data`, route the two new methods. |
| `internal/mcpserver/server.go` | modify | Accept webhook/dialer policy, build the dispatcher alongside the ingestor, expose `Webhooks()`, shut it down in `Close`. |
| `internal/server/server.go` | modify | Thread `MCPAllowInsecureWebhooks` + live `MCPWebhookBlockedLocalPorts` through to the MCP handler and expose `MCPWebhookDispatcher()`. |
| `internal/cli/server_cmd.go` | modify | `--mcp-allow-insecure-webhooks`, live blocked-port closure, shutdown stage 3 drain. |
| `internal/mcpserver/webhook_test.go` | create | Secure-dialer matrix + verification/dual-sign/watermark/backlog/gap tests (RED first). |
| `internal/mcpserver/sep3415_events_test.go` | modify | Update the frozen descriptor assertion to the new three-mode delivery list. |

## Data flow

```
EventIngestor (118 mirror/journal)
        │  Poll(name, args, cursor)
        ▼
MCPWebhookDispatcher ── per-subscription goroutine (short TTL, expiry reaper)
        │  enqueue matching occurrences (ordered)
        ▼
  in-flight window ── contiguous watermark (only acked head advances)
        │
        ├── POST EventOccurrence {cursor: watermark}  (Standard Webhooks v1 HMAC)
        └── POST {"type":"gap","cursor":fresh} on truncation
                │
                ▼
        WebhookDialer (dial-time DNS pin, blocked ranges/ports, no 3xx, no proxy)
```

Subscribe is linearized as: validate → **off-lock** synchronous verification → resolve cursor →
register under lock. Renewal never re-verifies a still-cached `(principal, url)`.

## Decisions

- **D1 — In-memory only.** The table is a `map` guarded by one mutex; a goroutine per subscription
  owns polling and delivery workers. Nothing is persisted, so a restart simply re-subscribes with a
  cursor (FR-018/design §4.4.1).
- **D2 — Watermark by queue order, not `seq+1`.** Matching events are not numerically contiguous
  (the journal is shared with non-matching names), so the watermark walks an ordered in-flight queue:
  the head advances only when terminal, then the next head may advance in the same pass.
- **D3 — Payload cursor = current watermark.** The occurrence's own cursor is not serialized in
  `EventOccurrence` (`json:"-"`); the webhook body carries the safe-to-persist watermark instead,
  which is exactly what a client must store (FR-009/FR-010).
- **D4 — Dial happens once per request attempt.** `Transport.DialContext` performs the DNS
  resolution and IP validation, so a DNS rebind between resolve and connect cannot redirect the
  socket. `Proxy` is nil so environment proxies cannot bypass the checks.
- **D5 — Port blocking is dev-only and target-local.** `BlockedLocalPorts` is evaluated on every dial
  (stage 3 requirement: daprd ports only exist after `mgr.Start`). A port is blocked only when the
  validated address is loopback, so a remote callback that happens to share a port number is not
  silently dropped.
- **D6 — Verification is idempotent, so no singleflight.** A duplicate handshake to the same endpoint
  is harmless (each carries a fresh nonce); the cache is updated only on success.
- **D7 — Terminal non-retry statuses.** `2xx` succeeds; `410`/`413` advance the watermark without
  further retries; other `4xx`/`3xx` are terminal failures; `5xx`/`429`/network errors retry up to
  four times with exponential backoff.
- **D8 — `gap` is synchronous.** It is delivered on the subscription goroutine before new
  occurrences are enqueued, so ordering is guaranteed without a second queue.

## Complexity tracking

None: every change is confined to `internal/mcpserver`, three wiring points and one CLI flag.
