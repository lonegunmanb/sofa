# Tasks: 076b REST Read Pruning/Caching, WS `?topics=`, Static Asset Caching

Legend: every story lists RED (failing test) tasks before GREEN (implementation) tasks. A RED task
records the observed failure reason in the notes below once executed.

## Story 1 — Pruned decision listing (`internal/server`)

- [x] T1.1 RED: extend `memBackend` (`decisionCards`, `decisionCalls`, `decisionRunIDs`) and change
      `ListDecisions` to `(ctx, runID, *run.ListDecisionsReq)` honoring `NodeAddr`/`Status`.
- [x] T1.2 RED: `TestListDecisionsPrunesInactiveRunsAndCountOnly` — 5 `SUCCEEDED`, 3 `FAILED`,
      1 `WAITING_HUMAN` (1 `PENDING` card); assert `{"count":1}` shape and exactly 1 queried run.
- [x] T1.3 RED: `TestListDecisionsCountOnlyKeepsRunScopedErrorSemantics` — `run_id=<missing>` keeps
      the normal error status under `count_only=true`.
- [x] T1.4 RED: `TestListDecisionsWithoutRunIDKeepsFullListForNonPendingStatus` — every
      non-`DELETED` run is queried when `status` is not `PENDING`.
- [x] T1.5 Confirm RED: `go test ./internal/server/ -run TestListDecisions -count=1` fails
      (compile error: `memBackend.ListDecisions` signature mismatch is expected).
- [x] T1.6 GREEN: `Backend.ListDecisions(ctx, runID string, req *run.ListDecisionsReq)`;
      `daprBackend` forwards `req` (`&run.ListDecisionsReq{}` when nil).
- [x] T1.7 GREEN: `handleListDecisions` — prune to active statuses for unscoped `PENDING`,
      `errgroup.SetLimit(8)`, pass `Status`, keep node-addr-free path, `count_only` returns
      `{"count": n}`.
- [x] T1.8 REFACTOR: update the two other `ListDecisions` call sites
      (`locateDecisionOwner`, `findArtifactInRun`) to pass `nil`.

## Story 2 — Self-contained node detail + digest cache

- [x] T2.1 RED: `TestGetNodeMergesHostTrapCardIntoDecisionCards` (dedupe by `card_id`).
- [x] T2.2 RED: `TestSessionRuntimeDigestCacheAvoidsRepeatedBlobReads` with a `countingStore`
      decorator; assert `gets == 1` and `stats >= 2`.
- [x] T2.3 RED: `TestSessionRuntimeCacheInvalidatesOnBlobGrowth` — appended session id wins.
- [x] T2.4 RED: `TestSessionRuntimeCacheBounded` — 600 keys, capacity ≤ 512.
- [x] T2.5 RED: `TestGetRunSanitizesNodeAfterSteps` — masked by default, revealed on request, and
      the second un-revealed GET still masks.
- [x] T2.6 Confirm RED: `go test ./internal/server/ -run 'TestGetNodeMerges|TestSessionRuntime|TestGetRunSanitizes' -count=1`
- [x] T2.7 GREEN: bounded FIFO fingerprint cache + `runtimeDigest.clone()`; `readSessionRuntime`
      Stat-first.
- [x] T2.8 GREEN: `handleGetRun` sanitized copy of `st.Nodes`.
- [x] T2.9 GREEN: `renderCtyValue` returns `json.RawMessage(encoded)` in the primitive branch.
- [x] T2.10 REFACTOR: add `Stat` to the `unreadableBlobStore` stub in `session_runtime_test.go`.

## Story 3 — WS `?topics=` and delta-tolerant backpressure

- [x] T3.1 RED: `TestWSHubTopicFilterDropsUnsubscribedTopics`.
- [x] T3.2 RED: `TestWSHubOverflowDropsStreamingDeltasWithoutKicking`.
- [x] T3.3 RED: `TestWSHubOverflowKicksOnCriticalFrame`.
- [x] T3.4 RED: `TestWSHubSubscribeParsesTopicList`.
- [x] T3.5 RED (recommended): `TestWebSocketTopicsQueryFilter` end-to-end over `httptest`.
- [x] T3.6 Confirm RED: `go test ./internal/server/ -run TestWSHub -count=1` fails
      (compile error: `subscribe` arity).
- [x] T3.7 GREEN: `defaultWSClientBuffer = 512`, `wsClient.topics`, filtered `Publish`,
      delta-drop rule, `?topics=` parsing in `handleWebSocket`.

## Story 4 — Static asset caching, ETag/304, gzip (`internal/webui`)

- [x] T4.1 RED: `TestHandler_AssetsAreImmutableAndGzipped`.
- [x] T4.2 RED: `TestHandler_IndexETagAnd304`.
- [x] T4.3 RED: `TestHandler_MissingAssetStill404`.
- [x] T4.4 RED: `TestHandler_NoGzipWhenNotAccepted`.
- [x] T4.5 Confirm RED: `go test ./internal/webui/ -run TestHandler_ -count=1` fails
      (no `Cache-Control`/`Content-Encoding`/`ETag`).
