# Issue #115 — Implementation Plan

## Approach

1. **Harness** (`internal/server/ui_contract_parity_helpers_test.go`,
   `internal/server/ui_contract_parity_fixtures_test.go`, package `server`)
   - Start a real `nibserver.New` with `MemoryDecisionStore`, a stateful
     `uiTaskClient` (decision/resume fencing), `uiRegistryClient` (drain, dead
     worker, GPU/MIG devices, unhealthy instance, leases, taints, pending
     claim), and a dedicated `uiBlobStore` as the remote nib store.
   - Start a real `internal/server.Server` via `StartPublic` with a separate
     `uiBlobStore` for control-plane-owned blobs and the concrete
     `*nibclient.Client` pointed at the nib test server behind `httptest.Server`.
     Both stores are thread-safe in-memory `blob.Store` implementations.
   - Reuse a browser-style WebSocket dialer using `sofa.v1` and
     `sofa.bearer.<base64url>` subprotocols; register sockets through the real
     hub and use channel/barrier reads plus bounded `require.Eventually` checks
     for subscription readiness (no `time.Sleep`).

2. **Focused suites**
   - Lifecycle and browser handshake
     (`ui_contract_parity_lifecycle_test.go`): distinct generations through
     `RUNNING` → `WAITING_HUMAN` → `PAUSED` → `SUCCEEDED` and a separate
     generation/attempt/lease for `FAILED`, with a lagging RunActor summary and
     REST GETs after each live frame.
   - Live nib logs (`ui_contract_parity_logs_test.go`): real
     `EmitTaskEvent` ingress, retained NDJSON from the nib task-log reader,
     live `sofa-events` frames with attribution/tool/usage fields, QC verdict
     projection, readiness barrier, and archive fallback.
   - Worker checkpoint/detail (`ui_contract_parity_detail_test.go`): real
     `nib/worker.TaskWorker` with a scripted `executor.TaskExecutor` and
     `runner.LocalNodeControlPlane` saving and referencing checkpoints; raw
     nested inspector fields, session runtime, populated run outputs, and sparse
     absent-field shape.
   - Board (`ui_contract_parity_board_test.go`): durable blob inspection,
     real active-worker delivery from `POST /messages` through the nib
     task-decision route to `TaskWorker.EnqueueDecision` and the production
     `runner.NewAttemptScopedControlPlane` decision drain, single browser-shaped
     POST recovery after a transient delivery failure via server-side retry of
     the original persisted message ID, retry target refresh during same-generation
     worker failover (new `Attempt`/lease/worker) with the stale-generation fence,
     explicit-ID replay idempotency, exact message/order fields,
     `worker`/`qc`/`both` targets, and `?projection=board`.
   - Decisions (`ui_contract_parity_decisions_test.go`): cards created from
     `WAITING_HUMAN` outcomes, global list/count/status filtering, `run`/`node`
     deep-link queries, exact priority/blast-radius/expert payloads, and answer
     submission + resume verification.
   - Sidecar (`ui_contract_parity_sidecar_test.go`): stateful routed
     `Ask`/`Get`/`Reset`, populated capability/session/turn fields, reset
     routing, post-reset empty shape, and `sofa.node.sidecar` frames.
   - Workers (`ui_contract_parity_workers_test.go`): fleet projection fields,
     drain reservation, GPU memory/MIG/health, liveness and `include_dead`,
     pending claim rejections, and empty array shapes.
   - Artifacts (`ui_contract_parity_artifacts_test.go`): terminal nib receipt
     adoption through a real `run.RunActor` (`ReconcileNibTerminalReceipts` ->
     pin -> adopt -> persist -> ack using `run.PublishedArtifactsFromRefs`),
     file/directory metadata in public run/node responses, ticketed
     content/security headers, remote nib blob retrieval, store ownership, and
     local fallback.
   - Adversarial (`ui_contract_parity_adversarial_test.go`): fail-closed auth,
     preview ticket scope, stale replay, UTF-8 board round trip, empty decision
     shapes.

3. **Production changes**
   - Export the existing pure mapping `run.PublishedArtifactsFromRefs` and add
     the narrow `RunActor.ReconcileNibTerminalReceipts` production adoption
     seam in `internal/actor/run/nib_terminal_ack.go`; update the existing
     direct unit test reference.
   - Wire durable board interjection delivery from control-plane
     `postNibBoardMessage` through `deliverNibBoardInterjection`, concrete
     `nib/client.Client.EnqueueTaskDecision`, nib server
     `POST /api/v1/tasks/{task_id}/decisions`, the worker invoker, and
     `TaskWorker.EnqueueDecision`; preserve ID, `WaitForConfirmation`, and
     caller source across `runner` decision drain. Schedule bounded
     server-side retries for transient delivery failures while keeping the
     persisted message ID and per-role idempotency; on each retry resolve the
     current authoritative same-generation task snapshot (`NibClient.GetTask`)
     so failover increments `Attempt` and rotates the lease/process target,
     stop on generation change/missing/terminal tasks, and cancel/drain retries
     on public or full server shutdown.

## File Map

- `internal/server/ui_contract_parity_{helpers,fixtures}_test.go` — harness.
- `internal/server/ui_contract_parity_{lifecycle,logs,detail,board,decisions,sidecar,workers,artifacts,adversarial}_test.go` — suites.
- `internal/actor/run/nib_terminal_ack.go` — exported pure artifact mapping and terminal receipt reconciliation seam.
- `internal/server/nib_task_decision.go`, `internal/server/nib_board_delivery.go`, `internal/server/handlers.go` — board interjection delivery and server-side retry.
- `nib/server/{server,handlers,interfaces,adapters}.go`, `nib/worker/{handlers,execute,types,executor/spi}.go`, `nib/client/task_decision.go` — task-decision delivery route.
- `internal/worker/runner/sofa_worker_executor.go` — scoped control-plane helper and decision metadata preservation.
- `internal/actor/run/issue114_published_artifact_metadata_test.go` — updated call site.
- `specs/issue-115-ui-contract-parity-tests/{spec,plan,tasks}.md`.
- `/.sofa/artifacts/summary.md`.

## Verification

- `go test -race -count=1 ./internal/server -run TestUIContractParity`
- `go test -race -count=1 ./internal/server/...`
- `golangci-lint run ./internal/server/...`
- `go test -race -count=1 ./internal/actor/run -run TestIssue114`
