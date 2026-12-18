# Summary — 214a `internal/server` nib/client proxy and state aggregation

## Delivered

- Added `internal/server/nib_proxy.go` with the `NibClient` boundary, `NewNibClient`, and `nibProxy` adapters for Workers list/taint updates, Decision Center list/create/answer operations, and Task status reads with REST error mapping.
- Added `TaskStateCache` in `internal/server/state_cache.go` with active/terminal TTLs, generation fencing, singleflight coalescing, bounded eviction, and deep-cloned snapshots. `handleGetRun` and `handleGetNode` aggregate task `Status`/`ControlVersion`/`ErrorMessage`; reaped 404s preserve RunActor projection, non-404 errors surface through the REST contract, and successful decision answers invalidate the linked task cache.
- Cut Workers and Decisions REST paths over to `nib/client` when `NibClient` is configured, with no legacy Decision or ProcessRegistryActor fallback. Backend reads on the nib path are limited to `GetRunState`/`GetNodeState` for topology and presentation enrichment plus the scoped `ListDecisions` projection used only to recover RunActor trap metadata for cards whose rich fields nib does not store.
- Resolved QC-003 through QC-008:
  - Decision answers resolve and verify `run_id`/`node_addr` ownership before any write; missing or mismatched targets return 404 without calling the nib answer endpoint.
  - Decision listing, lookup, node detail membership, and trap projection are scoped to `OwnerNamespace=sofa` and `OwnerKind=sofa.node`.
  - Simple and structured answers are validated before persistence, so invalid input returns 400 without consuming a pending card.
  - Task-linked answers return the `node.SubmitDecisionResp` contract (`accepted`, `card`, `epoch`, `status`, `auto_resumed`) with structured answers and metadata kind preserved.
  - Node detail Decision membership comes from nib/client when configured.
  - Unscoped nib Decision listings hide deleted runs and exclude terminal runs from pending queries.
- Resolved QC-009 under explicit human authorization with a strictly read-only worker wire projection:
  - `nib/client/types.go`: `WorkerView` gains `used_milli_cpu`, `used_memory_bytes`, `active_leases`, and `reserved_for_drain`; `WorkersResponse` gains `pending_claims` and `active_drain`.
  - `nib/server/handlers.go`: `handleListWorkers` projects sorted leases, resource usage, pending queue, active drain, and reserved-for-drain from `Registry.ListProcesses`.
  - `internal/server/nib_proxy.go`: maps the full projection into the existing Workers REST contract, including device lease ownership, with zero direct registry fallback when `NibClient` is configured.
- Added real `nib/server.PublicHandler` regression coverage in `internal/server/nib_proxy_test.go` for QC-003 through QC-009 and projection assertions in `nib/server/workers_decisions_test.go`.
- Resolved QC-010 through QC-015:
  - `GET /api/v1/runs/{run_id}` and node detail reads now invalidate correlated `TaskStateCache` entries on both `fresh=true` and `Cache-Control: no-cache`, so task status aggregation cannot return a stale snapshot within its TTL.
  - Taskless human trap cards created by nib-enabled `RunActor` are enriched from the scoped RunActor `ListDecisions` metadata projection when `GetRunState.TrapDecisions` and `GetNodeState` omit the card, while nib/client remains authoritative for membership, status, and writes.
  - Decision answer validation now enforces the shared top-level answer byte quota plus trap declared-option/`require_feedback` and arbitration option/context/`clarify_and_rework` rules before calling nib `AnswerDecision`; rejected inputs return 400 and leave cards `PENDING`.
  - Successful run-owned trap answers project the existing `trap_answer` and `run_status` fields (and `accepted`/`card`) while preserving the two-step resume contract.
  - Scoped decision detail and widget lookups honor `node` scope, resolve node aliases, and return 404 for missing runs or missing/mismatched nodes without falling back to legacy decision membership.
  - Run-owned trap answers for `DELETING`/`DELETED` runs fail with 409 conflict (missing runs with 404) before any nib write, leaving the pending decision untouched.
- Added regression tests for QC-010 through QC-015 in `internal/server/nib_proxy_test.go`; `TestNibProxyFreshRunReadsInvalidateTaskCache` uses the `startNibTestHTTP` stub, while the trap, arbitration, and scoped-lookup regressions use a real `nib/server.PublicHandler`.
- Resolved QC-016 through QC-020:
  - Arbitration answer validation now requires the selected expert opinion for `adopt_expert1`/`adopt_expert2` and enforces the existing `approve_e2` checkpoint-sequence, final-SHA, and artifact-SHA fingerprint rules before writing to nib.
  - The decision write path strictly loads scoped RunActor trap metadata; a failed `ListDecisions` read returns an error before validation or nib submission, leaving the card `PENDING`, while read-only projections remain tolerant of enrichment failures.
  - A definitive `ErrRunNotFound` from `GetRunState` now returns 404 before any nib write for both task-linked and run-owned trap decisions.
  - Non-pending nib decisions now return the legacy 409 conflict instead of forwarding a repeated answer, leaving nib's own idempotency behavior unchanged.
  - HTTP answers that omit `run_id` defer node validation of supplied aliases to canonical run-state lookup; valid aliases succeed and mismatched nodes still return 404 without consuming the card.
- Added real `nib/server.PublicHandler` regression tests for QC-016 through QC-020 in `internal/server/nib_proxy_test.go`.

## Constraints Respected

- No changes to `internal/cli/server_cmd.go`, `internal/legacy/**`, `contracts/actors/**`, or TLA+ models.
- `nib/**` changes are limited to the authorized read-only worker wire projection and its unit tests.
- No production test backdoors and no `//nolint` complexity suppressions.
- Existing REST status codes, JSON shapes, and WebSocket projection compatibility are preserved.

## Verification

- `go test ./internal/server/... ./nib/... -count=1` — passed.
- `go run ./cmd/nibboundary ./nib/...` — passed.
- `go run ./scripts/check-go-quality.go` — passed (`0 issues`, incremental mode: 1 direct, 7 affected packages, all tests green).