- [x] T4.6 GREEN: asset-first dispatch, immutable cache, content ETag + `If-None-Match` 304,
      gzip with a per-filename cache, `Vary`, `Content-Length`, HEAD-safe.

## Verification gates

- [x] V1 `gofmt -l .` prints nothing for touched files.
- [x] V2 `go vet ./...`.
- [x] V3 `go test ./internal/server/... ./internal/webui/... -count=1`.
- [x] V4 `go test ./internal/server/... ./internal/webui/... -count=1 -race`.
- [x] V5 `go test ./... -count=1`.

## RED evidence (recorded during implementation)

### Story 1 — `go vet ./internal/server/` after extending `memBackend`

```
vet: internal/server/server_test.go:609:15: cannot use backend (variable of type *memBackend) as
server.Backend value in struct literal: *memBackend does not implement server.Backend
(wrong type for method ListDecisions)
        have ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error)
        want ListDecisions(context.Context, string) (*run.ListDecisionsResp, error)
```

Expected: the tests demand the per-run `Status` scoping that only the new 3-argument backend method
can express, so the old 2-argument `Backend` interface no longer satisfies `memBackend`.

### Story 2 — bundled with Story 1

Same compile failure: the RED tests reference the fingerprint cache
(`sessionRuntimeCacheEntry`, `storeSessionRuntimeDigest`) and the sanitized `handleGetRun` copy that
did not exist yet.

### Story 3 — `go test ./internal/server/ -run 'TestWSHub|TestWebSocketTopicsQueryFilter' -count=1`

```
internal/server/ws_hub_test.go:35:85: too many arguments in call to hub.subscribe
        have (string, map[string]struct{}, func())
        want (string, context.CancelFunc)
internal/server/ws_hub_test.go:68:38: too many arguments in call to hub.subscribe
internal/server/ws_hub_test.go:103:38: too many arguments in call to hub.subscribe
internal/server/ws_hub_test.go:132:29: undefined: parseWSTopics
FAIL    github.com/lonegunmanb/sofa/internal/server [build failed]
```

Expected: topic filtering needs a per-subscriber whitelist and a `?topics=` parser, neither of
which existed.

### Story 4 — `go test ./internal/webui/ -count=1`

```
--- FAIL: TestHandler_AssetsAreImmutableAndGzipped
        gzip: invalid header
--- FAIL: TestHandler_IndexETagAnd304
        Should NOT be empty, but was  (ETag)
--- FAIL: TestHandler_NoGzipWhenNotAccepted
        "" does not contain "Accept-Encoding"   (Vary)
--- FAIL: TestHandler_GzipAndIdentityETagsDiffer
        Should NOT be empty, but was  (ETag)
```

Expected: the legacy handler re-read `index.html` per request and emitted neither cache headers,
validators, nor compressed representations.

### Post-GREEN verification

| Gate | Command | Result |
| --- | --- | --- |
| V1 | `gofmt -l .` | no output (clean) |
| V2 | `go vet ./...` | pass |
| V3 | `go test ./internal/server/... ./internal/webui/... -count=1` | pass |
| V4 | `go test ./internal/server/... ./internal/webui/... -count=1 -race` | pass |
| V5 | `go test ./... -count=1` | pass |

## QC Repair Round (post-review)

QC round 1 accepted three product defects and one test-coverage gap. Each repair was RED first
(reintroduced the pre-fix code, observed the new test fail, then restored the fix).

- [x] **T41** RED: `TestHandler_IdentityAssetETagTracksOwnBytes` — two handlers sharing one
  `index.html` but serving different asset bytes must emit different asset ETags and a changed
  asset must not be answered `304`. Failed against `h.serveFile(..., h.indexETag)`.
- [x] **T42** GREEN: `internal/webui/handler.go` passes an empty validator for non-index files so
  `serveFile` derives the validator from the asset's own bytes.
- [x] **T43** RED: `TestHandler_GzipQualityWeights` — `gzip;q=0.5` / `gzip;q=0.001` must compress,
  `gzip;q=0` / `gzip;q=0.000` must not. Failed against the `strings.Contains(..., "q=0")` prefix test.
- [x] **T44** GREEN: `acceptsGzip` parses the `q` weight with `strconv.ParseFloat` via
  `qualityExplicitlyZero`, treating only weight `<= 0` as a refusal.
- [x] **T45** RED: `TestSessionRuntimeCacheUsesGetRevisionFingerprint` with a `revisionSwapStore`
  decorator that swaps the blob revision between `Stat` and `Get`; the digest must be cached under
  the `Get` revision (`sess-B` then `sess-A`). Failed while the cache used the stale `Stat` meta.
- [x] **T46** GREEN: `readSessionRuntime` caches under the `Get` `ObjectMeta`, falling back to the
  `Stat` meta only when `Get` returned a metadata-less fingerprint and the blob was stat-able
  (`hasFingerprint` helper).
