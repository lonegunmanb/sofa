# Implementation Plan: Slice 115b

**Branch**: `115b-server-shared-ops-upload-ticket-and-quota`
**Spec**: `specs/115b-server-shared-ops-upload-ticket-and-quota/spec.md`
**Blueprint**: `docs/stage8/115b-server-shared-ops-upload-ticket-and-quota.md` (§1–§4)

## Constitution Check

| Principle | Status | Notes |
|-----------|--------|-------|
| I. Spec-first, no code before spec | PASS | `spec.md`/`plan.md`/`research.md`/`data-model.md`/`contracts/`/`quickstart.md`/`tasks.md` written before any production edit |
| II. Strict TDD (Red before Green) | PASS | Server + run-actor RED tests authored, observed failing, evidence recorded in `tasks.md` |
| III. Pure core & boundary isolation | PASS | the signer is a pure HMAC value helper; `handleRedeemUploadTicket` only talks to the `Backend`/`blob.Store` consumer interfaces already injected into `Config` |
| IV. Runtime enforcement over prompt trust | PASS | single-use is enforced by the `RunActor` lock (`run.ErrRunConflict`), never by a client-side check; fuses are server-side counters, not prompt instructions |
| V. Single-node / distributed parity | PASS | the ticket route and `RespondDecision` sit above `Backend`, so both `daprBackend` and the in-process test backend share one code path; the `RunActor` conflict guard runs identically embedded or distributed |
| VI. Research-first & surgical sizing | PASS | existing `previewTicketSigner`, `CachingBackend`, `ListNodeTrapDecisions`, `StartRun` resume semantics and `handleCreateRun` were read before the design; scope is one blueprint |
| Legacy JSON compatibility | PASS | `StartRunReq.SingleUse` is `omitempty`; zero `CreatedBy`/`MCPLineageDepth` means human/depth 0, so old persisted state and old clients behave exactly as before |
| No `golden` re-implementation | PASS | no HCL/variable/DAG code touched |
| No git operations by the agent | PASS | host owns checkpoints/commits; no git command run |

No violations; **Complexity Tracking** is empty.

## Exact Files

| File | Change |
|------|--------|
| `internal/server/mcp_support.go` | Create: `PlanUploadTicketClaims`, `PlanUploadTicketSigner` (mint/verify), `ErrInvalidUploadTicket`, `Server.MintPlanUploadTicket`, `handleRedeemUploadTicket`, `MCPQuotaExceededError`, `Server.CheckMCPRunQuota` |
| `internal/server/server.go` | `Config.MCPMaxLineageDepth`/`MCPMaxActiveRuns`; `Server.uploadSigner` + `mcpQuotaMu`; signer construction in `New`; ticket route outside the bearer group |
| `internal/server/handlers.go` | `Backend.SubmitTrapDecision` + `daprBackend` impl; `RespondDecisionRequest`/`DecisionResolution` + `Server.RespondDecision`; `handleRespondDecision` delegates; `startRunFromPlan` helper extracted from `handleCreateRun`; `no-cache` bypass in `handleGetRun` |
| `internal/server/state_cache.go` | `CachingBackend.SubmitTrapDecision` delegating + deferred `InvalidateRun` |
| `internal/cli/server_cmd.go` | `--mcp-max-lineage-depth`, `--mcp-max-active-runs`; threaded through `devServerConfig` and `distributedServerConfig` |
| `internal/actor/run/types.go` | `RunSummary.CreatedBy`/`MCPLineageDepth`; `StartRunReq.CreatedBy`/`MCPLineageDepth`/`SingleUse`; `GetRunStateResp.CreatedBy`/`MCPLineageDepth`; `SubmitTrapDecisionReq.Source`; `RunClient.SubmitTrapDecision` + stub/direct/dapr impls; `DecodeSubmitTrapDecisionError` |
| `internal/actor/run/run_actor.go` | persist lineage in `persistedRunState`; project it in `summaryFromState`/`buildRunStateRespLocked`/`cloneGetRunStateResp`; set it in `StartRun`; `SingleUse` conflict guard (pre-check + under-lock re-check) |
| `internal/actor/run/operator_actor.go` | `UpsertRun` inherits `CreatedBy`/`MCPLineageDepth` when the incoming summary omits them |
| `internal/server/mcp_support_test.go` | Create: the 4 blueprint RED tests |
| `internal/server/server_test.go` | `memBackend`: `SubmitTrapDecision`, `submitTrapCalls`, `SingleUse` duplicate → `run.ErrRunConflict`, lineage on `StartRun` |
| `internal/server/state_cache_test.go` | `fakeRunBackend.SubmitTrapDecision` (records the write, mutates the served projection) |
| `internal/actor/run/run_test.go` | `TestRunActor_StartRunLineagePersistedAndInherited`, `TestRunActor_StartRunSingleUseRejectsReplay` |

