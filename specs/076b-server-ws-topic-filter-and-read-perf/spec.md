# Feature Specification: REST Read Pruning/Caching, WebSocket `?topics=` Filter, and Static Asset Caching

**Feature Directory**: `specs/076b-server-ws-topic-filter-and-read-perf/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/076b-server-ws-topic-filter-and-read-perf.md` (verbatim authority)

**Depends on**: `076a-actor-dag-topology-and-state-cache` (already landed)

## Goal

Remove the remaining read-path pathologies that make opening `/runs/:runId` expensive, and make the
served SPA cheap to load:

1. **Badge count** (`GET /api/v1/decisions?status=PENDING`) must stop scanning every run and every
   `NodeActor` in history.
2. **Node detail** must be self-contained (host-owned trap cards merged) and must not re-read a
   multi-megabyte `.jsonl` archive on every inspector open.
3. **Run detail** must never leak sensitive `after_steps` output.
4. **WebSocket subscribers** must be able to subscribe to a low-frequency topic without being kicked
   by the fleet-wide streaming token flood.
5. **Static assets** must be cacheable and compressed.

## User Scenarios & Testing

### User Story 1 - O(1)-ish pending badge (Priority: P1)

An operator opens the dashboard; `App.vue` refreshes the pending-decision badge on a timer. The
badge must not fan out to every historical run, and it must not transfer decision-card bodies.

**Acceptance Scenarios**:

1. **Given** 9 terminal runs (`SUCCEEDED`/`FAILED`) and 1 `WAITING_HUMAN` run holding one `PENDING`
   card, **When** `GET /api/v1/decisions?status=PENDING&count_only=true` runs, **Then** the backend
   is queried for exactly that 1 active run and the body is exactly `{"count":1}` (no `decisions`
   key).
2. **Given** the same seed without `count_only`, **When** the badge request runs, **Then** the body
   carries `decisions` with a single card and no terminal run is queried.
3. **Given** `run_id=<absent>&count_only=true`, **When** the run-scoped backend call fails, **Then**
   the response is the usual run-scoped error status, never a silent `{"count":0}`.
4. **Given** no `run_id` and a non-`PENDING` `status` filter, **When** listing runs, **Then** every
   non-`DELETED` run is still queried (unchanged full-list behaviour).

### User Story 2 - Self-contained node detail (Priority: P1)

The Node Inspector opens one node and must receive every decision card that can block it without
issuing a second run-wide listing.

**Acceptance Scenarios**:

1. **Given** a `merge.main` host with a parked RunActor `trap` card, **When** the node detail is
   fetched, **Then** the card appears in `decision_cards` exactly once.
2. **Given** the same card is also present on the `NodeActor` projection, **Then** it is de-duplicated
   by `card_id`.

### User Story 3 - Conversational read performance (Priority: P1)

Repeatedly opening the same node must not re-read and re-parse the whole archive when the archive has
not changed, and `GET /runs/{id}` must not leak sensitive step output.

**Acceptance Scenarios**:

1. **Given** an unchanged current-epoch log, **When** the node detail is fetched twice, **Then** the
   blob is `Get` once and `Stat` at least twice, and both responses carry the same
   `worker_session.runtime.session_id`.
2. **Given** the log grows between requests, **When** the second request runs, **Then** the new session
   id is reflected (no stale cache).
3. **Given** more than 512 distinct `(runID, nodeAddr, epoch)` keys are cached, **Then** the cache
   holds at most 512 entries and evicts the oldest first.
4. **Given** a node summary with a sensitive `after_steps[].output`, **When** `GET /runs/{id}` runs
   without `reveal_sensitive`, **Then** the plaintext never appears in the body; with
   `reveal_sensitive=true` it does; and a later un-revealed request is still masked (the backend state
   is untouched).

### User Story 4 - WebSocket flood isolation (Priority: P1)

A badge/top-bar socket subscribed only to `sofa.run.events` must not be disconnected by the
fleet-wide streaming token deltas.

**Acceptance Scenarios**:

1. **Given** a client subscribed to `{"sofa.run.events"}`, **When** 1000 `sofa-events`
   `assistant_message_delta` frames and then 1 run event are published, **Then** the client is not
   cancelled, receives no `sofa-events` frame, and receives the run event last.
2. **Given** an unfiltered client whose buffer overflows with `*_delta` / `tool_shell_output` frames,
   **Then** the delta frames are dropped and the client is not cancelled.
3. **Given** an unfiltered client whose buffer overflows with a non-delta critical frame, **Then** the
   client is cancelled (strict backpressure preserved).
4. **Given** `?topics=` parsing, **Then** `""` yields "all topics" and
   `" sofa.run.events , ,sofa-events "` yields exactly the two trimmed topics.

### User Story 5 - Cached, compressed assets (Priority: P2)

The embedded SPA must load quickly and revalidate cheaply.

**Acceptance Scenarios**:

1. **Given** `/assets/app.js` with `Accept-Encoding: gzip`, **Then** the response is
   `Cache-Control: public, max-age=31536000, immutable`, `Content-Encoding: gzip`,
   `Vary: Accept-Encoding`, and gunzips to the original bytes with a matching `Content-Length`.
2. **Given** `/` returns a strong `"sha256-…"`-shaped `ETag`, **When** repeated with
   `If-None-Match: <etag>`, **Then** the response is `304` with an empty body and `/` carries
   `Cache-Control: no-cache`.
