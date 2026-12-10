# Tasks — Slice 172: Control-plane REST endpoints, `WSHub` sidecar topic and backpressure

TDD order: every implementation task is preceded by the failing test that pins it. All tasks are
complete and verified.

## Phase 1 — Red: contract tests (`internal/server/sidecar_handlers_test.go`)

- [x] T001 Create `internal/server/sidecar_handlers_test.go` in `package server` with a
      `sidecarTestBackend` (embeds `Backend`, records `workerAppID` and every `daemon.Sidecar*Request`).
- [x] T002 `TestSidecarAskAcceptsRunningWorker`: assert `202 Accepted`, the response envelope
      (`turn_id`/`sidecar_session_id`/`source_role`/`source_session_id`, no `error_code`) and the exact
      forwarded request (`RunID`, canonical `NodeAddr`, `Epoch` from `NodeActor.CurrentEpoch`,
      trimmed question, normalized role, `Reset`), addressed to `st.WorkerAppID`.
- [x] T003 `TestSidecarAskDefaultsRoleToActive`: an omitted `session_role` travels empty so the worker
      resolves the node's active phase.
- [x] T004 `TestSidecarAskValidationErrors`: malformed JSON, missing/blank `question`, and an unknown
      `session_role` all answer `400 INVALID_ARGUMENT` and issue **zero** worker RPCs.
- [x] T005 `TestSidecarAskResolutionErrors`: `404 RUN_NOT_FOUND`, `404 NODE_NOT_FOUND`, NodeActor read
      failure → `503 WORKER_UNAVAILABLE`, non-`RUNNING` status / blank `WorkerAppID` / `CurrentEpoch == 0`
      → `409 NODE_NOT_RUNNING`, `merge` host → `422 UNSUPPORTED_CAPABILITY` with zero NodeActor reads.
- [x] T006 `TestSidecarBackendErrorMapping`: `*daemon.SidecarRPCError` table
      (`INVALID_ARGUMENT`→400, `SESSION_NOT_FOUND`→404, `NODE_NOT_RUNNING`→409, `SIDECAR_BUSY`→409,
      `UNSUPPORTED_CAPABILITY`→422, `INTERNAL`→503 `WORKER_UNAVAILABLE`) plus a bare transport error →
      `503 WORKER_UNAVAILABLE`, each with the `{"code","error"}` envelope.
- [x] T007 `TestSidecarGetReturnsWorkerProjection`: capability + history pass-through (`running`,
      `supported`, `session_id`, `active_role`, `roles`, `turns`) and the epoch-fenced read request.
- [x] T008 `TestSidecarGetShortCircuitsWithoutWorkerRPC`: a non-`RUNNING` node and a `merge` host both
      answer `200` optimistic-empty (`running:false`, `supported:false`, empty `roles`/`turns`) without a
      worker RPC or a NodeActor read; a worker business rejection still maps to its coded status.
- [x] T009 `TestSidecarDeleteIsIdempotent`: `closed:true` then `closed:false` on repeat delete, dead /
      non-worker node → `200 {"closed":false}` with zero RPCs, `SIDECAR_BUSY` → `409`.
- [x] T010 `TestSidecarEventsFanOutOnDedicatedTopic`: `?topics=sofa-events` never receives a
      `sofa.node.sidecar` frame, `?topics=sofa.node.sidecar` receives them with `Type == SidecarEvent.Kind`,
      and `?run_id=` scoping isolates runs.
- [x] T011 `TestSidecarEventFramesAreDeltaDroppableAndControlSafe`: only `sidecar.delta` /
      `sidecar.reasoning_delta` are droppable; a 200-frame delta flood never cancels the subscriber; every
      control frame (incl. `sidecar.turn_completed`) stays deliverable after the drain.
- [x] T012 `TestPubSubSubscriptionsBridgeSidecarTopic`: `sofa.node.sidecar` is subscribed on route
      `/pubsub/sofa-node-sidecar`, its handler fans out through the hub, and the SEP-3415 journal stays
      empty (`MirrorSize() == 0`).
- [x] T013 Run `go test ./internal/server/ -run 'TestSidecar|TestPubSubSubscriptionsBridgeSidecarTopic'`
      and confirm the red state: `404` from the missing routes, no `sofa.node.sidecar` subscription, and
      `isDroppableStreamingFrame` returning `false` for sidecar deltas.

## Phase 2 — Green: control-plane implementation

- [x] T014 `internal/server/sidecar_handlers.go`: frozen code constants, `writeCodedJSONError`,
      `sidecarTarget`, `resolveSidecarTarget` (run → node → non-worker interception → uncached
      `NodeActor.GetNodeState` liveness with `Status == node.StatusRunning && WorkerAppID != "" &&
      CurrentEpoch > 0`), `decodeSidecarError`, `emptySidecarGetResponse`, and the three handlers.
- [x] T015 `internal/server/handlers.go`: extend the `Backend` interface and `daprBackend` with
      `SidecarAsk` / `SidecarGet` / `SidecarReset` delegating to `daemon.InvokeSidecarAsk/Get/Reset`.
- [x] T016 `internal/server/state_cache.go`: `CachingBackend` passthroughs (live worker state is never
      cached or coalesced).
- [x] T017 `internal/server/server.go`: register `POST` / `GET` / `DELETE
      /runs/{run_id}/nodes/{node_id}/sidecar-ask` under the existing `authed` group.
- [x] T018 `internal/server/ws_hub.go`: subscribe `daemon.SidecarEventsTopic` on route
      `/pubsub/sofa-node-sidecar`; `handleSidecarEvent` maps `SidecarEvent.Kind` → `WSEvent.Type` and routes
      by `SidecarEvent.RunID`; `isDroppableStreamingFrame` drops only the two sidecar delta kinds;
      `observeForEvents` explicitly ignores the sidecar topic (zero journal writes).
- [x] T019 `internal/server/server_test.go`: `*memBackend` implements the three methods with injection
      hooks (defaults: `NODE_NOT_RUNNING` rejection, empty projection, `closed:false`).
- [x] T020 `internal/uidemo/backend.go`: `*DemoBackend` returns `running:false, supported:false`,
      rejects ask with `daemon.SidecarErrorUnsupported`, and resets to `closed:false`.

## Phase 3 — Refactor & verify

- [x] T021 Distinguish transient liveness (`409 NODE_NOT_RUNNING`) from a structural capability
      rejection (`422 UNSUPPORTED_CAPABILITY`) via `sidecarResolution.nonWorker`.
- [x] T022 `gofmt -l internal/server internal/uidemo` clean.
- [x] T023 `go vet ./...` and `go vet -tags integration ./internal/server/ ./internal/uidemo/` clean.
- [x] T024 `go test ./internal/server/... ./internal/uidemo/... -count=1` green.
- [x] T025 `go test ./... -count=1` green.
- [x] T026 `go run ./scripts/check-go-quality.go` passes.
- [x] T027 Write `/.sofa/artifacts/summary.md` with the slice summary and verification evidence.