## Helper Signatures

```go
// internal/server/mcp_support.go
type PlanUploadTicketClaims struct {
    RunID      string `json:"run_id"`
    Namespace  string `json:"namespace"`
    ClientName string `json:"client_name"`
    ExpNano    int64  `json:"exp"`
}

type PlanUploadTicketSigner struct { /* secret, clock, ttl */ }

func NewPlanUploadTicketSigner(secret []byte, apiToken string, clock func() time.Time, ttl time.Duration) (*PlanUploadTicketSigner, error)
func (s *PlanUploadTicketSigner) Mint(namespace, clientName string) (ticket string, claims PlanUploadTicketClaims, expiresAt time.Time, err error)
func (s *PlanUploadTicketSigner) Verify(ticket string) (PlanUploadTicketClaims, error)

var ErrInvalidUploadTicket = errors.New("server: invalid plan upload ticket")

type MCPQuotaExceededError struct {
    Limit   string // "mcp_lineage_depth" | "mcp_active_runs"
    Max     int
    Current int
}
func (e *MCPQuotaExceededError) Error() string

func (s *Server) MintPlanUploadTicket(namespace, clientName string) (string, PlanUploadTicketClaims, time.Time, error)
func (s *Server) CheckMCPRunQuota(ctx context.Context, nextDepth int) error

// internal/server/handlers.go
type RespondDecisionRequest struct {
    RunID          string
    NodeAddr       string
    CardID         string
    SelectedOption string
    AnswerText     string
    Answers        map[string]node.DecisionAnswer
}
type DecisionResolution struct {
    RunID    string
    NodeAddr string
    Target   DecisionTarget // DecisionTargetRunTrap | DecisionTargetNode
    Payload  any            // *run.SubmitTrapDecisionResp | *node.SubmitDecisionResp
}
func (s *Server) RespondDecision(ctx context.Context, req RespondDecisionRequest) (*DecisionResolution, error)
```

## Data Flow

```
MCP client (slice 117)                     REST operator
        │                                        │
        │ MintPlanUploadTicket(ns, client)       │ POST /decisions/{id}/respond
        ▼                                        ▼
 POST /api/v1/runs/upload-tickets/{ticket}   Server.RespondDecision
        │  verify HMAC + exp                       │ ListNodeTrapDecisions(run, host)
        │  reject multipart                         ├─ hit  → Backend.SubmitTrapDecision ─┐
        ▼                                           └─ miss → Backend.SubmitDecision      │
 startRunFromPlan(planPath, claims.RunID, …)                                             │
        │  LoadArchive → hostSandbox → Preflight → sha256 → BlobStore.Put                 │
        ▼                                                                                │
 Backend.StartRun{SingleUse:true, CreatedBy{mcp,…}, MCPLineageDepth:1}                    │
        │                                                                                │
        ▼                                                                                │
 RunActor.StartRun  ── seeded already? ──▶ CONFLICT ──▶ 409                                │
        │                                                                                │
        ▼                                                                                │
 persistedRunState{CreatedBy, MCPLineageDepth} ──▶ summaryFromState ──▶ OperatorActor      │
                                                                                          │
 GET /api/v1/runs/{id}  ── no-cache? ──▶ invalidateRunCache ──▶ GetRunState ◀───────────────┘
                                                              (CachingBackend.SubmitTrapDecision
                                                               invalidates the projection)
```

## Decisions

- **D1** Ticket verification failure always answers `401` (never `404`), so a caller cannot probe
  which tickets exist.
- **D2** `SingleUse` only conflicts once the run is *seeded*; a crash between the RUNNING commit and
  the seeding fan-out still resumes, so the blueprint's single-use rule never converts a recoverable
  failure into a permanent `409`.
- **D3** Trap routing is decided by the trap-scoped listing (one RPC), not by the `trap_type` suffix,
  because both `trap_pr_closed` worker cards and merge-host `trap_human` cards live in the same
  slice and the listing is the authoritative owner.
- **D4** `startRunFromPlan` returns a `*planStartError{status, payload}` so both callers keep their
  exact status codes (`400`/`409`/`422`) without duplicating the gate order.
- **D5** `CheckMCPRunQuota` is *not* wired into the ticket endpoint: the blueprint scopes the fuse to
  the MCP tool surface (slice `117`), and enabling it here would silently change REST behaviour.
- **D6** The upload signer derives its key from `sha256("sofa-plan-upload-ticket-v1:"+apiToken)`,
  a distinct domain string from the preview ticket, so a preview ticket can never be replayed as an
  upload ticket.

## Complexity Tracking

_(empty)_
