# Tasks: Fix Issue #104 — Nib Running Status and Live Logs

## Story 1 — Immediate LAUNCHING -> RUNNING

- [x] T001 Add failing domain tests for `MarkRunning`: accepted from
  `LAUNCHING`, idempotent duplicate, stale generation/attempt/lease rejection,
  and rejection from paused/waiting/terminal states.
- [x] T002 Add `MarkRunningReq`/`MarkRunningResp` DTOs and a fenced
  `MarkRunning` domain decision in `nib/actor/task/domain`.
- [x] T003 Add `MarkRunning` to `contracts/actors/task_spec.go` and regenerate
  `nib/actor/gen/task`; cover the generated actor path with tests.
- [x] T004 Call the execution-start transition from `nib/worker/execute.go`
  with idempotent retry behavior and tests that assert stale fences are safe.

## Story 2 — Nib Task Event Projection for Logs

- [x] T005 Add failing tests proving a nib-backed node log request reads nib
  task events and supports `tail_lines`, streamed NDJSON framing, and legacy
  `BlobStore` fallback.
- [x] T006 Add a nib task event projection/store in `nib/server` and read
  methods in `nib/client` with per-task isolation and bounded retention.
- [x] T007 Wire `handleGetNodeLogs` and `MCPNodeLogs` to the nib projection when
  the node has a nib `TaskID`, keeping legacy behavior otherwise.
- [x] T008 Broadcast live nib task log events on the existing WebSocket node-log
  contract and add tests for subscriber filtering and run/node isolation.

## Story 3 — Session Runtime & Status Projection

- [x] T009 Add failing tests for `NodeDetailResponse` `active_phase`,
  `worker_session.runtime`, and `qc_session.runtime` derived from nib task
  events, including malformed/oversized noise and `boardOnly`.
- [x] T010 Implement nib task runtime digest projection and wire it into
  `handleGetNodeDetail` after nib task status application.
- [x] T011 Invalidate stale cached `QUEUED_SLOT` task state when nib task status
  events arrive, with rerun/idempotency tests.

## Compatibility & Verification

- [x] T012 Add backward-compatibility tests for existing `NodeDetailResponse`
  fields, node status enum mapping, log headers, and `tail_lines` validation.
- [x] T013 Run targeted `go test -race -count=1` on changed packages,
  `golangci-lint run` on changed packages, and `nibboundary` if `nib/` changed.
- [x] T014 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and
  `## Rerun & Compat Tests`.

## QC Round 1 Rework

- [x] R001 Add producer-boundary regressions in `internal/worker/runner` proving
  `harnessEventPayloadFor`/`forwardHarnessEvents` preserve scrubbed
  `session_id`, `model`, and full `usage` counters (worker/qc/nil usage).
- [x] R002 Fix `harnessEventPayloadFor` to serialize scrubbed `session_id`,
  `model`, and `usage`, and fix `taskEventMapper.sessionAttribution` so explicit
  producer identity wins over an advanced `SessionRegistry` for worker and qc.
- [x] R003 Add scheduler-backed `TestTaskRunningNotificationAfterResume` and
  worker-dead rebind coverage, then include `Attempt`/`LeaseID` in the
  `task_running` notification dedup key while keeping duplicate `MarkRunning`
  idempotent.
- [x] R004 Add `TestNibRuntimeIgnoresStaleLegacyEpoch` rows for stale legacy
  epoch, legacy epoch 0, matching epochs, and excluded prior-epoch events; use
  the authoritative nib/run epoch for nib-backed runtime projection and
  generation-fenced event queries.
- [x] R005 Add `TestNibRuntimeFallsBackWhenEventEndpointMissing` covering 404,
  `Found:false`, and board-only reads, alongside interface-absent, empty-ledger,
  and normal nib runtime controls; fall back to the legacy archive whenever nib
  event projection is unavailable/not found, while an authoritative empty ledger
  suppresses legacy.
- [x] R006 Add `TestTaskEventRedactionPreservesAttributedUsage` and streaming
  chunk/finalization regressions; scrub structured event metadata atomically
  while keeping streaming secret redaction for freeform text chunks.
- [x] R007 Run targeted `go test -race -count=1` on all changed packages,
  `golangci-lint run` on changed packages, and `nibboundary` over `nib/...`;
  refresh `/.sofa/artifacts/summary.md`.
