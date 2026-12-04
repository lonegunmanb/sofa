# Contract: REST read-performance surface (`internal/server`)

Affected endpoints:

- `GET /api/v1/decisions`
- `GET /api/v1/runs/{run_id}`
- `GET /api/v1/runs/{run_id}/nodes/{node_id}`
- `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs`

Authentication is unchanged (`Authorization: Bearer <token>`).

## 1. `GET /api/v1/decisions`

### Query parameters

| Parameter | Type | Semantics |
|---|---|---|
| `run_id` | string | Scope the listing to one run. An unknown run still maps through the normal backend error mapping (404-shaped). |
| `status` | string | Upper-cased `node.DecisionCardStatus`; forwarded to the actor as `ListDecisionsReq.Status` and also post-filtered. Empty means "all statuses". |
| `count_only` | string | Case-insensitive, trimmed; `true` returns only a count. Any other value is falsy. |

### Pruning rule

When `run_id` is empty **and** `status == "PENDING"`, only runs whose status is one of
`RUNNING`, `WAITING_HUMAN`, `PAUSING`, `PAUSED` are queried. `SUCCEEDED`, `FAILED`, `DELETED`
(and any other status) are not queried. Fan-out is bounded to 8 concurrent RPCs and a per-run error
is skipped, except that a `run_id`-scoped request maps the first error to its status.

When `run_id` is empty and `status` is anything else, every non-`DELETED` run is queried (unchanged).

### Responses

`200` with `count_only=true`:

```json
{"count":1}
```

- Exactly one key, `count` (JSON number). No `decisions` key. No card bodies are serialized.

`200` without `count_only`:

```json
{"decisions":[{ "card_id":"...", "...": "..." }]}
```

`404` / `409` / `500` etc.: unchanged run-scoped error mapping, including when `count_only=true`.

## 2. `GET /api/v1/runs/{run_id}`

- `reveal_sensitive=true` (case-insensitive, trimmed) preserves plaintext behaviour.
- Without `reveal_sensitive`, every `Nodes[].AfterSteps[].output` that is sensitive is replaced by
  the literal `"<sensitive>"` and `output_masked` follows the existing after-step view rules.
- The backend's run state is never mutated: the sanitized slice is a copy.

## 3. `GET /api/v1/runs/{run_id}/nodes/{node_id}`

- `decision_cards` is the union of the `NodeActor` card projection and the RunActor-owned trap cards
  parked for the canonical address, de-duplicated by `card_id` (first occurrence wins).
- `projection=board` still skips the archive read.
- Repeated requests over an unchanged current-epoch log must not re-read the blob.

## 4. `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs`

Unchanged by this slice (already implemented):

- `?tail_lines=N` with `N > 0` returns the newest `N` records.
- Response headers on truncation: `X-Sofa-Logs-Truncated: true`, `X-Sofa-Logs-Total-Lines: <total>`.
- No `tail_lines` ⇒ full seamless cross-epoch stream.
