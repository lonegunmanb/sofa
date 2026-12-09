# Tasks — Slice 148: Worker Taint REST API and the MCP `sofa_update_worker_taints` Tool

All tasks follow strict Red → Green → Refactor. Every test task was written and observed failing
before the corresponding implementation task.

## User Story 1 — the fleet view projects taints and the taint rejection funnel

- [x] T001 [RED] Extend `internal/server/workers_test.go` fixtures: `gpu-1` carries the unsorted set
      `["upgrading","canary"]`, the queued claim carries `PlacementRejections{..., Tainted: 4}`, and
      assert `TestListWorkers` keeps mapping every funnel dimension.
- [x] T002 [RED] Add `TestListWorkersTaintsProjection`: an untrusted-set worker serializes
      `"taints":[]` (never `null`) and a tainted worker serializes ascending `"canary","upgrading"`;
      `PendingClaims[0].LastRejections.Tainted` equals the registry value.
- [x] T003 [GREEN] Add `WorkerView.Taints []string` (always non-nil, ascending, deduped) and
      `PlacementRejectionsView.Tainted int` in `internal/server/workers_handlers.go`, populated by
      `buildWorkerView` / `buildPendingClaimView`.
- [x] T004 [GREEN] Confirm `MCPWorkerCapacity` inherits the fields for free because
      `sofa://workers/capacity` marshals `buildWorkersResponse`.

## User Story 2 — authenticated REST taint writes

- [x] T005 [RED] Add the stateful `mutableWorkerRegistry` double (Lister + `UpdateTaints`) plus
      `workerTaintFixture()` and `doWorkerRequest` to `internal/server/workers_test.go`.
- [x] T006 [RED] Add `TestPutWorkerTaints`: replace on a busy worker (`drained:false`), taint an idle
      worker (`drained:true`), clear with `{"taints":[]}` (`previous_taints` preserved,
      `drained:false`), and the `400` matrix — `{}`, `{"taints":null}`, invalid token, unknown field,
      malformed JSON, more than 64 tokens.
- [x] T007 [RED] Add `TestPatchWorkerTaints`: atomic `{"add":["b","a"],"remove":["upgrading"]}` merge,
      `{}` as an idempotent no-op that never calls `UpdateTaints`, `add ∩ remove` conflict, invalid
      token, unknown field, `404` for an unknown worker, `409` for a dead worker, `401` without a
      token and `403` for a cross-site `Origin`.
- [x] T008 [RED] Add `TestWorkerTaintsWriteBoundaryUnavailable`: `503` when no registry is configured
      and `503` when the registry only implements read-only `WorkerLister`.
- [x] T009 [GREEN] Introduce the optional `WorkerTaintUpdater` interface and
      `WorkerTaintsResponse{process_id,status,taints,previous_taints,active_slots,max_concurrency,drained}`
      in `internal/server/workers_handlers.go`.
- [x] T010 [GREEN] Implement the shared `(*Server).updateWorkerTaints` orchestration: trim/validate
      `process_id`, `mode ∈ {set,add,remove}`, token grammar and the 64-token cap via
      `spec.NormalizeTaintSet`, `add ∩ remove` rejection, pre-snapshot for `previous_taints` and
      `404`/`409`, post-snapshot for status/capacity, and
      `drained = status != DEAD && active_slots == 0 && len(taints) > 0`.
- [x] T011 [GREEN] Add `handlePutWorkerTaints` decoding `Taints *[]string` with
      `DisallowUnknownFields`, a single-object check and a 64 KiB `MaxBytesReader`; missing or `null`
      `taints` returns `400`, `[]` clears.
- [x] T012 [GREEN] Add `handlePatchWorkerTaints` with `{"add","remove"}` decoding; an empty patch
      returns the current snapshot without an actor call or lifecycle event.
- [x] T013 [GREEN] Register `authed.Put`/`authed.Patch` on `/workers/{process_id}/taints` in
      `internal/server/server.go`; map `ErrWorkerNotFound → 404`, `ErrWorkerDead → 409`, absent port
      `→ 503`.
- [x] T014 [REFACTOR] Keep the REST handlers thin: both decode and delegate to the single shared
      orchestration so REST and MCP can never drift.

## User Story 3 — the twelfth MCP write tool

- [x] T015 [RED] Extend `writeFakeService` in `internal/mcpserver/mcpserver_write_test.go` with
      `MCPUpdateWorkerTaints` and a capacity projection, add the tool to `TestMCPWriteTools_ProtocolSurface`
      (`readOnlyHint == false`, `idempotentHint == true`), and add
      `TestMCPWriteTools_UpdateWorkerTaints` covering add/remove/set/`set: []`, resource consistency
      and the `-32602` matrix (blank `process_id`, unknown mode, empty add/remove, invalid token).
- [x] T016 [RED] Add `TestMCPWriteTools_UpdateWorkerTaints` in `internal/server/mcp_write_tools_test.go`
      driving the production port through a real MCP client, including the `sofa://workers/capacity`
      read-back, `404`/`409` as readable `IsError` results and a `-32602` mode refusal.
- [x] T017 [GREEN] Add `MCPUpdateWorkerTaints(ctx, UpdateWorkerTaintsQuery) (*WorkerTaintsResult, error)`
      to the `mcpserver.Service` port plus the `UpdateWorkerTaintsQuery` / `WorkerTaintsResult` DTOs.
- [x] T018 [GREEN] Register `ToolUpdateWorkerTaints = "sofa_update_worker_taints"` with
      `idempotentAnnotations("Update worker taints")` and implement the handler's `-32602` validation
      and delegation in `internal/mcpserver/tools_write.go`.
- [x] T019 [GREEN] Implement `(*Server).MCPUpdateWorkerTaints` in `internal/server/mcp_write_port.go`
      on top of `updateWorkerTaints`, mapping mode/taints and surfacing business failures through
      `mcpWriteError`.
- [x] T020 [GREEN] Update the existing eleven-write-tool expectations in
      `internal/mcpserver/mcpserver_read_test.go` to the twelve-tool catalog.

## Cross-cutting

- [x] T021 [GREEN] Make `internal/uidemo/workers.go` taint-mutable: mutex-guarded
      `UpdateTaints` with the domain's set/add/remove semantics and a seeded `canary` taint so the
      `--ui-demo` dashboard can demonstrate pills and the clear action.
- [x] T022 [REFACTOR] Non-tainted workers, mutation results and MCP results all normalize to `[]`
      rather than `null`.
- [x] T023 [VERIFY] `gofmt -s`, `go vet ./...`, `go test ./... -count=1` and
      `go run ./scripts/check-go-quality.go` all pass.
- [x] T024 [VERIFY] No changes to `internal/third_party/wontonsched`, `ConfigActor`,
      `MCPEventJournalActor`, the suspended `082`–`093` IM surface, the CLI (`150`) or the Web UI
      (`151`); `internal/actor/gen/{registry,merge}` were consumed as shared DTOs only and no
      `*.gen.go` file was hand-edited.
