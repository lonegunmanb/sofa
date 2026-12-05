# Feature Specification: Decision Blast-Radius Triage, True `O(1)` Deep Link & Ticketed Widget Sandbox

**Feature Branch**: `080b-server-decision-blast-radius-and-deeplink-api`
**Slice**: Stage 6 Batch 14 (3 of 3)
**Status**: Draft
**Blueprint**: `docs/stage6/080b-server-decision-blast-radius-and-deeplink-api.md` (wins over this spec on conflict)
**Upstream design**: `docs/stage6/decision-command-center-design.md` §2.2, §2.4, §2.5, §4

## Problem

`POST /api/v1/decisions/{id}/respond` decodes a local anonymous struct that only understands
`selected_option` and `answer_text`. A frontend that submits the structured multi-question
`answers` map (frozen by `080a`) has that map silently dropped, so a valid answer is rejected or
persisted as empty. The decision board also has no single-card endpoint: opening a shared
`/decisions/{card_id}?run=…&node=…` link forces a fan-out that reads every node of an archived
80-node run. Meanwhile list responses carry no topology-derived urgency, so a child shard of a
`dynamic_worker` stalled in front of `merge.main` ranks the same as a cosmetic question, and the
concept-map HTML is either inlined in JSON (actor/state bloat, no egress control) or rendered
without a ticket scope.

## Personas

1. **Reviewer opening a shared deep link.** Clicks `/decisions/card-42?run=run-7&node=worker.a`
   from Feishu/Slack. The page must resolve the card with one run read plus at most one node read,
   even when the run has finished and holds dozens of answered cards, and must still render an
   `ANSWERED`/`INVALIDATED` card instead of a blank page.
2. **Security lead triaging P0.** Scans the queue and filters by `namespace`, `category`,
   `priority`, and `tag`; needs the card that blocks `merge.main` to be P0, including when the
   stalled unit is a `dynamic_worker` child whose only explicit `DependsOn` edge points at the
   parent placeholder.
3. **Operator rendering a concept map.** Expands the widget preview; the dashboard mints a
   short-lived ticket for exactly `(run_id, card_id)` and the HTML is served with headers that make
   network egress impossible.

## Invariants

- **INV-1 Answers are never dropped.** Every field of the decoded body (`answers`,
  `selected_option`, `answer_text`, `run_id`, `node_addr`) reaches `Backend.SubmitDecision`
  unchanged. A multi-select array and per-question notes survive the HTTP boundary intact.
- **INV-2 Zero fan-out for a located card.** When both `run_id` and `node_addr` are supplied,
  `GET /api/v1/decisions/{id}` calls `GetRunState` once and, only if the trap projection misses,
  exactly one `GetNodeState`. It never calls `ListDecisions`.
- **INV-3 Tickets are cryptographically non-interchangeable.** The widget ticket resource key is
  `"decision-widget:" + card_id`, signed by the existing `previewTicketSigner`. An artifact ticket
  (`artifact_id`) fails verification for a widget, and a widget ticket fails for an artifact.
- **INV-4 Widget responses are zero-egress.** The `/widget` response always carries
  `ArtifactPreviewCSP` (which contains `connect-src 'none'`), `Origin-Agent-Cluster: ?1`,
  `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`,
  `Cache-Control: private, no-store`, and `Content-Type: text/html; charset=utf-8`.
- **INV-5 Dynamic aggregation is transitive.** A `dynamic_worker` child with
  `ParentDynamicAddr = "dynamic_worker.slices"` reaches `merge.main` through the implicit
  `child -> parent` edge, so a stalled child whose sibling shards succeeded is `P0`, not `P2`.
- **INV-6 Read amplification stays bounded.** Enrichment reads one Run state per listed run; it
  never performs a `GetNodeState` per card and never issues a per-card actor call.
- **INV-7 Large HTML never rides the JSON board.** `widget_html` is stripped from list/detail
  JSON whenever `widget_blob_key` is set or `?exclude_widgets=true`, while `has_widget` stays true.

## Failure cases

| Situation | Status |
| :--- | :--- |
| Missing/invalid bearer on authed routes | `401 Unauthorized` |
| Widget request without ticket, bad ticket, or artifact-scoped ticket | `401 Unauthorized` |
| Unknown card / run / node, missing widget blob, no widget on the card | `404 Not Found` |
| Malformed JSON body; unknown question id; single-select with >1 option; undeclared option; empty answers; byte-limit violations | `400 Bad Request` |
| Card already answered/invalidated, version mismatch, unsupported kind | `409 Conflict` |
| Unexpected backend/transport failure | `500 Internal Server Error` |

## Acceptance Criteria (mapped 1:1 to `server_test.go`)

1. **Answers passthrough + 400 validation** — `answers` with a multi-select array and per-question
   notes reaches `SubmitDecision` byte-for-byte and returns `200`; an unknown question id returns
   `400`.
2. **True `O(1)` lookup on a finished run** — `GET /decisions/card-1?run=run-done&node=worker.a`
   returns the enriched `ANSWERED` card, with `ListDecisions` calls exactly `0` and
   `GetNodeState("run-done","worker.a")` called exactly once.
3. **`ParentDynamicAddr` blast radius + filters/sort** — the stalled child card returns
   `blocking_count >= 1` and `priority == "P0"`; `?namespace=`, `?category=security`,
   `?tag=s3-zero-cred`, `?priority=P0` each narrow the set, and ordering is
   `priority → blocking_count desc → created_at asc → card_id asc`.
4. **Ticket + CSP zero-egress headers** — unauthenticated / artifact-scoped widget requests are
   `401`; a minted ticket yields `200` with the exact HTML bytes and every mandated header,
   including `Content-Security-Policy: <ArtifactPreviewCSP>` containing `connect-src 'none'`.
5. **Inline fallback regression** — a `WidgetHTML`-only card (no blob key) still serves through the
   ticketed endpoint.
