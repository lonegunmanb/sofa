# Feature Specification: Slice 205 — Standalone `nib` Worker/Server/Client/CLI

## Summary

Build the first standalone `nib` work-plane loop with zero HCL, DAG, or Git
dependencies in `nib/` and `cmd/nib`:

- `nib/worker/executor`: the frozen `TaskExecutor`/`Runtime` SPI and
  `BuiltinExecutor` registry.
- `nib/worker`: a lightweight `TaskWorker` that registers real supported
  executors, sends heartbeats, serves control RPCs, runs executors, persists
  two-phase checkpoints, settles terminal outcomes, and self-fences.
- `nib/client`: the standard Go SDK used by external callers and later `sofa`
  embedded/external modes.
- `nib/server`: the pure work-plane HTTP/WS API and Actor host assembly for
  `TaskActor` and `ProcessRegistryActor`.
- `cmd/nib`: the standalone `nib server` and `nib worker` CLI.

## User Stories

### US1 — Standalone executor SPI and registry
As an integrator, I can implement `executor.TaskExecutor`, register it in a
`BuiltinExecutor`. I can query exactly the executors that completed in-process
registration.

**Acceptance**:
- `BuiltinExecutor.Register` rejects blank names, nil executors (including
  typed-nil interface values), and duplicate registrations.
- `SupportedExecutors()` returns sorted, deduplicated names of registered
  executors only.
- `Execute` dispatches by `AssignedTask.Spec.Executor`; an unknown executor
  returns an error.

### US2 — Standalone TaskWorker
As an operator, I can start a `nib worker` that registers its real
`SupportedExecutors`, heartbeats, serves `ping`/`start_task`/`abort_task`/
`pause_task`, executes assigned work, advances checkpoints monotonically, and
settles terminal outcomes.

**Acceptance**:
- Worker registration advertises only `BuiltinExecutor.SupportedExecutors()`.
- Heartbeat cadence comes from `RegisterProcessResp.HeartbeatIntervalMs` when
  present, otherwise `registry.DefaultHeartbeatInterval`.
- `FenceRequired` or `StatusDead` cancels active work, rotates `ProcessID`,
  preserves AppID/taints/capacity, and re-registers.
- Checkpoints are strictly monotonic after the assigned starting sequence,
  write the blob before the fenced TaskActor RPC, and advance only on
  acceptance.
- `CompleteTask` is sent only for terminal outcomes; pause, abort, fence, and
  cancellation never complete the task.
- Control endpoints reject stale `ProcessID`s and deduplicate retried starts,
  including retries arriving after the original assignment has completed, using
  a bounded process-fence-scoped assignment ledger keyed by lease identity and
  task/generation/attempt fallback.
- `MuxWithAppToken` guards Dapr-invoked control routes with the configured
  `dapr-api-token` header when a token is supplied.

### US3 — Standalone `nib server`
As a caller, I can submit, observe, control, and acknowledge tasks and manage
workers/decisions/blobs/events over HTTP and WebSocket.

**Acceptance**:
- Routes: `/api/v1/tasks`, `/api/v1/tasks/{task_id}` and its `pause`, `resume`,
  `cancel`, `ack` sub-routes; `/api/v1/workers` and taint updates;
  `/api/v1/decisions` and answer; `/api/v1/blobs/presign` and
  `GET`/`PUT`/`HEAD /api/v1/blobs/*`; `/api/v1/ws`; `/healthz`.
- Bearer token authentication is constant-time and mandatory unless tokenless
  dev mode is explicitly enabled on a loopback listener.
- WebSocket auth accepts Bearer or `sofa.bearer.<base64url>` and negotiates
  `sofa.v1`.
- Origin checks reject `null` and mismatched hosts on state-changing requests.
- Blob presign delegates to an S3 `blob.Presigner` when available; otherwise
  the server mints local HMAC-SHA256 capability URLs bound to method, key,
  expiry, and upload digest/size. Presigned requests bypass Bearer only when
  the capability verifies; PUT enforces exact length and digest.
- Decision answers are persisted; linked task decisions transition TaskActor
  without auto-queuing. Resume from `DECISION_ANSWERED` requires exact
  `decision_id` and a strictly newer `control_version`.
- Task and worker lifecycle events are broadcast over `/api/v1/ws` with bounded
  per-client buffers and `?topics=` filtering.
- The dispatcher keeps a stable `ClaimKey=(task|generation|attempt|claimSeq)` and
  `IssuedAt` across retries of the same pending claim, rotates the key for a
  fresh attempt, compensates a rejected bind or failed start by releasing the
  claim, and reports a failed worker start as suspect before release.
- Actor host registers generated `TaskActor` and `ProcessRegistryActor`, injects
  relay/wake subscriptions, Dapr state/reminder boundaries, and claim release.

### US4 — Standard `nib/client` SDK
As an application, I can use a strong typed Go client for every work-plane
operation, including WebSocket event streaming.

**Acceptance**:
- `SubmitTask` defaults missing `issued_at`/`submit_deadline` without extending
  a supplied deadline.
- All requests use context-aware `http.NewRequestWithContext`, close response
  bodies, send Bearer auth, and decode structured API errors into `*APIError`.
- `WatchEvents` maps HTTP(S) to WS(S), supports `?topics=`, Bearer auth, and
  the `sofa.v1` subprotocol.

### US5 — CLI
As an operator, I can run `nib server` and `nib worker` with flags/env for
Dapr, state, taints, capacity reservations, and local/S3 blob storage.

**Acceptance**:
- `go build -o <output> ./cmd/nib` (or `cd cmd/nib && go build .`) succeeds.
  A repository-root `go build ./cmd/nib` cannot use Go's default `nib` output
  name because the top-level `nib/` directory occupies that path.
- `go list -deps ./cmd/nib` contains no `sofa/internal`, `golden`, `hcl/v2`,
  `go-cty`, or Git packages.
- `nib worker` starts with an empty `BuiltinExecutor` (no fabricated
  executors).

## Non-Goals

- No `ProcessExecutor` (slice 209), no pure resource scheduling changes (210),
  no UDS LLM proxy (211).
- No changes to `nib/worker/daemon`.

## Compatibility & Constraints

- All production functions satisfy `funlen <= 80` and `gocognit <= 30`.
- No production test backdoors.
- No hand edits to generated actor or TLA artifacts.
