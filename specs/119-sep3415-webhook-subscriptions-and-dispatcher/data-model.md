# Data model: Slice 119 — SEP-3415 short-TTL webhook subscriptions

## Subscription key

| Field | Source | Notes |
| :--- | :--- | :--- |
| `principal` | request context (`token:<hash>` or `dev-loopback`) | never a raw credential |
| `url` | `delivery.url` | scheme-validated; any userinfo (`user[:pass]@`) is rejected `-32602` |
| `name` | `params.name` | must exist in the 7-event catalogue |
| `canonicalArgs` | `json.Marshal(arguments)` | `encoding/json` sorts map keys, so the encoding is stable |

Derived handle: `id = "sub_" + hex(sha256(principal \x00 url \x00 name \x00 canonicalArgs))[:16]`.

## `webhookSubscription` (process memory only)

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `id` | `string` | stable handle, echoed as `result.id` and `X-MCP-Subscription-Id` |
| `principal`,`url`,`name`,`args` | | key material |
| `secret` | `[]byte` | Base64-decoded active Standard Webhooks key (`24..64` bytes) |
| `previousSecret` | `[]byte` | old key during the 5m rotation grace window |
| `previousUntil` | `time.Time` | end of the dual-sign window |
| `refreshBefore` | `time.Time` | hard expiry (<= 30m after the last renewal) |
| `epoch` | `string` | journal epoch the read position belongs to |
| `scanSeq` | `uint64` | next journal sequence to poll (read position, distinct from the watermark) |
| `watermark` | `uint64` | contiguous safe-to-persist sequence reported to the client (payload `cursor`) |
| `epochGen` | `uint64` | fencing generation; bumped on every epoch change |
| `initialCursor` | `string` | subscribe-time anchor, used as the poll cursor while `epoch == ""` (a zero epoch cannot be encoded) |
| `truncated` | `bool` | truncation observed while resolving the subscribe cursor |
| `pending` | `map[uint64]bool` | in-flight sequences, always same-generation; an absent entry is a resolved or filtered sequence |
| `handled` | `map[uint64]bool` | settled sequences between `watermark` and `scanSeq` |
| `slots` | `chan struct{}` | bounded in-flight window (backpressure on `pollOnce`) |
| `cancel` | `context.CancelFunc` | subscription goroutine lifetime; also cancelled on expiry |
| `lastError` | `string` | six-value enum, shown in `deliveryStatus` |
| `lastSuccessAt` | `time.Time` | last `2xx` delivery |

Each `runDelivery` carries the sequence, the raw occurrence, the captured `epochGen`, the fixed
`webhook-id`, and one of the delivery statuses `pending` / `acked` / `abandoned`.

### Position invariants

- `settle`/`pollOnce` install `pending[seq]` and start the delivery **before** advancing `scanSeq`,
  so a concurrent watermark walk can never observe an in-flight occurrence as pending-absent.
- `advanceWatermarkLocked` walks while `next <= scanSeq && !pending[next]`. A filtered-out sequence
  never enters `pending`, so it resolves as the scan passes it; that is also how a filtered-only
  subscription reaches the tail.
- The payload `cursor` is `EncodeCursor(epoch, watermark)` captured at send time, so an occurrence's
  advertised cursor is the contiguous safe position, not its own sequence.
- Truncation gap cursor: strictly below the first retained match (`firstSeq - 1`), never below
  `watermark`, never at or above a pending sequence.
- Epoch change: bump `epochGen`, clear `pending`/`handled`, rewrite `scanSeq`/`watermark` from the
  new page, and drop stale completions (`runDelivery`/`settle` compare `gen`).

## Verification cache

Key `(principal, url)` -> expiry `now + 30m`. Only successful handshakes are stored; a failed
handshake never activates a subscription and never poisons the cache.

## Requests and responses

```text
events/subscribe({
  name,                         // required, catalogue member
  arguments?,                   // optional filter map
  delivery: { mode: "webhook", url, secret },
  cursor,                       // null => tail; otherwise resume
  maxAgeMs?,                    // narrows the journal age window
  ttlMs?                        // omitted => 15m, null => 30m, else clamped in int64 ms
                                // before conversion: [60000, 1800000]
}) -> {
  resultType: "complete",
  id, refreshBefore, cursor, truncated,
  deliveryStatus?: { lastError?, lastSuccessAt?, pendingCount }
}

events/unsubscribe({ name, arguments?, delivery: { url } })
  -> { resultType: "complete" }   // strict decode: any `id` or unknown member => -32602,
                                  // rejected before the table is touched
```

## Delivery envelope

Occurrence (single event per request):

```json
{
  "eventId": "evt_run_run_1_7",
  "name": "sofa.run.state_changed",
  "timestamp": "2026-12-06T15:44:21Z",
  "data": { "event_name": "sofa.run.state_changed", "run_id": "run_1", "...": "..." },
  "cursor": "v1:epoch-1:4"
}
```

`cursor` is the safe-to-persist watermark at send time, never the event's own sequence.

Gap control envelope (sent before occurrences when the ledger window was evicted):

```json
{ "type": "gap", "cursor": "v1:epoch-1:1200" }
```

Headers on every request (verification and delivery):

| Header | Value |
| :--- | :--- |
| `Content-Type` | `application/json` |
| `webhook-id` | `msg_<subHash>_<seq>` (stable across retries) / `msg_verification_<rand>` |
| `webhook-timestamp` | unix seconds, regenerated per attempt |
| `webhook-signature` | `v1,<b64>` or `v1,<oldB64> v1,<newB64>` during rotation |
| `X-MCP-Subscription-Id` | `<id>` |

## State transitions

```text
subscribe ──validate──► verify (off-lock) ──ok──► register ──► running
                                        └──fail──► -32027 (no registration)

running ──poll(new occurrences)──► pending (ordered)
pending ──2xx | 410/413 | 4 retries──► terminal
terminal head(s) ──► watermark advances contiguously
scanned-but-filtered journal seqs (name/argument mismatch) ──► resolved immediately, never pending
                └─► watermark walks across them even when the poll matched nothing

running ──refreshBefore reached──► expired (removed, delivery stops)
running ──events/unsubscribe─────► removed
running ──Shutdown(ctx)──────────► stopped, goroutines joined
```
