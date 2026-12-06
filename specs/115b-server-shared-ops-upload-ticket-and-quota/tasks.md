# Tasks: Slice 115b — shared server ops, upload tickets, fuses

**Feature**: `specs/115b-server-shared-ops-upload-ticket-and-quota/`
**Blueprint**: `docs/stage8/115b-server-shared-ops-upload-ticket-and-quota.md`
**TDD order**: every RED task precedes its implementation task.

Legend: `[x]` done in this workspace. The host captures the workspace; no git command was run by the
agent.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US3, FR-001..FR-014, out of scope, success criteria).
- [x] T002 Author `plan.md` (Constitution Check, exact file table, helper signatures, data flow, decisions D1–D6, empty Complexity Tracking).
- [x] T003 Author `research.md` (R1–R9).
- [x] T004 Author `data-model.md` (claims, config, quota error, lineage fields, decision routing, error mapping).
- [x] T005 Author `contracts/server-mcp-support.md` (C1–C7).
- [x] T006 Author `quickstart.md`.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED

- [x] T008 Add `TestUploadTicket_StatelessSingleUseViaPreallocatedRunID` to `internal/server/mcp_support_test.go` (201 + pre-allocated run id + `CreatedBy.Kind == "mcp"` + `MCPLineageDepth == 1`; replay `409`; expired/tampered `401`; multipart `400`; host sandbox `422`). The tamper case flips a character inside the **payload** segment and shares the fake clock through an `atomic.Int64`: flipping the trailing base64 character is a no-op (Go's decoder ignores the 2 padding bits) and a plain clock variable races with the handler goroutine.
- [x] T009 Add `TestServer_RespondDecisionRoutesMergeTrapToRunActor` (`merge.main` `trap_human` and `trap_pr_closed` cards route to `Backend.SubmitTrapDecision` and invalidate the cache).
- [x] T010 Add `TestMCPQuotaFuse_ActiveStatusesAndDefaultOff` (default `0` never lists; `MaxActiveRuns = 2` counts `PAUSED`/`WAITING_HUMAN` and blocks the third; terminal statuses release quota; lineage-depth fuse).
- [x] T011 Add `TestGetRun_NoCacheHeaderBypassesCachingBackend` (resident `RUNNING` projection + `Cache-Control: no-cache` → latest `SUCCEEDED`).
- [x] T012 Add `TestRunActor_StartRunLineagePersistedAndInherited` and `TestRunActor_StartRunSingleUseRejectsReplay` to `internal/actor/run/run_lineage_singleuse_test.go` (a dedicated file keeps the shared `run_test.go` fixture untouched).
- [x] T013 Run the focused RED commands and record the failure evidence.

RED evidence:

```text
$ go test ./internal/server/ -run 'TestUploadTicket_|TestServer_RespondDecisionRoutesMergeTrapToRunActor|TestMCPQuotaFuse_|TestGetRun_NoCacheHeaderBypassesCachingBackend' -count=1
# github.com/lonegunmanb/sofa/internal/server_test [github.com/lonegunmanb/sofa/internal/server.test]
internal/server/mcp_support_test.go:113:33: srv.MintPlanUploadTicket undefined (type *server.Server has no field or method MintPlanUploadTicket)
internal/server/mcp_support_test.go:132:48: start.CreatedBy undefined (type "github.com/lonegunmanb/sofa/internal/actor/run".StartRunReq has no field or method CreatedBy)
internal/server/mcp_support_test.go:133:35: start.CreatedBy undefined ...
internal/server/mcp_support_test.go:134:34: start.MCPLineageDepth undefined ...
internal/server/mcp_support_test.go:135:24: start.SingleUse undefined ...
internal/server/mcp_support_test.go:275:25: backend.submitTrapCalls undefined (type *memBackend has no field or method submitTrapCalls)
FAIL	github.com/lonegunmanb/sofa/internal/server [build failed]

$ go test ./internal/actor/run/ -run 'TestRunActor_StartRunLineagePersistedAndInherited|TestRunActor_StartRunSingleUseRejectsReplay' -count=1
# github.com/lonegunmanb/sofa/internal/actor/run_test [github.com/lonegunmanb/sofa/internal/actor/run.test]
internal/actor/run/run_lineage_singleuse_test.go:45:3: unknown field CreatedBy in struct literal of type run.StartRunReq
internal/actor/run/run_lineage_singleuse_test.go:46:3: unknown field MCPLineageDepth in struct literal of type run.StartRunReq
internal/actor/run/run_lineage_singleuse_test.go:53:44: st.CreatedBy undefined (type *run.GetRunStateResp has no field or method CreatedBy)
internal/actor/run/run_lineage_singleuse_test.go:60:57: summary.Summary.CreatedBy undefined (type run.RunSummary has no field or method CreatedBy)
FAIL	github.com/lonegunmanb/sofa/internal/actor/run [build failed]
```

Both files failed to compile for exactly the missing production surface (`MintPlanUploadTicket`,
`StartRunReq.CreatedBy`/`MCPLineageDepth`/`SingleUse`, `GetRunStateResp.CreatedBy`,
`RunSummary.CreatedBy`, `memBackend.submitTrapCalls`), which is the intended RED signal for a
behaviour-adding slice.

## Phase 3 — GREEN (actor prerequisites, then server)

- [x] T014 `internal/actor/run/types.go`: `RunSummary.CreatedBy`/`MCPLineageDepth`, `StartRunReq.CreatedBy`/`MCPLineageDepth`/`SingleUse`, `GetRunStateResp.CreatedBy`/`MCPLineageDepth`, `SubmitTrapDecisionReq.Source`, `RunClient.SubmitTrapDecision` (+ stub/direct/dapr), `DecodeSubmitTrapDecisionError`.
- [x] T015 `internal/actor/run/run_actor.go`: persist + project lineage, set from `StartRunReq`, `SingleUse` conflict (pre-check and under-lock re-check).
- [x] T016 `internal/actor/run/operator_actor.go`: inherit lineage in `UpsertRun`.
- [x] T017 `internal/server/mcp_support.go`: `PlanUploadTicketSigner`, `handleRedeemUploadTicket`, `MCPQuotaExceededError`, `CheckMCPRunQuota`, `MintPlanUploadTicket`.
- [x] T018 `internal/server/server.go`: `MCPMaxLineageDepth`/`MCPMaxActiveRuns`, signer + quota mutex, ticket route outside the bearer group.
- [x] T019 `internal/server/handlers.go`: `Backend.SubmitTrapDecision` + `daprBackend`, `RespondDecision`, `startRunFromPlan`, `no-cache` bypass.
- [x] T020 `internal/server/state_cache.go`: `CachingBackend.SubmitTrapDecision`.
- [x] T021 `internal/server/server_test.go` + `internal/server/state_cache_test.go`: stub parity (`memBackend`, `fakeRunBackend`).
- [x] T022 `internal/cli/server_cmd.go`: two flags threaded through dev and distributed configs.
- [x] T022b `internal/uidemo/backend.go`: `DemoBackend.SubmitTrapDecision` so the demo backend keeps satisfying `server.Backend`.
- [x] T022c `internal/cli/server_cmd_test.go`: `TestServerHelpExposesMCPFuseFlags` pins both flags in `--help` output and their `0` defaults (opt-in fuse).

## Phase 4 — Verify

- [x] T023 `gofmt -l`, `go vet ./...`, targeted `go test ./internal/server/... ./internal/actor/run/... -count=1`.
- [x] T024 `go test ./... -count=1` and `go run ./scripts/check-go-quality.go`.
- [x] T025 Write `/.sofa/artifacts/summary.md` and tick every task box.

## Phase 5 — QC rework round 1 (six accepted blockers)

- [x] T026 QC-001 RED: `TestUploadTicket_RejectedReplayPreservesAcceptedArchive` — two replicas share one `blob.LocalStore` and one authoritative run backend; the replay is answered `409` and the accepted key, digest and bytes must survive. RED: `blob: not found: runs/<id>/plan/plan.sofaplan` (the losing attempt deleted the winner's archive).
- [x] T027 QC-001 GREEN: `handlers.go` writes each attempt to `planBlobKeyForAttempt(runID)` (`runs/<run_id>/plan/plan-<uuid>.sofaplan`), passes it as `PlanBlobKey`, and the failure tail deletes only that key — the rejected attempt owns no other object. `server_test.go` now asserts the stored key from `StartRunReq.PlanBlobKey` instead of the former canonical key.
- [x] T028 QC-002 RED: `TestMCPQuotaFuse_ConcurrentFinalSlotAdmitsExactlyOne` — `MCPMaxActiveRuns = 1`, two tickets redeemed concurrently. RED: both redemptions returned `201` (no slot was ever consumed).
- [x] T029 QC-002 GREEN: `reserveMCPRunSlot` / `releaseMCPRunSlot` / `mcpActiveRunSlotsLocked` under `mcpQuotaMu`; durable active MCP runs and local reservations form one slot set that self-purges once the run is listed. `CheckMCPRunQuota` stays the check-only probe and now counts reservations. The ticket route reserves before `startRunFromPlan` and answers `429 {"error","limit","max","current"}`; the reservation is returned on failures that leave no run and kept on `409`.
- [x] T030 QC-003 RED/GREEN: `TestPlanUploadTicketKey_SeparatedFromPreviewTicketsInBothKeyModes` pins both key modes (configured `PreviewSecret` and API-token fallback). RED: a preview ticket verified as an upload ticket and passed the route. GREEN: `newPlanUploadTicketSigner` always derives `sha256("sofa-plan-upload-ticket-v1:" + material)`.
- [x] T031 QC-004 RED/GREEN: malformed `multipart/form-data; boundary` subtest. RED: `201` plus a stored archive. GREEN: `rejectMultipartUpload` rejects on the raw declaration before parsing and rejects unparseable `Content-Type` values.
- [x] T032 QC-005 RED/GREEN: repeated `Cache-Control` field-line regression (`max-age=0` then `no-cache`). RED: three backend reads — the stale projection was served. GREEN: `r.Header.Values("Cache-Control")` is split per line.
- [x] T033 QC-006 ticket-route gate coverage: oversized raw upload (`MaxUploadBytes = 256` → `400`) and unresolved required key (`422` with `missing_keys: ["GEMINI_API_KEY"]`), both asserting no archive file and no `StartRun`. These pin already-correct behaviour on the bearerless route.
- [x] T034 Re-verify: `gofmt -l`, `go vet ./...`, `go test ./internal/server/ -count=3`, `-race` on the new tests, `go test ./... -count=1`, `go run ./scripts/check-go-quality.go`.
