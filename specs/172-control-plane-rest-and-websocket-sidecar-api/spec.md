# Feature Specification: Control-Plane REST + WebSocket Sidecar Contract (`172-control-plane-rest-and-websocket-sidecar-api`)

**Feature Branch**: `172-control-plane-rest-and-websocket-sidecar-api`

**Created**: 2026-12-10

**Status**: Approved

**Input**: `docs/stage11/README.md`, `docs/stage11/sidecar-ask-native-fork-design.md` (D1/D3/D4/D8),
`docs/stage11/172-control-plane-rest-and-websocket-sidecar-api.md`,
`internal/server/{handlers.go,state_cache.go,server.go,ws_hub.go}`,
`internal/worker/daemon/{sidecar_types.go,sidecar_client.go,sidecar_manager.go}`.

## Scope

Slice 172 is the **control-plane half** of Stage 11 Sidecar Ask. It exposes the operator-facing REST
surface, wires the `server.Backend` boundary to slice 171's three Dapr Service Invocations, and
publishes the dedicated `sofa.node.sidecar` WebSocket topic with backpressure protection.

It does **not** add CLI commands, MCP tools, or any UI (`173`, `174`, and the separate UI agent).
It does **not** touch `daemon.LogEvent`, `SessionRuntimeStatus`, `RunActor`, `MergeActor`,
`ProcessRegistryActor`, `MCPEventJournalActor`, `contracts/actors/**`, `internal/actor/gen/**`,
`verification/tla/**`, `wontonsched`, `NodeContainerSpec`, `plugins/**`, or `web/**`.

## Definitions

- **Sidecar target**: the `(run_id, canonical node addr, epoch, worker app id)` quadruple the control
  plane resolves from the immutable `RunActor` projection plus a live `NodeActor` read before it
  routes a request to the owning worker daemon.
- **Capability/history source of truth**: `GET .../sidecar-ask`, which returns the worker's in-memory
  sidecar projection. The main node log and `SessionRuntimeStatus` are never used for this.
- **Coded error**: `{"code": "<CODE>", "error": "<message>"}` written by `writeCodedJSONError`.

## User Stories

### User Story 1 - Ask a running node a read-only sidecar question (Priority: P1)

`POST /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` with
`{"question": "...", "session_role": "work|qc", "reset": false}` accepts one sidecar turn and
returns **202 Accepted** with `turn_id`, `sidecar_session_id`, `source_role`, `source_session_id`.

- `question` is required after trimming; `session_role` is `""`, `"work"` or `"qc"`
  (case-insensitive), anything else is `400 INVALID_ARGUMENT`.
- The forwarded Dapr request carries the `NodeActor` epoch for epoch-fence validation.

**Independent Test**: a seeded RUNNING worker node with a fake backend records exactly one
`SidecarAsk` call carrying the trimmed question, normalized role, reset flag, epoch and worker app id.

### User Story 2 - Live capability and history query without the main log (Priority: P1)

`GET .../sidecar-ask` returns **200 OK** with the worker projection (`running`, `supported`,
`session_id`, `active_role`, per-role `supports_session_fork`, in-memory `turns`).

- A node that is not `RUNNING` answers `running:false`, `supported:false`, empty `roles`/`turns`
  **without** calling the worker.
- A non-`worker` node (e.g. `merge`) answers the same empty projection without a `NodeActor` read.

### User Story 3 - Idempotent close/reset (Priority: P2)

`DELETE .../sidecar-ask` returns **200 OK** `{"closed": true|false}`. A non-running node or a
non-worker node answers `{"closed": false}`; a live node forwards to the worker and reports its
`closed` flag. Repeated deletes never fail.

### User Story 4 - Frozen coded error contract (Priority: P1)

Every non-2xx sidecar response is `{"code", "error"}` with one of the frozen codes:

| Status | Codes |
| :--- | :--- |
| 400 | `INVALID_ARGUMENT` |
| 404 | `RUN_NOT_FOUND`, `NODE_NOT_FOUND`, `SESSION_NOT_FOUND` |
| 409 | `NODE_NOT_RUNNING`, `SIDECAR_BUSY` |
| 422 | `UNSUPPORTED_CAPABILITY` |
| 503 | `WORKER_UNAVAILABLE` |

Validation order is fixed: run → node → non-worker intercept → liveness. A `*daemon.SidecarRPCError`
maps its `Code`; any other transport failure maps to `503 WORKER_UNAVAILABLE`.

### User Story 5 - Dedicated WebSocket topic with backpressure protection (Priority: P1)

The server subscribes the internal Dapr service to `daemon.SidecarEventsTopic`
(`sofa.node.sidecar`, route `/pubsub/sofa-node-sidecar`) and republishes each
`daemon.SidecarEvent` as a `WSEvent` whose `Type` equals `SidecarEvent.Kind` and whose `RunID`
routes the frame.

- `?topics=sofa-events` subscribers never see sidecar frames; `?topics=sofa.node.sidecar`
  subscribers only see matching `run_id` frames.
- Under buffer overflow only `sidecar.delta` / `sidecar.reasoning_delta` may be dropped; every
  control frame including `sidecar.turn_completed` is delivered and the client is never kicked.
- Sidecar frames are never written to `MCPEventJournalActor` (`observeForEvents` ignores the topic).

## Functional Requirements

- **FR-001** `Backend` gains `SidecarAsk`, `SidecarGet`, `SidecarReset`, each taking the target
  `workerAppID` plus the corresponding `daemon.Sidecar*Request` and returning the daemon response.
- **FR-002** `daprBackend` delegates to `daemon.InvokeSidecarAsk/Get/Reset`; `CachingBackend`
  forwards without caching (the projection is worker live state, not a run projection).
- **FR-003** The three REST routes are mounted in the authenticated `/api/v1` group only.
- **FR-004** Non-worker nodes are intercepted before any `NodeActor` read: `POST` 422, `GET` 200
  empty projection, `DELETE` 200 `{"closed": false}`.
- **FR-005** A liveness read requires `Status == RUNNING`, non-empty `WorkerAppID` and
  `CurrentEpoch > 0`; otherwise `POST` 409 `NODE_NOT_RUNNING`, `GET` 200 `running:false`, `DELETE`
  200 `{"closed":false}`. The epoch is forwarded in the worker request.
- **FR-006** `WSHub.pubSubSubscriptions()` registers `daemon.SidecarEventsTopic` and
  `HandlePubSubEvent` maps `SidecarEvent.Kind` onto `WSEvent.Type`.
- **FR-007** `isDroppableStreamingFrame` drops only the two sidecar delta kinds.
- **FR-008** `observeForEvents` explicitly ignores `daemon.SidecarEventsTopic`.
- **FR-009** `internal/uidemo.DemoBackend` and the `internal/server` test `memBackend` implement the
  three new methods so the whole repository keeps compiling and passing.

## Success Criteria

- **SC-001** `gofmt` clean, `go vet ./...` clean, `go test ./internal/server/... -count=1` green,
  `go test ./... -count=1` green, `go run ./scripts/check-go-quality.go` green.
- **SC-002** REST tests cover 202/400/404/409/422/503, distinguishing `*SidecarRPCError` from a
  transport failure, plus non-worker interception, idempotent DELETE, and GET capability/history.
- **SC-003** WebSocket tests prove topic isolation, run-id routing, delta-only dropping under
  overflow, guaranteed `sidecar.turn_completed` delivery, and zero journal observation.
