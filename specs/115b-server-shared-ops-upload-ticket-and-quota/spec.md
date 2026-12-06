# Feature Specification: Server Shared Control-Plane Ops, `Backend.SubmitTrapDecision`, Stateless Single-Use Upload Tickets & Opt-In Fuses

**Feature Branch**: `115b-server-shared-ops-upload-ticket-and-quota`
**Created**: 2026-12-07
**Status**: Implemented
**Input**: Stage 8 blueprint `docs/stage8/115b-server-shared-ops-upload-ticket-and-quota.md`; design
`docs/stage8/mcp-and-sep3415-events-design.md` §2.4, §3.2, §5.1; `docs/stage8/README.md`
contracts #5/#6.

## 1. Problem Statement

Slice `117` exposes eleven write tools over MCP. Every one of them must be backed by the *same*
control-plane operations the REST API already implements, otherwise the MCP server has to copy
handler logic (decision routing, plan upload gates, cache invalidation) into a second package and
the two entry points drift.

Three gaps block that:

1. The REST responder only knows NodeActor cards. Merge hosts and closed-PR workers park their
   `trap` cards on `RunActor.TrapDecisions`, and `server.Backend` has no `SubmitTrapDecision` seam,
   so those cards are unreachable from HTTP today.
2. MCP clients cannot attach a `.sofaplan` binary through a JSON tool call. `POST /api/v1/runs` is
   bearer-authenticated and accepts multipart `envs`/`secrets`, which an MCP agent must never be
   able to inject. A separate, self-authenticating, stateless single-use upload endpoint is
   required, and it must be atomic across replicas without an in-memory used-ticket table.
3. There is no default-off brake on MCP-driven runaway fan-out, and `GET /api/v1/runs/{run_id}`
   always serves the `CachingBackend` projection, so a `sofa runs wait` poller can be pinned to a
   stale `RUNNING` snapshot.

## 2. User Stories

### US1 — Answering any decision card through one shared operation

As an operator (REST) or an MCP agent (slice 117) I must answer a decision card with one call, no
matter whether the card is parked on a NodeActor or on the `RunActor`.

**Acceptance**

- `server.Backend` exposes
  `SubmitTrapDecision(ctx, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error)`.
- `daprBackend` implements it through `run.NewDaprRunClient(...)`/`RunClient.SubmitTrapDecision`.
- `CachingBackend` implements it by delegating and then `InvalidateRun(runID)` (deferred, so a
  failing write still drops the projection).
- `Server.RespondDecision` locates the card via the run's trap-scoped `ListDecisions`; a card owned
  by `RunActor.TrapDecisions` (`trap_pr_closed`, or `trap_human` of a `merge.*` host) is answered
  through `Backend.SubmitTrapDecision`, everything else through `Backend.SubmitDecision`.
- `POST /api/v1/decisions/{id}/respond` keeps its current response body and status codes.

### US2 — Stateless single-use plan upload ticket

As an MCP agent I receive a signed ticket that already names my `run_id`, so uploading the
`.sofaplan` needs no bearer token and can never be redeemed twice.

**Acceptance**

- `PlanUploadTicketSigner` (in `internal/server/mcp_support.go`) mirrors `previewTicketSigner`
  (HMAC-SHA256, `base64url(payload) + "." + base64url(sig)`), signing
  `{run_id, namespace, client_name, exp}` with a `5m` default TTL and a pre-generated `uuid`
  `run_id`.
- `POST /api/v1/runs/upload-tickets/{ticket}` is registered under `/api/v1` but **outside** the
  bearer group; the ticket is the only credential (it is still behind `originAntiCSRFMiddleware`).
- The endpoint accepts a raw `.sofaplan` body only, rejects `Content-Type: multipart/*` with `400`,
  enforces `MaxUploadBytes`, and reuses `plan.LoadArchive`, the host-sandbox gate
  (`!hostSandboxAllowed() && planHasHostSandbox` → frozen `422` text), `PreflightCheck`
  (`422` + `missing_keys`), `sha256` + `BlobStore.Put`.
- `Backend.StartRun` is called with the claim `RunID`, `CreatedBy{Kind: mcp, ClientName}` and
  `MCPLineageDepth: 1`. A replay maps `run.ErrRunConflict` → `409 Conflict`. No in-process
  used-ticket map exists anywhere.
- Success is `201 {"run_id","namespace","status"}`; an invalid, tampered or expired ticket is
  `401`.

### US3 — Default-off MCP fuses and linearized run snapshots

As an operator I want a Switch I can turn on to cap MCP fan-out, and a way for a poller to bypass
the projection cache.

**Acceptance**