3. **Given** `/assets/missing.js`, **Then** the response is `404`, never the SPA index.
4. **Given** no `Accept-Encoding: gzip`, **Then** the body is identity, has no `Content-Encoding`, and
   still carries `Vary: Accept-Encoding`.

## Functional Requirements

- **FR-1** `Backend.ListDecisions(ctx, runID, *run.ListDecisionsReq)`; `daprBackend` forwards the
  request (nil → empty request).
- **FR-2** Unscoped `status=PENDING` requests only query runs whose status is `RUNNING`,
  `WAITING_HUMAN`, `PAUSING`, or `PAUSED`, fan out with `errgroup` limited to 8, skip per-run errors,
  and forward `Status` to the actor.
- **FR-3** `count_only` (case-insensitive, trimmed) returns `{"count": n}` only.
- **FR-4** `handleGetNode` merges RunActor-owned trap cards into `decision_cards` de-duplicated by
  `card_id`.
- **FR-5** `readSessionRuntime` caches summarized digests keyed by `(runID, nodeAddr, epoch)` with a
  `(SizeBytes, SHA256)` fingerprint, bounded to 512 FIFO entries; clones are returned so callers
  cannot mutate cached state.
- **FR-6** `handleGetRun` sanitizes `Nodes[].AfterSteps` into a copied slice.
- **FR-7** `renderCtyValue` returns the encoded primitive directly as `json.RawMessage`.
- **FR-8** `defaultWSClientBuffer` is 512; `wsClient` carries an optional topic set; streaming delta
  frames are dropped (not fatal) on overflow; critical frames still cancel.
- **FR-9** `handleWebSocket` parses `?topics=` (comma split, trim, drop empties, nil when empty).
- **FR-10** Static assets are served before the index fallback; `/assets/*` is immutable-cacheable;
  `/` and other SPA routes are `no-cache` + strong ETag with `If-None-Match` 304; text assets gzip
  when accepted; gzip and identity representations never share an ETag.

## Non-Goals / Deferred

- **`?exclude_widgets=true` is intentionally deferred to `080a`/`080b`.** `node.DecisionCard` has no
  `widget_html` field in this slice; `080a` introduces `WidgetHTML`/`HasWidget`/`WidgetBlobKey`/
  `WidgetSHA256` and `080b` adds `exclude_widgets` to the `/api/v1/decisions` contract. Adding the
  field here would create a real file conflict with `080a` (`internal/actor/node/types.go` is
  out of scope for this slice). No no-op query parameter is added.
- No changes to `web/**`, `internal/actor/**`, `internal/blob/**`, `go.mod`/`go.sum`.
- `?tail_lines=` (already implemented by a prior slice) is preserved unchanged; this slice only
  keeps it from regressing.
- No new third-party dependency: `golang.org/x/sync/errgroup` is already a direct dependency.

## Measurable Success Criteria

- A `count_only=true` badge request over 100 seeded runs (97 terminal + 3 active) issues exactly one
  `ListDecisions` call per active run and serializes only `{"count":N}`, and the same query without
  `count_only` prunes identically and returns the same `N` cards
  (`TestListDecisionsHundredRunBadgeMatchesFullPayload`).
- An unscoped PENDING fan-out over several active runs where one run's backend read fails returns
  `200` with the remaining runs' cards, while the run-scoped path still maps the failure
  (`TestListDecisionsUnscopedFanOutSkipsFailedRun`).
- A PENDING fan-out over 12 eligible runs admits at most 8 concurrent run reads, fills that budget
  (8 overlap), never admits a ninth while all slots are held, and still queries every run exactly
  once (`TestListDecisionsFanOutCapsConcurrentRunReads`).
- Card order in the response always follows `ListRuns` order (newest run first), never the order in
  which concurrent run reads complete (`TestListDecisionsPreservesRunOrderAcrossConcurrentReads`).
- A PENDING query keeps PAUSING/PAUSED/RUNNING/WAITING_HUMAN runs and prunes terminal ones
  (`TestListDecisionsPendingIncludesPausingRun`); a DELETED run is never queried for any status
  filter (`TestListDecisionsNonPendingQueryExcludesDeletedRun`).
- `count_only` is trimmed and case-insensitive; only a `true` value selects the count-only shape
  (`TestListDecisionsCountOnlyNormalization`), and cards whose status does not match the requested
  filter are dropped server-side even if a backend returns them
  (`TestListDecisionsFiltersCardsByStatusOnTheServer`).
- Two consecutive node-detail requests over an unchanged ~16 MB JSONL log issue exactly 1 blob `Get`
  and at least one `Stat` each (`TestSessionRuntimeDigestCacheHandlesLargeLog`).
- 1000 streaming deltas against a topic-filtered subscriber cause 0 disconnects.
- `/assets/*` responses are gzip-encoded and `immutable`; `/` revalidation returns `304` with 0 body
  bytes, including for `If-None-Match: *` on an existing representation
  (`TestHandler_IfNoneMatchWildcard`).

## Key Entities

- `sessionRuntimeCacheEntry` — fingerprint (`SizeBytes`, `SHA256`) + cloned `runtimeDigest`.
- `wsClient.topics` — optional set of subscribed topics.
- `gzipCacheEntry` — compressed bytes per static filename.
