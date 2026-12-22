# Tasks — Issue #150 Global Emergency Stop

TDD order: tests precede or accompany implementation, and every task has a
passing regression test.

## T001 — Harness-first process-tree kill

- [x] T001.1 Track a harness process-tree kill handle through launch and
  teardown for host and shared-container runners.
- [x] T001.2 Signal the full harness tree before waking task cancellation or
  starting container removal.
- [x] T001.3 Real shared-container delayed-removal regression:
  `TestExecContainerRunnerEmergencyKillKillsTreeBeforeCancel`,
  `TestExecContainerRunnerEmergencyKillWinsOverDelayedOrdinaryTeardown`.

## T002 — Authoritative run/task/lease E-Stop transition

- [x] T002.1 Fence TaskActor checkpoint/completion acceptance by
  `EstopGeneration`; reject late writes with no mutation.
- [x] T002.2 Retire active registry leases idempotently during E-Stop.
- [x] T002.3 Park RunActor with E-Stop generation and recover from last
  checkpoint on global Resume.
- [x] T002.4 Real-actor integration regression:
  `TestGlobalEstopRealActorsRetireTaskLeaseAndResumeRecovers`,
  `TestTaskActor_GlobalEstopFencesLateCheckpointAndCompletion`.

## T003 — Queued dispatch and worker admission fence

- [x] T003.1 Reject dispatcher claims and launches while the durable E-Stop
  latch is active.
- [x] T003.2 Reject registry `ClaimSlot` while the latch is active.
- [x] T003.3 Reject worker `start_task` with `409 EMERGENCY_STOP` when the latch
  is active.
- [x] T003.4 Regressions:
  `TestDispatcherDoesNotLaunchQueuedTaskWhileGlobalEstopLatchActive`,
  `TestProcessRegistryActor_EmergencyStopGenerationFencesLatchAndClaims`,
  `TestTaskWorker_EmergencyStopRejectsQueuedStartTaskAndOneShotAdmission`.

## T004 — Generation-fenced durable latch and reconciliation

- [x] T004.1 Monotonic registry latch generation; reject stale writes; report
  generation on heartbeat.
- [x] T004.2 Reconcile registry latch from authoritative Operator state with
  bounded retry and surfaced `RegistryLatchError`.
- [x] T004.3 Generation-fence overlapping E-Stop/Resume.
- [x] T004.4 Regressions:
  `TestSystemEmergencyStop_RegistryLatchOutageReportsErrorAndRecovers`,
  `TestProcessRegistryActor_EmergencyStopGenerationFencesLatchAndClaims`.

## T005 — Complete worker workload coverage

- [x] T005.1 Track one-shot `execute_action` and `poll_trap` workload lifetimes.
- [x] T005.2 Cancel one-shot workloads in Phase 2 strictly after harness tree
  kill.
- [x] T005.3 Wire production cleanup hook into default worker assembly.
- [x] T005.4 Regressions:
  `TestTaskWorker_EmergencyStopCancelsOneShotOnlyAfterHarnessKill`,
  `TestEmergencyWorkloadCleanupHook`.

## T006 — Status, discovery failures, and durable outcomes

- [x] T006.1 Report worker discovery failures explicitly as unconfirmed, never
  confirmed zero.
- [x] T006.2 Retain generation-scoped worker outcomes in Operator state and
  surface on GET/status after reload.
- [x] T006.3 Render discovery-failed, pending, latch-error, and retained outcomes
  in CLI and WebUI.
- [x] T006.4 Regressions:
  `TestSystemEmergencyStop_DiscoveryFailureIsUnconfirmedAndPersistsAcrossReload`,
  `TestOperatorActor_RecordWorkerEstopOutcomes_PersistsAndIgnoresStaleGeneration`,
  `system-estop.spec.ts`.
