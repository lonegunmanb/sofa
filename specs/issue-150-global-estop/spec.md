# Issue #150 — Global Emergency Stop (E-Stop)

## Schema Contract

The durable schema and REST/MCP/CLI/WebUI wire contract live in
[`contracts/estop.md`](contracts/estop.md).

## Harness-First Kill Invariant (HARD PRIORITY)

On a `StartTask` worker E-Stop and on the server E-Stop fan-out:

1. **Priority #1** MUST terminate the Agent Harness process tree (plugin wrapper
   plus all agent/tool descendants) and sever the LLM Proxy / gRPC session
   IMMEDIATELY, before any sandbox container kill, log flush, or blocking I/O.
2. The kill handle for the harness process tree MUST be tracked from launch
   through teardown, including the shared `ExecContainerRunner` epoch-container
   path, and MUST be registered before task context cancellation can unwind the
   opener into ordinary teardown.
3. Signaling the harness tree MUST occur before waking task cancellation or
   starting container removal.
4. Phase 2 cleanup (sandbox containers, one-shot `action`/`trap` RPC contexts,
   log flush) runs only after Phase 1 harness tree termination has been issued.

## Durable Operator Lock and Generation Fencing

1. `OperatorActor.SystemEmergencyStop` commits the durable operator E-Stop lock
   (`active`, monotonic `generation`, `reason`, `updated_at`) before any
   asynchronous worker or run fan-out.
2. The registry E-Stop latch carries the authoritative Operator generation. Latch
   writes are monotonic: stale generation writes are rejected, and the registry
   reports the applied generation on heartbeat.
3. Registry latch reconciliation from authoritative Operator state is durable and
   retried on transient registry/state-store failures. A failed latch write is
   surfaced as a non-empty `RegistryLatchError` and retried; the error is never
   swallowed.
4. Overlapping E-Stop and Resume requests are generation-fenced so registry and
   worker state cannot commit in reverse generation order.

## Authoritative Run / Task / Lease Transition

1. E-Stop parks authoritative `RunActor` state with `PauseSource=estop` and the
   Operator generation, and fences active nib `TaskActor` attempts with
   `EstopGeneration` (monotonic).
2. Active TaskActor attempts are retired and confirmed, and their
   `ProcessRegistryActor` leases are released idempotently so worker slots are
   freed.
3. Checkpoint and completion acceptance at the authoritative `TaskActor`
   boundary is fenced by `EstopGeneration`; late writes from attempts that were
   active at E-Stop are rejected with no state mutation, even after the durable
   lock commits.
4. Global Resume with a newer Operator generation clears `EstopGeneration`, does
   not resume manually paused runs, and recovers stopped attempts from their last
   completed checkpoint.

## Admission Fence for Queued and In-Transit Work

1. The durable E-Stop fence applies to the standalone nib dispatcher: queued,
   pending, and replayed claims MUST NOT launch work while the latch is active.
2. `ProcessRegistryActor.ClaimSlot` rejects new claims while the latch is active.
3. Worker `start_task` admission rejects requests with `409 EMERGENCY_STOP` when
   the worker has applied the active latch, including requests already in transit
   and requests arriving at newly registered workers.
4. Workers apply the latch on every heartbeat/reconnect observation, and new
   workers MUST observe the durable latch before admitting work.

## Complete Worker Workload Coverage

1. E-Stop tracking covers every production worker workload lifetime: `start_task`
   harness trees, one-shot `execute_action` and `poll_trap` RPC contexts, and
   sandbox containers.
2. Active one-shot action/trap work is cancelled in Phase 2 strictly after the
   Phase 1 harness tree kill.
3. The default Sofa worker assembly wires a production emergency cleanup hook
   that force-cleans sandbox containers and executor state.

## Status, Discovery Failures, and Durable Outcomes

1. Worker enumeration failure is NOT returned as a successful empty fan-out. It
   is reported explicitly as `discovery_failed` / unconfirmed with a
   `WorkerDiscoveryError`; the CLI never claims confirmed zero slots when worker
   discovery failed.
2. Per-worker fan-out outcomes (confirmed, unreachable, killed leases, errors)
   are retained in durable Operator state scoped to the active E-Stop generation,
   so authoritative status (`GET /api/v1/system/estop`) and dashboard reload
   preserve unreachable workers and killed-lease counts.
3. The WebUI renders explicit discovery-failed, pending, and
   `RegistryLatchError` states instead of displaying zero.

## Traceability

| Requirement | Acceptance regression |
| --- | --- |
| Harness-first real shared-container tree kill before cancel/removal | `TestExecContainerRunnerEmergencyKillKillsTreeBeforeCancel`, `TestExecContainerRunnerEmergencyKillWinsOverDelayedOrdinaryTeardown` |
| Authoritative RunActor/TaskActor/registry lease retirement + Resume recovery | `TestGlobalEstopRealActorsRetireTaskLeaseAndResumeRecovers`, `TestTaskActor_GlobalEstopFencesLateCheckpointAndCompletion` |
| Checkpoint/completion fenced at authoritative boundary | `TestTaskActor_GlobalEstopFencesLateCheckpointAndCompletion`, `TestCheckpointAndCompleteFencedByGlobalEstop` |
| Dispatcher/registry/worker admission fence | `TestDispatcherDoesNotLaunchQueuedTaskWhileGlobalEstopLatchActive`, `TestProcessRegistryActor_EmergencyStopGenerationFencesLatchAndClaims`, `TestTaskWorker_EmergencyStopRejectsQueuedStartTaskAndOneShotAdmission` |
| Complete worker workload tracking and production cleanup hook | `TestTaskWorker_EmergencyStopCancelsOneShotOnlyAfterHarnessKill`, `TestEmergencyWorkloadCleanupHook` |
| Generation-fenced durable latch, retry, and stale rejection | `TestSystemEmergencyStop_RegistryLatchOutageReportsErrorAndRecovers`, `TestProcessRegistryActor_EmergencyStopGenerationFencesLatchAndClaims`, `TestOperatorActor_RecordWorkerEstopOutcomes_PersistsAndIgnoresStaleGeneration` |
| Discovery failure and durable generation-scoped outcomes | `TestSystemEmergencyStop_DiscoveryFailureIsUnconfirmedAndPersistsAcrossReload`, `TestSystemEmergencyStop_OutcomePersistenceAndReload` |
| WebUI explicit states | `system-estop.spec.ts` |
