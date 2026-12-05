# Implementation Plan: 080b Server Decision Blast Radius & Deep-Link API

**Spec**: `spec.md` | **Blueprint**: `docs/stage6/080b-server-decision-blast-radius-and-deeplink-api.md`
**Hard file scope**: `internal/server/server.go`, `internal/server/handlers.go`,
`internal/server/server_test.go` only.

## Technical Context

- Go 1.x, `go-chi/chi/v5` router, `net/http` handlers, `testify` assertions.
- Existing `Backend` boundary (`GetRunState`, `GetNodeState`, `ListDecisions`,
  `ListNodeTrapDecisions`, `SubmitDecision`) is unchanged.
- Existing `previewTicketSigner` (`MintPreviewTicket`/`VerifyPreviewTicket`) is reused verbatim;
  `internal/server/auth.go` is NOT modified.
- `node.DecisionCard` is frozen by `080a`; the server adds a read-only projection struct so no
  Actor type changes are needed.

## Design

### 1. Respond passthrough

`handleRespondDecision` decodes `Answers map[string]node.DecisionAnswer` and copies it into
`node.SubmitDecisionReq`. `ErrInvalidDecision` mapping is widened:

- `not found` → `404`
- `exceeds`, `unknown question`, `not declared`, `not a declared`, `single-select`, `single`,
  `required`, `cannot both` → `400`
- everything else → `409`

Sentinel matching uses the existing `matchesSentinel` helper so transport-wrapped Dapr errors keep
their status.

### 2. `O(1)` single-card lookup

`lookupDecisionCard(ctx, runID, cardID, nodeAddrHint)`:

1. `GetRunState(runID)`; search `TrapDecisions` first (run-owned gates).
2. If a node hint exists: canonicalise it through `findNodeSummary`, call `GetNodeState` exactly
   once, match `DecisionCards` by `card_id`. Never touch `ListDecisions`.
3. Otherwise: `ListDecisions(runID, nil)`.
4. Unknown run/node → `404`; other backend failures propagate.

`handleGetDecision` parses `run_id|run` and `node_addr|node`. With both, it calls the helper
directly. With only a run id it decorates the same call path. With neither, it falls back to
`locateDecisionOwner` and then resolves through the helper.

### 3. Widget ticket + zero-egress content

- `POST /runs/{run_id}/decisions/{card_id}/widget-ticket` (authed) locates the card (optionally
  accelerated by `?node_addr=`), requires `HasWidget || WidgetHTML != ""`, and mints
  `MintPreviewTicket(runID, "decision-widget:"+cardID, PreviewTicketTTL)`, returning
  `{ticket, expires_at(RFC3339)}`.
- `GET /runs/{run_id}/decisions/{card_id}/widget` (public) requires a valid ticket for exactly
  `"decision-widget:"+cardID`; artifact tickets fail. Blob bytes come from
  `BlobStore.Get(card.WidgetBlobKey, card.WidgetSHA256)`; in-memory `WidgetHTML` is the fallback
  only when no blob key exists. All six mandated headers are set before `WriteHeader(200)`.
- Missing card, missing blob, or no widget → `404`.

### 4. Blast radius enrichment

Build one run-level graph per Run state:

```
dependents[dep] += n.CanonicalAddress     for dep in n.DependsOn
dependents[n.CanonicalAddress] += n.ParentDynamicAddr   when non-empty
```

BFS downstream from `card.NodeAddr` (excluding the start). A downstream node counts as blocking
when it exists in the run and is not `SUCCEEDED`. A `dynamic_worker` placeholder that has expanded
children is traversed but not counted, avoiding double counting.

`soleBlockerOfMerge`: a reachable `merge` whose upstreams outside the reachable chain are all
non-pending (terminal) and at least one reachable chain upstream is still not `SUCCEEDED`.

Priority:

- `P0`: trap kind, sole blocker of merge, or `blocking_count >= 3`
- `P1`: `blocking_count >= 1` or category `security`/`architecture`
- `P2`: otherwise

Enrichment also fills `namespace` (Run namespace, `default` fallback) and auto-fills
`category = "release-gate"` for trap kinds with an empty category.

Filters (`namespace`, `category`, `tag`, `priority`, `status`, `run_id`, `count_only`,
`exclude_widgets`) run after enrichment. Sort is stable: priority rank, then `blocking_count`
descending, then `created_at` ascending, then `card_id` ascending. One `GetRunState` per listed run
is issued in the same bounded `errgroup` slot as its `ListDecisions`.

## Constitution Check

| Principle | Verdict |
| :--- | :--- |
| I. HCL/golden ownership | PASS — no HCL or planner code touched. |
| II. Actor boundary purity | PASS — server consumes the existing `Backend`; no Actor edits. |
| III. TDD | PASS — every story is RED-first with captured output in `tasks.md`. |
| IV. Security invariants | PASS — HMAC tickets are scope-bound; CSP blocks egress; no new secrets. |
| V. Bounded reads | PASS — one run read per run, single-node read for deep links, no N+1. |
| VI. Zero frontend scope creep | PASS — no `web/` edits. |

## Risks

- The mandated total sort order replaces the previous "ListRuns order" tie-break for cards that are
  otherwise equal. The 076b concurrency test is updated to assert the new deterministic total order
  (still proving completion-order independence).
- Enrichment adds one `GetRunState` per listed run; the bounded fan-out cap continues to apply and
  no per-card actor call is introduced.
