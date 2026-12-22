# Issue #149 — Global System Pause and Resume

## Schema Contract

The durable schema and REST/MCP/CLI/WS wire contract live in
[`contracts/system-pause.md`](contracts/system-pause.md).

## Admission Cutoff

The durable global pause lock is authoritative for all new work admission:

1. `OperatorActor.SystemPause` commits `SystemPause.Paused=true` and a new
   `SystemGeneration` before issuing asynchronous per-Run `PauseRun` RPCs.
2. Fresh `RunActor.StartRun` registration is atomic with the pause transition via
   `UpsertRun{RequireNotPaused:true}`; a Run that loses the race is refused with
   structured `SYSTEM_PAUSED`, its partial persisted state is cleaned up, and
   REST returns HTTP 409.
3. Recovered, never-admitted partial uploads (`SeedsApplied=false`) go through
   the same guarded first registration before seeding or returning accepted.
4. Every fresh task, merge-enqueue, and after-action side effect in reconcile
   re-checks the durable gate at the side-effect boundary, so an in-flight
   reconcile that started before `Pause All` commits cannot admit work while the
   lock is active.
5. Rerun, queued manual resume, fork/diverge, and late MCP operations honor the
   same durable gate and surface the same structured `SYSTEM_PAUSED` error.
6. Unfinished pause/resume transitions are re-driven through a durable,
   generation-fenced retry reminder with bounded backoff; transient progress
   record failures converge without repeating the public request or restarting.

## Transition Outcome Semantics

Responses keep outcome sets distinct:

- **Pending**: `PendingRunIDs` / `PendingCount` — targets whose outcome is not yet
  confirmed. The optimistic pause/resume response only moves pending IDs here
  and never claims them applied.
- **Queued**: `QueuedRunIDs` / `QueuedCount` — resume was acknowledged as deferred
  behind an in-progress cooperative pause, not completed.
- **Applied**: `AppliedRunIDs` — targets with a confirmed outcome.
- **Resumed**: `ResumedRunIDs` — only targets confirmed back to `RUNNING` with
  cleared pause provenance. Never populated from optimistic pending IDs.
- **Failed**: `FailedRuns` — per-target error text; failures remain visible after
  the lock clears and are retried when an incomplete transition is re-driven.

Authoritative status (`GET /api/v1/system/pause`, `sofa pause --status`, and MCP
status) derives counts from durable `RunSummary` pause provenance. Any upsert or
removal that changes displayed lock state or manual/global counts publishes a
revisioned `system_pause_changed` snapshot, including provenance changes after a
global transition has no pending targets. The dashboard accepts newer revisions
and re-arms its pending poll with bounded backoff after transient errors.

## Traceability

| Requirement | Acceptance regression |
| --- | --- |
| Fresh admission atomic with pause | `TestRunActor_StartRun_OperatorAdmissionRejectedWhileGloballyPaused`, `TestRunActor_StartRun_PauseAllDuringArchiveDownloadRejectsAdmission`, `TestSystemPause_RunSubmitBackendSystemPausedMaps409` |
| Recovered partial upload fenced | `TestRunActor_StartRun_RecoveredPartialUploadFencedByAtomicPause`, `TestSystemPause_RunSubmitLateRaceRejectsAndCleansUp` |
| Rerun / queued resume / late MCP fence | `TestRunActor_RerunNode_FencedByGlobalPauseAndClearsPauseProvenance`, `TestRunActor_QueuedManualResume_FencedByGlobalPause`, `TestSystemPause_MCPEarlyAndLateRefusalsPreserveProtocolError` |
| Side-effect admission boundary | `TestRunActor_Reconcile_RemoteAnchorOverlapFencedByGlobalPause` |
| Grace replay preserves deadline | `TestRunActor_PauseReplay_SameGenerationPreservesGraceDeadline` |
| Durable transition retry convergence | `TestOperatorActor_SystemResume_TransientRecordErrorConvergesViaReminder`, `TestSystemPause_WSHubForwardsProgressEvent` |
| Pending/queued/resumed/failed distinct on wire and CLI | `TestOperatorActor_SystemResume_FailedTargetStaysConfirmedSeparatelyAndRetries`, `TestOperatorActor_SystemResume_QueuedTargetIsNotReportedAsResumed`, `TestSystemPauseCommand_ResumeReportsPendingQueuedResumedAndFailedDistinctly` |
| Revisioned progress and provenance delivery | `TestOperatorActor_UpsertRun_PublishesStatusWhenManualProvenanceChangesAfterPauseAll`, `TestOperatorActor_SystemPauseProgress_PublishesAuthoritativeFailureAndResumeRevision`, WebUI `updates manual and global counts when manual provenance changes after Pause All settles` |
| Dashboard poll re-arm backoff | WebUI `re-arms the pending status poll with bounded backoff after transient failures` |
