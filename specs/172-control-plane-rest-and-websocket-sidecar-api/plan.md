# Implementation Plan: `172-control-plane-rest-and-websocket-sidecar-api`

**Branch**: `172-control-plane-rest-and-websocket-sidecar-api`

**Spec**: [spec.md](./spec.md)

**Blueprint**: `docs/stage11/172-control-plane-rest-and-websocket-sidecar-api.md`

## Technical Context

- **Language/Version**: Go 1.27 (module `github.com/lonegunmanb/sofa`)
- **Primary deps**: `internal/worker/daemon` (`SidecarAsk/Get/Reset` DTOs,
  `InvokeSidecarAsk/Get/Reset`, `SidecarRPCError`, `SidecarEventsTopic`, `SidecarEvent`),
  `internal/actor/{run,node}` (read-only projections), `github.com/go-chi/chi/v5`,
  `dapr/go-sdk`.
- **Storage**: none. The control plane holds no sidecar state; the worker owns it in memory.
- **Testing**: Tier 1. A package-internal fake `Backend` and the existing `WSHub` drive every
  REST/WebSocket assertion without Dapr, containers, or a plugin process.
- **Constraints**: no `internal/actor/**`, `internal/harness/**`, `internal/mcpserver/**`,
  `internal/cli/**`, `internal/worker/**`, `plugins/**`, `web/**`, or `NodeContainerSpec` change.

## Constitution Check

- **`golden` untouched** — no HCL/planning code involved.
- **Pure boundaries** — handlers depend on the `Backend` interface only; Dapr transport lives in
  `daprBackend`.
- **Runtime safety invariants** — the node must be `RUNNING` with a real worker app id and a
  positive epoch before any RPC; the epoch is forwarded for the worker-side fence. Read-only
  isolation is inherited from slices 170/171, never from a prompt.
- **Zero main-pipeline pollution** — sidecar frames travel only on `SidecarEventsTopic`; there is no
  `LogEvent`, `SessionRuntimeStatus`, `TimelineSeq` or diary write anywhere in this slice.
- **Red → Green → Refactor** — `sidecar_handlers_test.go` was written first and observed failing
  before the production code landed.

## Phase 0 - Research / Evidence

- `internal/worker/daemon/sidecar_client.go` already exposes the exact three client wrappers and
  `*SidecarRPCError{Code, Message}` for business rejections, returning transport errors untouched.
- `daemon.SidecarGetResponse` is the capability/history projection (`Running`, `Supported`,
  `SessionID`, `ActiveRole`, `Roles`, `Turns`) and is returned by `SidecarManager.Get` for an
  unknown slot as `{Running:false, Supported:false, Roles:[]}` with no error.
- `node.GetNodeStateResp` carries `Status`, `WorkerAppID`, `CurrentEpoch` — the only three fields
  this slice reads, and it is never cached by `CachingBackend` (only `GetRunState` is).
- `run.NodeRunSummary.Kind` is `"worker"` for both declared and expanded worker instances; merge
  hosts and modules carry other kinds and are therefore the non-worker intercept.
- `WSHub.HandlePubSubEvent` decodes a minimal polymorphic envelope (`run_id`, `node_addr`, `epoch`,
  `kind`) that `daemon.SidecarEvent` already satisfies; only `Type` needs to come from `Kind`.
- `WSHub.pubSubSubscriptions()` is the single internal-topic registry; `observeForEvents` switches
  on topic and has no sidecar branch.

## Phase 1 - Design

### 1. `internal/server/sidecar_handlers.go` (new)

```go
const (
    codedErrInvalidArgument   = "INVALID_ARGUMENT"
    codedErrRunNotFound       = "RUN_NOT_FOUND"
    codedErrNodeNotFound      = "NODE_NOT_FOUND"
    codedErrSessionNotFound   = "SESSION_NOT_FOUND"
    codedErrNodeNotRunning    = "NODE_NOT_RUNNING"
    codedErrSidecarBusy       = "SIDECAR_BUSY"
    codedErrUnsupported       = "UNSUPPORTED_CAPABILITY"
    codedErrWorkerUnavailable = "WORKER_UNAVAILABLE"
)

func writeCodedJSONError(w http.ResponseWriter, status int, code, msg string)

type sidecarTarget struct {
    runID, nodeAddr, workerAppID string
    epoch uint64
    worker bool
    running bool
}

func (s *Server) resolveSidecarTarget(w, r) (sidecarTarget, bool) // writes run/node/backend errors
func (s *Server) handleSidecarAsk(w, r)   // 202 / 400 / 409 / 422 / 503
func (s *Server) handleSidecarGet(w, r)   // 200 projection
func (s *Server) handleSidecarReset(w, r) // 200 {"closed": bool}
func writeSidecarBackendError(w, err)
func sidecarStatusForCode(code string) (status int, coded string)
```

Resolution order (frozen): run (`404 RUN_NOT_FOUND`) → node (`404 NODE_NOT_FOUND`) → non-worker
intercept → `GetNodeState` liveness (`Status == node.StatusRunning`, `WorkerAppID != ""`,
`CurrentEpoch > 0`).

### 2. `handlers.go` / `state_cache.go`

Three interface methods on `Backend`; `daprBackend` forwards to the daemon client wrappers;
`CachingBackend` forwards without caching or invalidation.

### 3. `server.go`

```go
authed.Post("/runs/{run_id}/nodes/{node_id}/sidecar-ask", s.handleSidecarAsk)
authed.Get("/runs/{run_id}/nodes/{node_id}/sidecar-ask", s.handleSidecarGet)
authed.Delete("/runs/{run_id}/nodes/{node_id}/sidecar-ask", s.handleSidecarReset)
```

### 4. `ws_hub.go`

- `pubSubSubscriptions()`: `{topic: daemon.SidecarEventsTopic, route: "/pubsub/sofa-node-sidecar"}`.
- `HandlePubSubEvent`: sidecar branch decodes `daemon.SidecarEvent`, publishes
  `WSEvent{Topic, Type: ev.Kind, RunID: ev.RunID, NodeAddr, Epoch, Timestamp, Payload: raw}`.
- `isDroppableStreamingFrame`: sidecar branch allows only `sidecar.delta` /
  `sidecar.reasoning_delta`.
- `observeForEvents`: explicit `case daemon.SidecarEventsTopic: return`.

### 5. Existing Backend implementations

- `internal/uidemo/backend.go`: `SidecarGet` → empty projection, `SidecarAsk` →
  `*daemon.SidecarRPCError{Code: UNSUPPORTED_CAPABILITY}`, `SidecarReset` → `{Closed:false}`.
- `internal/server/server_test.go` `*memBackend`: injectable callbacks + recorded calls, defaulting
  to `NODE_NOT_RUNNING` / empty projection / `{Closed:false}`.

## Phase 2 - Verification

```
gofmt -l ./internal/server ./internal/uidemo
go vet ./...
go test ./internal/server/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
