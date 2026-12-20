# Issue #115 — Tasks

- [x] T001 Build the real `nib/server.Server` + `internal/server.Server`
  harness with separate remote/local blob stores and concrete nib client.
- [x] T002 Add stateful task/registry fixtures supporting lifecycle,
  decisions, drain/GPU/MIG/health, leases, taints, and `include_dead`.
- [x] T003 RED+GREEN: lifecycle REST snapshots and browser
  `sofa.v1`/`sofa.bearer.<base64url>` WebSocket handshake with HTTP 401 checks.
- [x] T004 RED+GREEN: live nib task-event ingress, retained NDJSON log
  projection, `sofa-events` attribution frames, QC verdict, and archive
  fallback.
- [x] T005 RED+GREEN: worker-side checkpoint save/reference, nested inspector
  fields, session runtime, populated run outputs, and sparse shapes.
- [x] T006 RED+GREEN: durable board blob, real active-worker delivery through
  the nib task-decision route and production runtime decision drain for
  `worker`/`qc`/`both`, ordering/targets, and `?projection=board`.
- [x] T007 RED+GREEN: `WAITING_HUMAN` outcome-driven decision cards, global
  list/count/status filters, `run`/`node` deep links, exact presentation/expert
  fields, respond/resume, and updated HTTP state.
- [x] T008 RED+GREEN: sidecar populated history/capability projections, routed
  `POST`/`GET`/`DELETE`, reset empty shape, and `sofa.node.sidecar` frames.
- [x] T009 RED+GREEN: worker fleet fields (`active_drain`,
  `reserved_for_drain`, `resources`, device `memory_bytes`/`is_mig`/
  `health_desc`, liveness, `include_dead`, pending claims, empty arrays).
- [x] T010 RED+GREEN: production `RunActor.ReconcileNibTerminalReceipts`
  pin/adopt/persist/ack adoption for file/directory terminal artifacts,
  run/node metadata, browser preview tickets/content for remote nib-only and
  local stores, and authorization failures.
- [x] T011 Add `TestUIContractParity_Adversarial` matrix for credential
  fail-closed checks, artifact ticket scope, stale replay, UTF-8 encoding, and
  empty decision shapes.
- [x] T012 Export pure `run.PublishedArtifactsFromRefs` and
  `RunActor.ReconcileNibTerminalReceipts`, and wire real board interjection
  delivery through nib server/worker/client + runner decision drain.
- [x] T013 Update `spec.md`, `plan.md`, and `tasks.md` to match the real route,
  store ownership, coverage, and readiness polling.
- [x] T014 Run `go test -race -count=1 ./internal/server/...`,
  `go test -race -count=1 ./internal/actor/run -run TestIssue114`, and
  `golangci-lint run ./internal/server/...`.
- [x] T015 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and
  `## Rerun & Compat Tests`; tick all tasks.
