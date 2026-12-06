# Data Model: Slice 115b

## 1. `PlanUploadTicketClaims` (`internal/server/mcp_support.go`)

| Field | JSON | Type | Notes |
|-------|------|------|-------|
| `RunID` | `run_id` | `string` | pre-generated `uuid.NewString()`; the single-use identity of the ticket |
| `Namespace` | `namespace` | `string` | normalized by `config.NormalizeNamespace` at mint time |
| `ClientName` | `client_name` | `string` | sanitized by `session.SanitizeClientName`; becomes `CreatedBy.ClientName` |
| `ExpNano` | `exp` | `int64` | `clock().Add(5m).UnixNano()` |

Envelope: `base64url(JSON(claims)) + "." + base64url(HMAC-SHA256(key, payload))`.

Signing key: `sha256("sofa-plan-upload-ticket-v1:" + apiToken)` when no `PlanUploadSecret` is set,
otherwise the supplied secret; 32 random bytes when neither exists. Distinct domain string from
`sofa-preview-ticket-v1`, so the two ticket families are not interchangeable.

Verification order: envelope shape → base64 decode → HMAC compare (`hmac.Equal`) → JSON decode →
(`RunID != ""`) → expiry. Every failure returns `ErrInvalidUploadTicket`.

## 2. `server.Config` additions

| Field | CLI flag | Default | Semantics |
|-------|----------|---------|-----------|
| `MCPMaxLineageDepth` | `--mcp-max-lineage-depth` | `0` | `0` = fuse off; otherwise reject when `nextDepth > Max` |
| `MCPMaxActiveRuns` | `--mcp-max-active-runs` | `0` | `0` = fuse off; otherwise reject when the MCP active count `>= Max` |

Both are threaded through `devServerConfig` and `distributedServerConfig` unchanged.

## 3. `MCPQuotaExceededError`

| Field | Type | Meaning |
|-------|------|---------|
| `Limit` | `string` | `"mcp_lineage_depth"` or `"mcp_active_runs"` |
| `Max` | `int` | configured limit |
| `Current` | `int` | observed value (requested depth, or the active MCP run count) |

`Error()` renders `mcp quota exceeded: <limit> max=<Max> current=<Current>`. Slice `117` maps the
type to JSON-RPC `-32025`.

## 4. `RunSummary` / `GetRunStateResp` additions (`internal/actor/run/types.go`)

| Owner | Field | JSON | Notes |
|-------|-------|------|-------|
| `RunSummary` | `CreatedBy` | `created_by,omitempty` | `session.CallerSource` |
| `RunSummary` | `MCPLineageDepth` | `mcp_lineage_depth,omitempty` | `uint32`; `0` for human runs |
| `GetRunStateResp` | `CreatedBy` | `created_by,omitempty` | mirrors the persisted state |
| `GetRunStateResp` | `MCPLineageDepth` | `mcp_lineage_depth,omitempty` | mirrors the persisted state |

`persistedRunState` persists both fields. `summaryFromState` and `buildRunStateRespLocked` project
them; `cloneGetRunStateResp` copies the value struct. `OperatorActor.UpsertRun` inherits a non-zero
`CreatedBy`/`MCPLineageDepth` from the existing summary when the incoming one is zero, so a later
status-only upsert cannot erase lineage.

## 5. `StartRunReq` additions

| Field | JSON | Notes |
|-------|------|-------|
| `CreatedBy` | `created_by,omitempty` | normalized (`session.CallerSource.Normalize()`) before persistence |
| `MCPLineageDepth` | `mcp_lineage_depth,omitempty` | `0` for REST/human, `1` for a ticket upload |
| `SingleUse` | `single_use,omitempty` | ticket-only; rejects a replayed run with `CONFLICT` |

## 6. `RespondDecisionRequest` / `DecisionResolution`

| Field | Type | Notes |
|-------|------|-------|
| `RunID` | `string` | resolved by the caller (or `locateDecisionOwner` in the REST handler) |
| `NodeAddr` | `string` | canonical host address of the card |
| `CardID` | `string` | decision card id |
| `SelectedOption` / `AnswerText` | `string` | free-text/single-select answer |
| `Answers` | `map[string]node.DecisionAnswer` | multi-question answers (NodeActor path only) |
| `Target` | `DecisionTarget` | `"run_trap"` or `"node"` |
| `Payload` | `any` | `*run.SubmitTrapDecisionResp` or `*node.SubmitDecisionResp`, written verbatim by REST |

State transitions for a trap card: `pending → answered` inside `RunActor.SubmitTrapDecision`; the
`CachingBackend` drops the run projection immediately afterwards, so the next `GET` re-reads the
actor.

## 7. Error mapping

| Source | Condition | HTTP |
|--------|-----------|------|
| ticket verification | missing/invalid/expired/replay-of-other-run | `401` |
| upload | `Content-Type: multipart/*` | `400` |
| upload | empty or oversized body | `400` |
| upload | `plan.LoadArchive` failure | `400` |
| upload | host sandbox declared, not allowed | `422` (`hostSandboxRejection`) |
| upload | preflight missing keys | `422` + `missing_keys` |
| upload | `run.ErrRunConflict` (ticket replay) | `409` |
| respond | `node.ErrInvalidDecision` | `404`/`400`/`409` per the existing heuristics |
| respond | `run.ErrRunNotFound` | `404` |
| respond | `run.ErrRunConflict` | `409` |
