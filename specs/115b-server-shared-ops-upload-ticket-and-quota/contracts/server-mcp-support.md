# Contracts: Slice 115b — shared server operations, upload tickets, fuses

## C1 — `server.Backend.SubmitTrapDecision`

```go
SubmitTrapDecision(ctx context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error)
```

- `daprBackend` resolves `run.NewDaprRunClient(runID, client)` and calls
  `RunClient.SubmitTrapDecision`.
- `CachingBackend` delegates and `defer c.InvalidateRun(runID)`.
- `memBackend` / `fakeRunBackend` record the call and mutate their served projection.
- Domain failures arrive as Go errors: `run.ErrRunNotFound`, `run.ErrRunConflict`,
  `node.ErrInvalidDecision` (invalid input), never as a silent `Accepted: false`.

## C2 — `Server.RespondDecision`

```go
type DecisionTarget string
const (
    DecisionTargetNode    DecisionTarget = "node"
    DecisionTargetRunTrap DecisionTarget = "run_trap"
)

type RespondDecisionRequest struct {
    RunID, NodeAddr, CardID, SelectedOption, AnswerText string
    Answers map[string]node.DecisionAnswer
}

type DecisionResolution struct {
    RunID, NodeAddr string
    Target   DecisionTarget
    Payload  any
}

func (s *Server) RespondDecision(ctx context.Context, req RespondDecisionRequest) (*DecisionResolution, error)
```

Contract:

1. `RunID`/`NodeAddr`/`CardID` are required (`400`-class error otherwise).
2. The owner is resolved with `Backend.ListNodeTrapDecisions(ctx, runID, nodeAddr)`: if any returned
   card has `CardID == req.CardID`, the card is a `RunActor` trap card → `DecisionTargetRunTrap` and
   `Backend.SubmitTrapDecision`.
3. Otherwise → `DecisionTargetNode` and `Backend.SubmitDecision` with `RunPaused` computed from
   `GetRunState` (`ManualPaused`, `PAUSED`, `PAUSING`).
4. `POST /api/v1/decisions/{id}/respond` writes `resolution.Payload` with `200` on success and maps
   errors exactly as before (`node.ErrInvalidDecision` heuristics, `run.ErrRunNotFound` → `404`,
   `run.ErrRunConflict` → `409`).
5. Slice `117` may call `RespondDecision` directly and translate the same errors to MCP.

## C3 — Upload ticket envelope

```
ticket   = base64url(payload) "." base64url(HMAC-SHA256(key, payload))
payload  = {"run_id":"<uuid>","namespace":"default","client_name":"cursor","exp":<unix-nano>}
key      = sha256("sofa-plan-upload-ticket-v1:" + material)
material = configured PreviewSecret | SOFA_API_TOKEN | 32 random bytes   // first non-empty
ttl      = 5m
```

The purpose string is applied to **every** key mode, including a configured `PreviewSecret`. Using
that shared secret verbatim would make the upload key identical to the preview key while both ticket
families share the same envelope shape, letting a preview ticket be redeemed as an upload ticket.

`Mint(namespace, clientName)` generates the `run_id`, normalizes the namespace, sanitizes the client
name, and returns `(ticket, claims, expiresAt, error)`. `Verify(ticket)` returns
`ErrInvalidUploadTicket` for a malformed envelope, bad signature, empty `run_id`, or `exp <= now`.

## C4 — `POST /api/v1/runs/upload-tickets/{ticket}`

| Aspect | Contract |
|--------|----------|
| Auth | ticket only; no bearer token; still behind `originAntiCSRFMiddleware` |
| Body | raw `.sofaplan` bytes, `<= MaxUploadBytes` (default `256 MiB`) |
| Rejected media types | any `multipart/*` declaration → `400`, categorically: the raw, trimmed, case-insensitive value is checked **before** parameter parsing, and an unparseable `Content-Type` is rejected too, so `multipart/form-data; boundary` can never fall through (no `envs`/`secrets` path exists) |
| Host sandbox | `!hostSandboxAllowed() && planHasHostSandbox` → `422` with the frozen `hostSandboxRejection` text |
| Preflight | missing keys → `422 {"error":…, "missing_keys":[…]}` |
| Blob | attempt-unique `runs/<run_id>/plan/plan-<attempt-uuid>.sofaplan`, SHA-256 recorded and passed as `PlanBlobKey` |
| `StartRun` | `RunID: claims.RunID`, `Namespace: claims.Namespace`, `CreatedBy{Kind: mcp, ClientName}`, `MCPLineageDepth: 1`, `SingleUse: true` |
| Replay | `run.ErrRunConflict` → `409 Conflict` |
| Archive ownership | every attempt writes its own key and a rejected attempt deletes **only** its own key, so a losing replay on any replica can never overwrite or remove an accepted run's stored input |
| Fuse tripped | `MCPQuotaExceededError` → `429 {"error":…, "limit":…, "max":…, "current":…}` before any archive is stored or `StartRun` is attempted |
| Success | `201 {"run_id":<claims.RunID>,"namespace":…,"status":…}` |
| Invalid ticket | `401` |

No in-process used-ticket map may exist; the `RunActor` lock is the only single-use authority.

## C5 — `Server.CheckMCPRunQuota`

```go
func (s *Server) CheckMCPRunQuota(ctx context.Context, nextDepth int) error
```

- `MCPMaxLineageDepth > 0 && nextDepth > MCPMaxLineageDepth` →
  `&MCPQuotaExceededError{Limit: "mcp_lineage_depth", Max: depth, Current: nextDepth}`.
- `MCPMaxActiveRuns > 0`: count `ListRuns` entries with
  `CreatedBy.EffectiveKind() == session.CallerKindMCP` and status in
  `{PENDING, RUNNING, WAITING_HUMAN, PAUSING, PAUSED}`; `count >= Max` →
  `&MCPQuotaExceededError{Limit: "mcp_active_runs", Max: …, Current: count}`.
- Both fuses `0` → returns `nil` without calling `ListRuns`.
- Slots are the union of those durable active MCP runs and the local reservations taken by
  redemptions whose run is not listed yet; a reservation is dropped as soon as the run appears
  durably, so a run is never double counted. `CheckMCPRunQuota` is the check-only probe and counts
  reservations, so it never reads a stale count.
- `reserveMCPRunSlot(ctx, runID, nextDepth)` performs the check **and** the reservation under the
  same mutex, so two concurrent calls can never both claim the last remaining slot, and a delayed
  ticket redemption consumes its slot when it is actually redeemed. A run id that already occupies a
  slot is admitted without consuming a second one, which keeps a replay a `409` rather than a `429`.
- `releaseMCPRunSlot(runID)` returns the slot when no run is left behind; a `409` conflict keeps it
  because the pre-existing run owns it.

## C6 — `GET /api/v1/runs/{run_id}` freshness

- `Cache-Control` containing the `no-cache` directive (case-insensitive, comma-separated list
  tolerated) **or** `?fresh=true` → `s.invalidateRunCache(runID)` before `GetRunState`. Every
  `Cache-Control` field line is inspected, since `Header.Get` only returns the first one and repeated
  field lines are equivalent to a single comma-joined value.
- The invalidation must precede the read so `singleflight` cannot serve a snapshot that was already
  in flight before the header was observed.

## C7 — Non-goals

- No MCP JSON-RPC transport, tool schemas, `-32024`/`-32025` mapping (slice `117`).
- No `fork`/`diverge` caller propagation (slice `117`).
- No `082`–`093` IM gateway dependency.
