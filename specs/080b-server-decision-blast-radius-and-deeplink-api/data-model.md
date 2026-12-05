# Data Model: 080b

All types are server-side read models or request bodies. No Actor state changes.

## `decisionCardView` (server read model)

`node.DecisionCard` embedded plus enrichment fields:

| Field | JSON | Type | Notes |
| :--- | :--- | :--- | :--- |
| `Namespace` | `namespace,omitempty` | string | From `GetRunStateResp.Namespace`; `default` fallback |
| `Priority` | `priority` | string | `P0` \| `P1` \| `P2` |
| `BlockingCount` | `blocking_count` | int | Real downstream non-`SUCCEEDED` nodes |
| `BlockingNodes` | `blocking_nodes,omitempty` | []string | ≤ 4 deterministic samples |

Embedded cards keep every frozen `080a` field (`card_id`, `run_id`, `node_addr`, `kind`, `status`,
`category`, `tags`, `questions`, `answers`, `has_widget`, `widget_blob_key`, `widget_sha256`,
`snapshot`, `created_at`, …). `widget_html` is emptied when a blob key exists or
`?exclude_widgets=true`; `has_widget` is forced true first.

## `node.DecisionAnswer` (frozen)

| Field | JSON | Type |
| :--- | :--- | :--- |
| `SelectedOptions` | `selected_options,omitempty` | []string |
| `Text` | `text,omitempty` | string |

## Request bodies

### `POST /api/v1/decisions/{id}/respond`

```json
{
  "run_id": "run-7",
  "node_addr": "worker.a",
  "selected_option": "postgres",
  "answer_text": "use postgres 16",
  "answers": {
    "db":  {"selected_options": ["postgres"], "text": "16"},
    "auth": {"selected_options": ["oauth2", "saml"], "text": "both tiers"}
  }
}
```

Every field is copied to `node.SubmitDecisionReq` unchanged.

### `POST /api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket`

No body. Optional query `node_addr=` (alias `node`).

Response `200`:

```json
{"ticket": "<base64url payload>.<base64url hmac>", "expires_at": "2026-12-05T09:00:00Z"}
```

## Response bodies

### `GET /api/v1/decisions`

```json
{
  "decisions": [
    {
      "card_id": "card-1",
      "run_id": "run-7",
      "node_addr": "dynamic_worker.slices[\"0\"]",
      "kind": "request_decision",
      "status": "PENDING",
      "category": "security",
      "tags": ["s3-zero-cred"],
      "priority": "P0",
      "blocking_count": 1,
      "blocking_nodes": ["merge.main"],
      "namespace": "team-x",
      "has_widget": true
    }
  ]
}
```

`?count_only=true` returns `{"count": N}` only.

### `GET /api/v1/decisions/{id}?run_id=&node_addr=`

Single enriched `decisionCardView`, identical shape to a list element.

### `GET /api/v1/runs/{run_id}/decisions/{card_id}/widget?ticket=`

`text/html; charset=utf-8` bytes. Never JSON.

## Graph model

```
dependents map[string][]string
  for n in run.Nodes:
    for dep in n.DependsOn: dependents[dep] = append(..., n.CanonicalAddress)
    if n.ParentDynamicAddr != "": dependents[n.CanonicalAddress] = append(..., n.ParentDynamicAddr)

byAddr            map[string]*NodeRunSummary
expandedParent    set of ParentDynamicAddr values that actually have children
```

Priority derivation:

| Condition | Priority |
| :--- | :--- |
| `kind ∈ {trap_human, trap_pr_closed}` | P0 |
| reachable `merge` with only-chain blocker | P0 |
| `blocking_count >= 3` | P0 |
| `blocking_count >= 1` or `category ∈ {security, architecture}` | P1 |
| otherwise | P2 |
