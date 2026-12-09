# Implementation Plan: Slice 148 — Worker Taint REST API and MCP Write Tool

Blueprint: `docs/stage9/148-workers-taints-rest-api-and-mcp-tool.md`
Spec: `spec.md`

## 1. Architecture

```
internal/server/workers_handlers.go   read projection (+Taints, +Tainted), write boundary,
                                      WorkerTaintsResponse, PUT/PATCH handlers, shared orchestration
internal/server/server.go             route registration under the authed /api/v1 group
internal/server/mcp_write_port.go     (*Server).MCPUpdateWorkerTaints -> shared orchestration
internal/mcpserver/types.go           Service.MCPUpdateWorkerTaints + query/result DTOs
internal/mcpserver/tools_write.go     ToolUpdateWorkerTaints registration + input validation
internal/uidemo/workers.go            mutable in-memory taints for --ui-demo
internal/spec/taints.go               reused: NormalizeTaintSet / ValidateTaintToken
internal/actor/registry/types.go      reused: UpdateTaintsReq/Resp, ErrWorkerNotFound/Dead
```

### 1.1 Single orchestration path

`(*Server).updateWorkerTaints(ctx, *registry.UpdateTaintsReq)` owns:

1. request validation (mode, token grammar, `<= 64`, `add ∩ remove == ∅`);
2. `WorkerTaintUpdater` type assertion (`503` when absent);
3. a pre-update snapshot (`previous_taints`, `404`, `409`);
4. `UpdateTaints` (sentinel mapping `404`/`409`/`500`);
5. a post-update snapshot for `status`/`active_slots`/`max_concurrency` and `drained`.

REST handlers decode and forward; `MCPUpdateWorkerTaints` maps `add|remove|set` onto the same
request and converts `*apiError` with `mcpWriteError`.

### 1.2 Read paths

`buildWorkerView` clones and sorts `record.Taints` so the JSON is ascending and always non-nil
(`[]`). `buildPendingClaimView` copies `LastRejections.Tainted`. `MCPWorkerCapacity` already
marshals `buildWorkersResponse`, so `sofa://workers/capacity` inherits both changes for free.

### 1.3 Interface compat

`WorkerLister` stays untouched. `WorkerTaintUpdater` is a second, optional interface:

```go
type WorkerTaintUpdater interface {
    UpdateTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error)
}
```

`s.cfg.Workers.(WorkerTaintUpdater)` is checked at request time, so every existing read-only fake
keeps compiling with zero changes.

## 2. Contracts

### 2.1 REST

| Method | Path | Body | Success |
| --- | --- | --- | --- |
| GET | `/api/v1/workers` | — | `WorkerView.taints` + `PlacementRejectionsView.tainted` |
| PUT | `/api/v1/workers/{process_id}/taints` | `{"taints": string[]}` | `200 WorkerTaintsResponse` |
| PATCH | `/api/v1/workers/{process_id}/taints` | `{"add": string[], "remove": string[]}` | `200 WorkerTaintsResponse` |

Strict decoding: `http.MaxBytesReader(w, r.Body, 64<<10)` + `Decoder.DisallowUnknownFields()`.

### 2.2 MCP

Tool `sofa_update_worker_taints` → `Service.MCPUpdateWorkerTaints(UpdateWorkerTaintsQuery)` →
`(*WorkerTaintsResult, error)`.

Mode mapping:

| `mode` | registry request |
| --- | --- |
| `set` | `Mode=set, Taints=taints` |
| `add` | `Mode=add, Add=taints` |
| `remove` | `Mode=remove, Remove=taints` |

## 3. TDD order

1. Red: `internal/server/workers_test.go` read projection + `PUT`/`PATCH` status matrix.
2. Red: `internal/mcpserver/mcpserver_write_test.go` tool catalog, delegation, `-32602`, and
   `sofa://workers/capacity` consistency.
3. Red: `internal/server/mcp_write_tools_test.go` production-port tool call + business refusal.
4. Green: implement the shared orchestration, handlers, routes, port method and tool.
5. Green: `internal/uidemo/workers.go` mutable taints.
6. Verify: `gofmt -s -l`, `go vet ./...`, `go test ./... -count=1`,
   `go run ./scripts/check-go-quality.go`.
