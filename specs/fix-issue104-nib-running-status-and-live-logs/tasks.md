# Tasks: Fix Issue #104 — Nib Running Status and Live Logs

## Story 1 — Immediate LAUNCHING -> RUNNING

- [ ] T001 Add failing domain tests for `MarkRunning`: accepted from
  `LAUNCHING`, idempotent duplicate, stale generation/attempt/lease rejection,
  and rejection from paused/waiting/terminal states.
- [ ] T002 Add `MarkRunningReq`/`MarkRunningResp` DTOs and a fenced
  `MarkRunning` domain decision in `nib/actor/task/domain`.
- [ ] T003 Add `MarkRunning` to `contracts/actors/task_spec.go` and regenerate
  `nib/actor/gen/task`; cover the generated actor path with tests.
- [ ] T004 Call the execution-start transition from `nib/worker/execute.go`
  with idempotent retry behavior and tests that assert stale fences are safe.

## Story 2 — Nib Task Event Projection for Logs

- [ ] T005 Add failing tests proving a nib-backed node log request reads nib
  task events and supports `tail_lines`, streamed NDJSON framing, and legacy
  `BlobStore` fallback.
- [ ] T006 Add a nib task event projection/store in `nib/server` and read
  methods in `nib/client` with per-task isolation and bounded retention.
- [ ] T007 Wire `handleGetNodeLogs` and `MCPNodeLogs` to the nib projection when
  the node has a nib `TaskID`, keeping legacy behavior otherwise.
- [ ] T008 Broadcast live nib task log events on the existing WebSocket node-log
  contract and add tests for subscriber filtering and run/node isolation.

## Story 3 — Session Runtime & Status Projection

- [ ] T009 Add failing tests for `NodeDetailResponse` `active_phase`,
  `worker_session.runtime`, and `qc_session.runtime` derived from nib task
  events, including malformed/oversized noise and `boardOnly`.
- [ ] T010 Implement nib task runtime digest projection and wire it into
  `handleGetNodeDetail` after nib task status application.
- [ ] T011 Invalidate stale cached `QUEUED_SLOT` task state when nib task status
  events arrive, with rerun/idempotency tests.

## Compatibility & Verification

- [ ] T012 Add backward-compatibility tests for existing `NodeDetailResponse`
  fields, node status enum mapping, log headers, and `tail_lines` validation.
- [ ] T013 Run targeted `go test -race -count=1` on changed packages,
  `golangci-lint run` on changed packages, and `nibboundary` if `nib/` changed.
- [ ] T014 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and
  `## Rerun & Compat Tests`.
