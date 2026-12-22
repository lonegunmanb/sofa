# Issue #150 Wire & Durable Contract

## REST

- `POST /api/v1/system/emergency-stop` body `{"reason": string}` returns the
  flat `SystemPauseResp` snapshot. Key fields: boolean `estop`, boolean
  `paused`, `pause_source`, `killed_leases`, `worker_acks`, `unreachable_workers`,
  `worker_estop_status`, `worker_discovery_error`, `registry_latch_error`,
  `reason`, `updated_at`, and the monotonic `generation` / `revision`.
  Each `worker_acks` entry is flat: `worker_app_id`, `process_id`,
  `killed_leases`, `killed_task_ids`, `error`.
- `POST /api/v1/system/resume` clears the active lock with a newer monotonic
  `generation`.
- `GET /api/v1/system/pause` returns the retained generation-scoped worker
  outcomes after a dashboard reload.
- `POST /api/v1/system/pause` is the separate cooperative pause endpoint; it
  does not replace the E-Stop contract.

`worker_estop_status` values:

- `confirmed` — every discovered worker acknowledged and confirmed counts are
  valid, including a confirmed zero fan-out.
- `unreachable` — at least one worker could not be reached; killed counts are
  not a confirmed total.
- `pending` — fan-out is still in flight/incomplete.
- `discovery_failed` — worker enumeration failed; see `worker_discovery_error`
  and never report the killed counts as a confirmed zero.

`registry_latch_error` is a non-empty string while the generation-fenced
registry latch write is failing and pending durable retry; it is empty once
reconciled.

## MCP

`sofa_system_emergency_stop`, `sofa_system_resume`, and
`sofa_system_pause_status` mirror the REST commit, generation-fenced durable
reconciliation, and flat status fields.

## Registry

- `SetEmergencyStop{Enabled, Reason, Generation}`: monotonic generation; a
  generation lower than the applied latch generation, or a conflicting
  enabled/disabled change for the same generation, returns `Stale=true` and
  does not change the latch. Repeating the same generation and state is
  idempotent.
- `HeartbeatResp` exposes `EmergencyStop` and `EmergencyStopGeneration`.
- `ClaimSlot` is rejected while `EmergencyStop=true`.

## TaskActor

- `PauseTaskReq` carries `EstopGeneration`. `TaskActor` records the maximum
  observed `EstopGeneration` on the task and queues release of any active or
  pending claim; the task converges to `PAUSED` once the registry confirms the
  claim is closed.
- `CheckpointReq` and `CompleteTaskReq` arriving while `EstopGeneration > 0`
  return `Accepted=false` with an emergency-stop reason and MUST NOT mutate
  `CheckpointSeq` or terminal state.
- `ResumeTask` with a newer control version clears `EstopGeneration`, preserves
  the last `CheckpointSeq`, and requeues the task.

## Worker

- `start_task` returns HTTP `409` with error code `EMERGENCY_STOP` while the
  worker's observed latch is active.
- Repeated `emergency_stop` requests for the same generation are idempotent and
  return the originally recorded acknowledgement; stale generations are
  rejected without mutating state.
- E-Stop cleanup is generation-scoped: exact captured handles are removed and
  resources created by a newer Resume generation are never removed.
- E-Stop execution order is observable: Phase 1 kills the harness process tree and
  severs the LLM proxy/gRPC session; Phase 2 cancels one-shot action/trap
  contexts and force-cleans only the generation-scoped handles.
