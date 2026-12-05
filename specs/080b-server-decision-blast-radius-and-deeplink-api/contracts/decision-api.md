# Contract: Decision Deep-Link, Respond & Widget API (080b)

Base: `/api/v1`. All authed routes require `Authorization: Bearer <APIToken>` when configured
(constant-time compare). Errors are `{"error": "..."}` with the status codes below.

## `POST /decisions/{id}/respond` — authed

Body: `run_id`, `node_addr`, `selected_option`, `answer_text`, `answers` (see `data-model.md`).

| Condition | Status |
| :--- | :--- |
| Accepted | `200` `node.SubmitDecisionResp` |
| Invalid/malformed JSON | `400` |
| `ErrInvalidDecision` containing `not found` | `404` |
| `ErrInvalidDecision` validation (`exceeds`, `unknown question`, `not declared`, `not a declared`, `single-select`, `single`, `required`, `cannot both`) | `400` |
| Other `ErrInvalidDecision` (version mismatch, already answered, unsupported kind) | `409` |
| Other backend failure | `500` |

## `GET /decisions/{id}` — authed

Query params (aliases in parentheses):

- `run_id` (`run`)
- `node_addr` (`node`)

Lookup strategy:

| Params | Calls |
| :--- | :--- |
| `run_id` + `node_addr` | `GetRunState` once; `GetNodeState(run_id, canonical(node_addr))` **at most once** if the trap projection misses; **never** `ListDecisions` |
| only `run_id` | `GetRunState` + `ListDecisions(run_id, nil)` |
| neither | `locateDecisionOwner` then the run+node path |

The supplied `node_addr` is canonicalized through the run topology (`findNodeSummary`, matching
either `Address` or `CanonicalAddress`) before the single `GetNodeState` call, so an alias never reads
the wrong actor. If the run topology has no such node the request is `404` and the backend is not
called.

Returns one enriched `decisionCardView` (see `data-model.md`). Works for terminal runs and
`ANSWERED`/`INVALIDATED` cards. Unknown card/run/node → `404`.

## `GET /decisions` — authed

Filters: `namespace`, `category`, `tag`, `priority` (`P0|P1|P2`), `status`, `run_id`,
`count_only=true`, `exclude_widgets=true`.

Ordering: priority `P0→P1→P2`, then `blocking_count` descending, then `created_at` ascending, then
`card_id` ascending.

- `count_only=true` → `{"count": N}` where `N` is the post-filter count.
- A run-scoped backend failure → its mapped status (`404` for unknown run, `500` for transport/storage
  faults), never a fake count and never cards whose required topology enrichment failed. The unscoped
  fan-out stays lenient: a single unreadable run is skipped rather than failing the global board.

## `POST /runs/{run_id}/decisions/{card_id}/widget-ticket` — authed

Optional query: `node_addr` (`node`).

- `200` → `{"ticket": "...", "expires_at": "<RFC3339>"}`
- `404` → card unknown or has no widget (`!HasWidget && WidgetHTML == ""`)

Ticket scope: `MintPreviewTicket(run_id, "decision-widget:"+card_id, PreviewTicketTTL)`.

## `GET /runs/{run_id}/decisions/{card_id}/widget?ticket=...` — public, ticket-only

Verification: `VerifyPreviewTicket(ticket, run_id, "decision-widget:"+card_id)`.

| Condition | Status |
| :--- | :--- |
| Valid ticket, blob/HTML present | `200` |
| Missing/invalid ticket, expired ticket, artifact-scoped ticket, other card/run | `401` |
| Unknown card, card without widget, missing blob (`blob.ErrNotFound`) | `404` |
| Blob store unavailable, checksum/digest mismatch, read failure | `500` |

Mandatory response headers (exact):

```
Content-Security-Policy: <ArtifactPreviewCSP>   (contains connect-src 'none')
Origin-Agent-Cluster: ?1
Referrer-Policy: no-referrer
X-Content-Type-Options: nosniff
Cache-Control: private, no-store
Content-Type: text/html; charset=utf-8
```

Blob source: `BlobStore.Get(card.WidgetBlobKey, card.WidgetSHA256)`; `card.WidgetHTML` is served
only when `WidgetBlobKey == ""`.