- [x] **T47** RED/GREEN: `TestListDecisionsHundredRunBadgeMatchesFullPayload` — 97 terminal + 3
  active runs; `count_only=true` returns only `{"count":3}` with exactly one `ListDecisions` call per
  active run, and the same query without `count_only` prunes identically and returns the same 3 cards.
  Verified failing with `pruneInactive := false` (100 runs queried).
- [x] **T48** RED/GREEN: `TestListDecisionsUnscopedFanOutSkipsFailedRun` — an injected per-run backend
  error is skipped on the unscoped board (`200` + remaining cards) while the run-scoped request keeps
  its error mapping. Verified failing when the fan-out error is propagated to a `500`.
- [x] **T49** RED/GREEN: `TestSessionRuntimeDigestCacheHandlesLargeLog` — ~16 MB generated JSONL log,
  two real handler reads, exactly 1 `Get` and ≥ 2 `Stat`. Verified failing with the cache store removed
  (`Get` count 2).
- [x] **T50** Reconcile the spec's measurable criteria with the tests that now enforce them
  (`spec.md` Measurable Success Criteria).

### Post-repair verification

| Gate | Command | Result |
| --- | --- | --- |
| V1 | `gofmt -l .` | no output (clean) |
| V2 | `go vet ./...` | pass |
| V3 | `go test ./internal/server/... ./internal/webui/... -count=1` | pass |
| V4 | `go test ./internal/server/... ./internal/webui/... -count=1 -race` | pass |
| V5 | `go test ./... -count=1` | pass |

## QC Repair Round 2 (QC-007 concurrency-cap coverage)

- [x] **T51** RED: `TestListDecisionsFanOutCapsConcurrentRunReads` with a `fanOutGate` wrapper —
  failed with `g.SetLimit(decisionFanOutLimit)` removed (`fan-out admitted more than 8 concurrent
  run reads`) and with `g.SetLimit(4)` (`fan-out never admitted 8 concurrent run reads`).
- [x] **T52** GREEN: the test passes against the shipped `decisionFanOutLimit = 8`; it seeds 12
  eligible runs, asserts the budget is filled exactly, that no ninth read enters while all slots are
  held, that all 12 runs are queried exactly once, and that all 12 cards are returned.
- [x] **T53** QC-008 accuracy: corrected `/.sofa/artifacts/summary.md` to state that the handler
  forwards the status to `RunActor` *and* keeps a defensive card-level filter, and to distinguish a
  failed `Stat` cache lookup from insertion under the `Get` fingerprint.
- [x] **T54** Cited the concurrency test in the spec's Measurable Success Criteria.

### Post-repair verification (round 2)

| Gate | Command | Result |
| --- | --- | --- |
| V1 | `gofmt -l .` | clean |
| V2 | `go vet ./...` | pass |
| V3 | `go test ./internal/server/... ./internal/webui/... -count=1` | pass |
| V4 | `go test ./internal/server/... ./internal/webui/... -count=1 -race` | pass |
| V5 | `go test ./... -count=1` | pass |

## QC Repair Round 3 (QC-009 / QC-010 / QC-011)

- [x] **T55** RED: `TestListDecisionsPreservesRunOrderAcrossConcurrentReads` — `orderedDecisionBackend`
  pins `ListRuns` order and releases run reads in reverse order, so completion order is the inverse
  of list order. Failed against the shared-append fan-out (`cards must stay in ListRuns order even
  when later runs answer first`).
- [x] **T56** GREEN: `handleListDecisions` writes each run's cards into `perRun[i]` / `perCount[i]`
  and flattens in run order after `g.Wait()`, keeping `errgroup.SetLimit(decisionFanOutLimit)`.
- [x] **T57** RED: `TestHandler_IfNoneMatchWildcard` — failed with both 304 assertions (`expected:
  304`) before `etagMatches` recognised the standalone `*`.
- [x] **T58** GREEN: `etagMatches` treats a standalone `*` as matching the already-resolved
  representation; explicit tokens stay exact and a missing asset still 404s.
- [x] **T59** RED/GREEN: `TestListDecisionsPendingIncludesPausingRun` (failed after removing
  `RunStatusPausing`), `TestListDecisionsNonPendingQueryExcludesDeletedRun` (failed after removing
  the DELETED skip), `TestListDecisionsCountOnlyNormalization` (7 subtests failed without
  trim/case-insensitive parsing), and `TestListDecisionsFiltersCardsByStatusOnTheServer` (failed
  after removing the handler's card-level filter, using the new `decisionIgnoreStatus` backend
  switch to return mixed-status cards).
- [x] **T60** Cited the new tests in the spec's Measurable Success Criteria.

### Post-repair verification (round 3)

| Gate | Command | Result |
| --- | --- | --- |
| V1 | `gofmt -l .` | clean |
| V2 | `go vet ./...` | pass |
| V3 | `go test ./internal/server/... ./internal/webui/... -count=1` | pass |
| V4 | `go test ./internal/server/... ./internal/webui/... -count=1 -race` | pass |
| V5 | `go test ./... -count=1` | pass |
