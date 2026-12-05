# Tasks: 080b Server Decision Blast Radius & Deep-Link API

TDD order: each story writes a failing test, captures the real RED output below, then implements.

## Story 1 — `answers` passthrough & 400 validation

- [x] T1.1 RED: `TestDecisionRespondPassesStructuredAnswersThrough` posts a multi-select `answers`
  map; observed `SubmitDecisionReq.Answers == nil` and the unknown-question request was not mapped
  to 400.
- [x] T1.2 GREEN: decode `Answers map[string]node.DecisionAnswer` in `handleRespondDecision` and
  pass it to `SubmitDecision`.
- [x] T1.3 GREEN: widen `ErrInvalidDecision` → `400` for `exceeds`, `unknown question`,
  `not declared`, `not a declared`, `single-select`, `single`, `required`, `cannot both`.

**RED output (before implementation):**

```
--- FAIL: TestDecisionRespondPassesStructuredAnswersThrough (0.00s)
    server_test.go:3673:
        Error Trace:	/workspace/internal/server/server_test.go:3673
        Error:      	"map[]" should have 2 item(s), but has 0
        Test:       	TestDecisionRespondPassesStructuredAnswersThrough
        Messages:   	the full answers map must reach SubmitDecision: node.SubmitDecisionReq{CardID:"card-multi", SelectedOption:"", AnswerText:"", Answers:map[string]node.DecisionAnswer(nil), RunPaused:false}
```

## Story 2 — true `O(1)` single-card deep link

- [x] T2.1 RED: `TestDecisionDeepLinkIsConstantTimeOnFinishedRun` requested
  `/api/v1/decisions/card-1?run=run-done&node=worker.a`; the route did not exist (`404`).
- [x] T2.2 GREEN: register `authed.Get("/decisions/{id}", s.handleGetDecision)`.
- [x] T2.3 GREEN: `lookupDecisionCard` reads `GetRunState` (trap projection first) and at most one
  `GetNodeState`; `ListDecisions` is only used for the run-id-only path.
- [x] T2.4 GREEN: enrich the returned card via the topology read model.

**RED output (before implementation):**

```
--- FAIL: TestDecisionDeepLinkIsConstantTimeOnFinishedRun (0.00s)
    server_test.go:3717:
        Error Trace:	/workspace/internal/server/server_test.go:3717
        Error:      	Not equal:
                    	expected: 200
                    	actual  : 404
        Test:       	TestDecisionDeepLinkIsConstantTimeOnFinishedRun
        Messages:   	{"error":"not found"}
```

## Story 3 — `ParentDynamicAddr` blast radius, filters & stable sort

- [x] T3.1 RED: `TestDecisionListBlastRadiusHandlesParentDynamicAddrAndFilters` observed
  `blocking_count == 0`, empty `priority`, and `ListRuns` order instead of the mandated ordering.
- [x] T3.2 GREEN: build the forward adjacency graph including the implicit
  `child -> ParentDynamicAddr` edge; BFS counts non-`SUCCEEDED` downstream nodes and skips expanded
  `dynamic_worker` placeholders.
- [x] T3.3 GREEN: `soleBlockerOfMerge` detection and `P0/P1/P2` derivation.
- [x] T3.4 GREEN: `namespace` enrichment, trap `release-gate` auto-fill, `widget_html` stripping.
- [x] T3.5 GREEN: `namespace`, `category`, `tag`, `priority`, `status`, `run_id`, `count_only`,
  `exclude_widgets` filters and the stable total sort.

**RED output (before implementation, excerpt):**

```
--- FAIL: TestDecisionListBlastRadiusHandlesParentDynamicAddrAndFilters (0.00s)
    server_test.go:3821:
        Error:      	"0" is not greater than or equal to "1"
        Messages:   	a dynamic_worker child must reach merge.main through its ParentDynamicAddr edge
    server_test.go:3823:
        Error:      	Not equal:
                    	expected: "P0"
                    	actual  : ""
        Messages:   	the sole blocker of merge.main must not be scored P2
    server_test.go:3824:
        Error:      	[]string(nil) does not contain "merge.main"
    ...
    Error:      	expected: []string{"card-big", "card-child", "card-arch", "card-sec", "card-ux"}
                	actual  : []string{"card-child", "card-sec", "card-arch", "card-ux", "card-big"}
```

## Story 4 — ticketed zero-egress widget content

- [x] T4.1 RED: `TestDecisionWidgetTicketAndZeroEgressHeaders` got `404` for both the widget and
  ticket routes (unregistered), so `401`/`200`/header expectations failed.
- [x] T4.2 GREEN: register public `GET /runs/{run_id}/decisions/{card_id}/widget` and authed
  `POST /runs/{run_id}/decisions/{card_id}/widget-ticket`.
- [x] T4.3 GREEN: scope tickets to `"decision-widget:"+card_id`; artifact-scoped tickets fail with
  401.
- [x] T4.4 GREEN: serve blob bytes via `BlobStore.Get(key, sha)` with the in-memory `WidgetHTML`
  fallback and the six mandated headers.

**RED output (before implementation, excerpt):**

```
--- FAIL: TestDecisionWidgetTicketAndZeroEgressHeaders (0.00s)
    server_test.go:3897:
        Error:      	Not equal:
                    	expected: 401
                    	actual  : 404
        Messages:   	{"error":"not found"}
    server_test.go:3906:
        Error:      	Not equal:
                    	expected: 401
                    	actual  : 404
        Messages:   	artifact tickets must be cryptographically non-interchangeable with widget tickets: {"error":"not found"}
    server_test.go:3931:
        Error:      	Not equal:
                    	expected: 200
                    	actual  : 404
```

## Regression / gates

- [x] T5.1 Existing decision tests stay green (076b concurrency test updated to the new total order,
  which still proves completion-order independence).
- [x] T5.2 `go test ./internal/server/... -count=1`
- [x] T5.3 `gofmt -l .` prints nothing.
- [x] T5.4 `go vet ./...`
- [x] T5.5 `go test ./... -count=1`
- [x] T5.6 No edits to `internal/server/auth.go`, Actors, or `web/`.

## QC round 1 rework

- [x] T6.1 QC-001: canonicalize `node_addr` through `findNodeSummary` before the single
  `GetNodeState`; `404` when the run topology has no such node. Regression:
  `TestDecisionDeepLinkCanonicalizesAliasedNodeAddress` (alias resolves, ghost address 404s without a
  backend read).
- [x] T6.2 QC-002: run-scoped `GetRunState` failure is recorded in the scoped error slot and mapped by
  `decodeRunBackendError`, and no cards are emitted for that run; the unscoped fan-out stays lenient.
  Regression: `TestDecisionListSurfacesRunScopedStateFailure` (500 for list and count_only, 200 for the
  global sweep).
- [x] T6.3 QC-003: `decisionWidgetHTML` returns an error; `blob.ErrNotFound` → `404`, other
  blob-store/read failures → `500`, in-memory fallback only when `WidgetBlobKey == ""`. Regression:
  `TestDecisionWidgetDistinguishesMissingBlobFromStorageFailure` (digest mismatch → 500, missing key →
  404).