- `server.Config` and `sofa server` gain `--mcp-max-lineage-depth` and `--mcp-max-active-runs`,
  both defaulting to `0` (off) and threaded through the dev and distributed configs.
- `Server.CheckMCPRunQuota(ctx, nextDepth)` counts runs whose `CreatedBy.EffectiveKind()` is
  `CallerKindMCP` and whose status is one of `{PENDING, RUNNING, WAITING_HUMAN, PAUSING, PAUSED}`;
  it is mutex-guarded and returns `*MCPQuotaExceededError{Limit, Max, Current}` with
  `Limit ∈ {"mcp_lineage_depth", "mcp_active_runs"}` when exceeded.
- `handleGetRun` honours `Cache-Control: no-cache` (or `?fresh=true`): it calls
  `s.invalidateRunCache(runID)` *before* `GetRunState`.

## 3. Functional Requirements

- **FR-001** `Backend` gains `SubmitTrapDecision`; `CachingBackend`, `memBackend` and
  `fakeRunBackend` are updated in the same change so `go test ./internal/server/...` is green.
- **FR-002** `Server.RespondDecision` is exported and returns a resolution carrying the run id, the
  node address, the routing target and the underlying response payload.
- **FR-003** Trap routing uses the trap-scoped `ListNodeTrapDecisions(runID, nodeAddr)`; a card id
  present there is a RunActor trap card, anything else is a NodeActor card.
- **FR-004** `RunClient` gains `SubmitTrapDecision` (`directRunClient`, `daprRunClient`,
  `RunClientStub`), plus `DecodeSubmitTrapDecisionError` mapping `NOT_FOUND`/`CONFLICT`/
  `INVALID_INPUT` back to `run.ErrRunNotFound`/`run.ErrRunConflict`/`node.ErrInvalidDecision`.
- **FR-005** `PlanUploadTicketSigner` mints `(ticket, expiresAt)` for `(runID, namespace,
  clientName)` and verifies signature, claims scope and expiry with one sentinel error.
- **FR-006** `Server.MintPlanUploadTicket` is the exported seam slice `116`/`117` will call.
- **FR-007** `handleRedeemUploadTicket` never parses query/form `envs`/`secrets`; the only inputs
  are the ticket and the raw body.
- **FR-008** The ticket route is registered before the `authed` group so no bearer token is
  required, and `isReservedPublicPrefix`/UI routing are untouched.
- **FR-009** `StartRunReq.SingleUse` makes `RunActor.StartRun` answer `CONFLICT` when the run is
  already seeded; a half-initialized run still resumes (crash recovery is preserved).
- **FR-010** `StartRunReq.CreatedBy`/`MCPLineageDepth` are persisted in `persistedRunState`,
  projected by `summaryFromState`/`buildRunStateRespLocked`, and inherited by
  `OperatorActor.UpsertRun` when a later summary omits them.
- **FR-011** `CheckMCPRunQuota` is `0`-safe: with both fuses `0` it never lists runs and never
  errors.
- **FR-012** `Cache-Control: no-cache` parsing is case-insensitive and tolerates a comma-separated
  directive list (`max-age=0, no-cache`).
- **FR-013** The upload tail (`LoadArchive` → gates → preflight → blob put → StartRun) is extracted
  into one helper shared by `handleCreateRun` and `handleRedeemUploadTicket`; `POST /api/v1/runs`
  keeps `CallerKindHuman`/depth `0`.
- **FR-014** `gofmt`, `go vet ./...`, `go test ./... -count=1` and
  `go run ./scripts/check-go-quality.go` pass.

## 4. Out of Scope

- The MCP JSON-RPC server itself (`internal/mcpserver`, slice `116`/`117`), including the `-32024`
  cross-scope block and the `-32025` fuse error mapping.
- Minting upload tickets over MCP (a `117` tool) — this slice only provides the signer/endpoint.
- Passing `CallerSource`/`nextLineageDepth` through `fork`/`diverge` (slice `117`).
- Any `082`–`093` IM gateway type, actor or design (Stage 7 Track A is suspended).

## 5. Success Criteria

- `go test ./internal/server/ -run 'TestUploadTicket_|TestServer_RespondDecision|TestMCPQuotaFuse_|TestGetRun_NoCache'`
  passes.
- `go test ./internal/actor/run/ -run 'TestRunActor_StartRunLineage|TestRunActor_StartRunSingleUse'`
  passes.
- A replayed upload ticket answers `409` on a *stateless* server; two servers sharing a `Backend`
  show the same single-use guarantee.
- `Server.CheckMCPRunQuota` with `0/0` never touches `ListRuns` (asserted through the test stub).
