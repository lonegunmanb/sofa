# Tasks: 060c NodeActor Conversation, Wake-up and Recovery

Legend: `(RED)` failing test written and run first · `(GREEN)` minimal implementation ·
`(REFACTOR)` cleanup with tests green.

## Phase 1 — Checkpoint timeline sequence

- [x] T1.1 (RED) `internal/actor/node/node_test.go`
      `TestNodeActor_CheckpointTimelineSeqSurvivesStateRoundTrip`: a checkpoint carrying `TimelineSeq`
      keeps it through the node-state JSON round-trip and a fresh-actor rehydration, and
      `timeline_seq` is omitted when zero. (Originally written in
      `internal/checkpoint/checkpoint_test.go`, which the §5 scope lock does not allow; re-housed here
      where it covers the restart path the replay actually depends on. **(QC-013)**)
- [x] T1.2 (GREEN) `internal/checkpoint/model.go`: added
      `TimelineSeq uint64 `json:"timeline_seq,omitempty"`` after `Seq`.

## Phase 2 — NodeActor types and RPC surface

- [x] T2.1 (RED) `internal/actor/node/node_test.go`
      `TestNodeActor_PostBoardMessagePersistsEntryAndIncrementsCounter`: `PostBoardMessage` persists an
      `agent_reply` (the agent's `sofa_post_message`), resets `PendingUnrepliedHumanCount`, trims the
      text, rejects a stale epoch, a blank message and a `SUCCEEDED` node without mutating state.
- [x] T2.2 (RED) `internal/actor/node/node_test.go`
      `TestNodeActor_ListConversationHonoursAfterSeqCursor`: `AfterSeq` cursor, ascending order,
      epoch-agnostic read.
- [x] T2.3 (RED) `internal/actor/node/node_test.go`
      `TestNodeActor_BootstrapSessionContextDrainsPendingInterjectionsOnce`: one atomic read of
      checkpoints+conversation+pending interjections, `StaleEpoch` for an old epoch, a single
      bootstrap response carries every pending message and a second call delivers none of them again.
- [x] T2.4 (GREEN) `internal/actor/node/types.go`: `EnqueueInterjectionReq.RunPaused`,
      `ResetForRerunReq.ClearConversation`, `GetNodeStateResp.Conversation`/`PendingUnrepliedHumanCount`,
      `ListConversationReq/Resp`, `PostBoardMessageReq/Resp`, `BootstrapSessionContextReq/Resp`.
- [x] T2.5 (GREEN) `internal/actor/node/actor.go`: `persistedNodeState` gained `NextTimelineSeq`,
      `Conversation`, `PendingUnrepliedHumanCount`; helpers `nextTimelineSeqLocked`,
      `appendConversationEntryLocked`, `appendDecisionRequestEntryLocked`,
      `appendDecisionResponseEntryLocked`, `latestCompletedCheckpointSeq`, `archiveConversationLocked`;
      `GetState` projects the conversation, the counter and each checkpoint's `TimelineSeq`.
- [x] T2.6 (GREEN) `internal/actor/node/actor.go`: `PostBoardMessage`, `ListConversation`,
      `BootstrapSessionContext`.
- [x] T2.7 (GREEN) `internal/actor/node/actor.go`/`control_plane_client.go`: `ClientStub` fields plus
      `RemoteNodeControlPlane` implementations mapping a stale epoch onto `checkpoint.ErrStaleEpoch`.
- [x] T2.8 (REFACTOR) RPCs stay thin: sequence allocation, entry creation, card invalidation/answering
      and the resume path each live in a single `*Locked` helper shared by every producer.

## Phase 3 — Timeline monotonicity and conversation producers

- [x] T3.1 (RED) `TestNodeActor_TimelineSeqIsMonotonicAcrossCheckpointsAndConversation` `internal/actor/node/node_test.go`: checkpoint + conversation `TimelineSeq` never
      collide and are strictly increasing in creation order.
- [x] T3.2 (GREEN) `internal/actor/node/actor.go`: `BeginCheckpoint` stamps `TimelineSeq` in the same
      critical section as `Seq`.
- [x] T3.3 (GREEN) `internal/actor/node/actor.go`: `ReportNodeOutcome` appends a `decision_request`
      entry when it creates a `DecisionCard` (`WaitForConfirmation` for `trap_*`).
- [x] T3.4 (GREEN) `internal/actor/node/actor.go`: `SubmitDecision` records the `decision_response` on
      the answered card entry.
- [x] T3.5 (GREEN) `internal/actor/node/actor.go`: `AdvanceForRework` appends its rework instruction on
      the timeline.

## Phase 4 — Wake-up matrix

- [x] T4.1 (RED) `TestNodeActor_EnqueueInterjectionFailedNodeWakesNewEpoch` `internal/actor/node/node_test.go`: `FAILED` + interjection → `CurrentEpoch++`,
      `QUEUED_SLOT`, `QCLedgerSnapshot` retained.
- [x] T4.2 (RED) `internal/actor/node/node_test.go`
      `TestNodeActor_EnqueueInterjectionWaitingHumanAutoResumes`: `WAITING_HUMAN` + `request_decision`
      card → auto-resume with epoch++ and the card settled as `ANSWERED` carrying the chat text as
      `AnswerText`/`AnsweredAt`, so it can never be submitted again.
- [x] T4.3 (RED) `TestNodeActor_EnqueueInterjectionRejectsTrapHumanAndTerminalNodes` `internal/actor/node/node_test.go`: `WAITING_HUMAN` + `trap_human` card → rejected,
      epoch unchanged, counter unchanged.
- [x] T4.4 (RED) `TestNodeActor_EnqueueInterjectionPausedRecordsWithoutDispatch` `internal/actor/node/node_test.go`: `SUCCEEDED` → rejected; `RunPaused` → recorded
      with no dispatch and no epoch bump.
- [x] T4.5 (GREEN) `internal/actor/node/actor.go`: `EnqueueInterjection` wake matrix in the documented
      order, reusing the `OnWorkerDead`/`SubmitDecision` resume path.
- [x] T4.6 (REFACTOR) `prepareHumanWakeLocked` is the single shared resume path (epoch++, prune, clear
      lease, `QUEUED_SLOT`, event upsert) used by the FAILED and `WAITING_HUMAN` branches, mirroring
      `OnWorkerDead`/`SubmitDecision`.

## Phase 5 — Rerun conversation semantics

- [x] T5.1 (RED) `internal/actor/node/node_test.go` `TestNodeActor_ResetForRerunConversationModes`:
      `ClearConversation:true` archives the whole timeline, drops pending interjections, zeroes the
      counter and appends `Reason` as the first counted `human_message`; without the flag the history
      survives behind a `rerun_divider` and `Reason` is appended as a counted `human_message`.
- [x] T5.2 (GREEN) `internal/actor/node/actor.go`: `ResetForRerun` `ClearConversation`/`Reason`
      consumption while preserving epoch++/checkpoint-clear/QCLedger/`ClearInterjections`.

## Phase 6 — RunActor targeted wake and rerun

- [x] T6.1 (RED) `TestRunActor_RerunNodeTargetsReasonAtTargetOnly` `internal/actor/run/run_actor_test.go`: a cascaded sibling reset never receives the
      target's `Reason`, and `ClearConversation` is target-only.
- [x] T6.2 (RED) `TestRunActor_WakeFailedNodeRevivesOnlyTargetedNode` +
      `TestRunActor_WakeFailedNodeRejectsNonFailedNode` `internal/actor/run/run_actor_test.go`: A and B both `FAILED`; wake A → Run `RUNNING`,
      A `QUEUED_SLOT`, B still `FAILED`.
- [x] T6.3 (RED) `TestRunActor_NotifyNodeEventForwardsSingleNotificationIdempotently` `internal/actor/run/run_actor_test.go`: stale-epoch `NotifyNodeEvent` is idempotent.
- [x] T6.4 (GREEN) `internal/actor/run/types.go`: `RerunNodeReq.ClearConversation`,
      `WakeFailedNodeReq/Resp`, `NotifyNodeEventReq/Resp`, `ErrCodeInvalidState`, `ErrCodeStaleEpoch`.
- [x] T6.5 (GREEN) `internal/actor/run/run_actor.go`: targeted `Reason`/`ClearConversation` in the
      `RerunNode` cascade loop.
- [x] T6.6 (GREEN) `internal/actor/run/run_actor.go`: `OnNodeEvent` `FAILED → RUNNING` recovery with
      reconcile reminder re-arm.
- [x] T6.7 (GREEN) `internal/actor/run/run_actor.go`: `WakeFailedNode` and `NotifyNodeEvent`.

## Phase 7 — Runner control plane parity

- [x] T7.1 (RED) `internal/worker/runner/runner_test.go`: `LocalNodeControlPlane` bootstrap/list/post
      round-trip and counter accounting (exercised by the timeline bootstrap test's post-reply and
      `ListConversation` assertions).
- [x] T7.2 (GREEN) `internal/worker/runner/types.go`: `NodeControlPlane` conversation surface +
      `SessionBootstrap` + `LocalNodeControlPlane` implementation/persistence.
- [x] T7.3 (GREEN) `internal/actor/node/control_plane_client.go`: `RemoteNodeControlPlane`
      implementations with epoch-fencing error mapping.

## Phase 8 — Runner timeline replay and board prompts

- [x] T8.1 (RED) `TestWorkerRunnerBootstrapsInterleavedTimelineOnceWithoutDiaryDuplicate` `internal/worker/runner/runner_test.go`: Turn-1 prompt contains
      `## Interleaved Node Timeline` exactly once and no duplicated diary; the bootstrap's
      `UnrepliedHumanCount` reaches `InitialUnrepliedHumanCount`.
- [x] T8.2 (RED) `TestWorkerRunnerWaitingHumanAutoCheckpointRecordsOpenQuestion` `internal/worker/runner/runner_test.go`: `OutcomeWaitingHuman` fallback diary carries
      the asked question in `OpenQuestions`.
- [x] T8.3 (RED) `TestWorkerRunnerBoardDecisionsReachNegotiationAndQCPromptsReadOnly` `internal/worker/runner/runner_test.go`: negotiation/QC prompts contain the board
      decision summary and the read-only marker.
- [x] T8.4 (GREEN) `internal/worker/runner/worker_runner.go`: one bootstrap at turn start,
      `FormatInterleavedTimeline` into the Turn-1 prompt, empty `DiarySummary`.
- [x] T8.5 (GREEN) `internal/worker/runner/worker_runner.go`: waiting-human diary fallback question.
- [x] T8.6 (GREEN) `internal/worker/runner/prompt_contract.go`: `formatBoardDecisionContext` injected
      read-only into negotiation/QC builders.

## Phase 9 — Daemon 068 redaction

- [x] T9.1 (RED) `TestDaemonScrubsBoardMessagesBeforePersistence` +
      `TestDaemonScrubsDecisionRequestBeforeOutcomeReport` `internal/worker/daemon/daemon_test.go`: a token planted in `PostBoardMessage.Text`
      and in `DecisionRequest.Question/Context/Options` never survives to the persisted/reported value.
- [x] T9.2 (GREEN) `internal/worker/daemon/daemon.go`: `scrubbingNodeControlPlane` decorator installed
      by `RunnerNodeExecutor.ExecuteNode`; `runNodeTask` scrubs `outcome.DecisionRequest`.

## Phase 10 — Verification

- [x] T10.1 (GREEN) `gofmt -l .` empty.
- [x] T10.2 (GREEN) `go vet ./...` clean.
- [x] T10.3 (GREEN) targeted `-race` suite green.
- [x] T10.4 (GREEN) full `go test ./... -count=1` green.
- [x] T10.5 (GREEN) `research.md` records the observed RED evidence and the reconciled blueprint
      conflicts.

## Phase 11 — Artifact reconciliation

- [x] T11.1 (REFACTOR) `research.md` records every verified anchor plus the captured RED evidence.
- [x] T11.2 (REFACTOR) `spec.md`, `data-model.md` and `contracts/node-conversation-rpc.md` reconciled
      with the binding blueprint (§2): `PostBoardMessage` is the agent reply, the `WAITING_HUMAN` chat
      wake answers the pending card, and `ClearConversation` archives + re-emits `Reason`.
- [x] T11.3 (REFACTOR) dead `Woke` field removed from `PostBoardMessageResp`, the remote mapping, the
      runner `BoardPostResult` and the RPC contract: an agent reply never dispatches, so it can never
      report a wake.

## Phase 12 — QC round-1 repairs (each task ran RED before GREEN)

- [x] T12.1 (RED) `TestNodeActor_RejectedBoardOperationsNeverMutate` `internal/actor/node/node_test.go`:
      a `SUCCEEDED` node with `RunPaused`/`ManualPaused` rejects the message, and a pending trap card
      rejects the agent reply; board, FIFO and counter stay byte-identical. **(QC-005)**
- [x] T12.2 (GREEN) `internal/actor/node/actor.go`: terminal rejection hoisted out of the `!paused`
      branch; chat rejection no longer gated by `!paused`; `PostBoardMessage` rejects while
      `pendingTrapCardLocked` (must be settled with `SubmitDecision`). **(QC-005)**
- [x] T12.3 (RED) `TestNodeActor_BootstrapSessionContextRequiresExactEpochFence` +
      `TestLocalNodeControlPlaneBootstrapSessionContextFencesAndIsAtomic` `internal/actor/node/node_test.go`,
      `internal/worker/runner/runner_test.go`: epoch `0` drains nothing, a stale epoch returns the
      fence error, and four concurrent bootstraps deliver the queue exactly once. **(QC-003)**
- [x] T12.4 (GREEN) `internal/actor/node/actor.go`: `req.Epoch != state.CurrentEpoch` (zero included);
      `internal/worker/runner/types.go`: `RemoteNodeControlPlane` no longer defaults epoch `0`, and
      `LocalNodeControlPlane.BootstrapSessionContext` fences with `checkpoint.ErrStaleEpoch` while
      holding `c.mu` across the epoch read, checkpoints, conversation, counters and the FIFO drain.
      **(QC-003)**
- [x] T12.5 (RED) `TestWorkerRunnerRecoveryUsesAlignedCheckpointAsTimelineWatermark` +
      `TestWorkerRunnerBootstrapFailureKeepsDiaryFallbackButPropagatesStaleEpoch`
      `internal/worker/runner/runner_test.go`: a fallback to an older aligned checkpoint must not fail
      the run, an unfinished record never enters the timeline, a legacy bootstrap error keeps the
      diary fallback, and a stale-epoch bootstrap is still fatal. **(QC-001)**
- [x] T12.6 (GREEN) `internal/worker/runner/worker_runner.go`: watermark =
      `recRes.Record.Seq`; `timelineCheckpointsFromRecords(records, watermark)` filters
      non-`COMPLETE`/invalid-`FinalSHA`/`Seq > watermark`; the bootstrap result is a `switch` that
      only propagates `ErrStaleEpoch` and rejects only `restoredCheckpointSeq > bootstrap.RestoredCheckpointSeq`.
      **(QC-001)**
- [x] T12.7 (RED) `TestWorkerRunnerBootstrapDeliversUnmirroredPendingInterjectionOnce`
      `internal/worker/runner/runner_test.go`: a drained-but-unmirrored FIFO entry reaches the prompt
      exactly once and a mirrored entry is never duplicated. **(QC-002)**
- [x] T12.8 (GREEN) `internal/worker/runner/worker_runner.go`: `mergePendingInterjections` appends the
      drained interjections that have no mirrored `human_message`, deduplicating consume-once by
      trimmed text. **(QC-002)**
- [x] T12.9 (RED) `TestRunActor_WakeFailedNodeRecoversNonDestructively` and siblings in the new
      `internal/actor/run/real_node_wakeup_test.go` (real `NodeActor`, no fake reset controller):
      recovery keeps the QC ledger, a rejected node RPC leaves the Run untouched, `ManualPaused` is
      authoritative, `ClearConversation` is rejected. **(QC-004)**
- [x] T12.10 (GREEN) `internal/actor/run/run_actor.go`/`types.go`: `WakeFailedNode` rejects
      `ClearConversation` and `ManualPaused`, calls `NodeController.EnqueueInterjection` first, and
      applies `RUNNING`/`ErrorMessage`/epoch only after the node accepts. **(QC-004)**
- [x] T12.11 (RED) `TestWorkerRunnerScrubsAutoPauseDiaryBeforeCheckpoint` +
      `TestDaemonSecretRedactorReachesRunnerCheckpointWriter`: a planted token in the pause question
      is absent from the persisted checkpoint and from the reported outcome. **(QC-006)**
- [x] T12.12 (GREEN) `internal/worker/runner/worker_runner.go`: `WithSecretRedactor` /
      `SecretRedactorFromContext` and `scrubDiaryInput` applied inside the `saveCheckpoint` closure;
      `internal/worker/daemon/daemon.go` delegates its redactor wiring to the runner helpers.
      **(QC-006)**
- [x] T12.13 (RED) `TestWorkerRunnerReworkAttemptUsesCurrentUnrepliedCount` +
      `TestWorkerRunnerQCPromptIncludesBoardMessagesPostedAfterBootstrap`: a settled reply must not be
      demanded twice after a rework, and a message posted mid-epoch must appear in that epoch's QC
      prompt. **(QC-007)**
- [x] T12.14 (GREEN) `internal/worker/runner/worker_runner.go`: `refreshBoard()` at every phase
      boundary (top of `workQCLoop`, before `qcRound++`, before the negotiation loop) feeding
      `InitialUnrepliedHumanCount`, `BoardConversation` and `Conversation`. **(QC-007)**
- [x] T12.15 (RED) `TestNodeActor_CrossCrashTimelineReplayDeliversEveryMessageOnce`
      `internal/actor/node/node_test.go`: epoch 1 reply + checkpoint + decision → epoch 2 message
      drained but unreplied → `OnWorkerDead` → epoch 3 replay with strictly monotonic `TimelineSeq`
      and exactly one delivery of every message. **(QC-008)**
- [x] T12.16 (RED) `TestWorkerRunnerQCExhaustionRecoveryRestoresLedgerAndFreshQuota`
      `internal/worker/runner/runner_test.go`: `max_qc_rounds: 1` exhausts → `FAILED`; human board
      message + `AdvanceEpoch(2)`; epoch 2 restores `QC-001`, runs a fresh QC round, sees the human
      instruction, resolves and passes. **(QC-008)**
- [x] T12.17 (GREEN) `internal/worker/runner/worker_runner.go`: the QC ledger snapshot is restored on
      **every** epoch instead of only inside the checkpoint-recovery branch, so a node that failed
      before writing its first complete checkpoint still replays its open blockers. **(QC-008)**
- [x] T12.18 (RED) `TestRunActor_BoardMessageNotificationWakesOnlyTargetFailedNode`
      `internal/actor/run/real_node_wakeup_test.go`: two `FAILED` siblings, one board message posted
      on the real `NodeActor` only, the run returns to `RUNNING`, the notified node takes a fresh
      epoch with its ledger intact, and the sibling stays `FAILED` — no explicit `WakeFailedNode` call
      and no Run-side enqueue/reset. **(QC-008)**
- [x] T12.19 (REFACTOR) Contracts reconciled with the shipped behaviour:
      `contracts/run-node-wakeup.md` §2 (non-destructive recovery, manual-pause rejection,
      post-acceptance Run transition), `contracts/node-conversation-rpc.md` §2/§3/§3.1 (terminal
      rejection independent of pause, zero-epoch fence, `EnqueueInterjection` matrix),
      `contracts/runner-timeline-replay.md` §1/§2/§3/§6 (aligned watermark, pending-interjection
      merge, per-epoch ledger restore, phase-boundary board refresh, pre-persistence redaction).

## Phase 13 — QC round-2 repairs (each task ran RED before GREEN)

- [x] T13.1 (RED) `TestWorkerRunnerBootstrapNeverLetsLookalikeTextConsumeAPendingMessage` +
      `TestWorkerRunnerBootstrapRendersEachMirroredRecordOnce` +
      `TestLocalNodeControlPlaneTagsEnqueuedMirror` `internal/worker/runner/runner_test.go`, and
      `TestNodeActor_BoardMessageMirrorCarriesTheInterjectionIdentity` +
      `TestNodeActor_DecisionAnswerIsQueuedWithItsTimelineIdentity` `internal/actor/node/node_test.go`:
      a legacy FIFO item whose text equals an unrelated historical message is still delivered, and a
      mirrored chat message plus a mirrored card answer render exactly once each. **(QC-002, QC-009)**
- [x] T13.2 (GREEN) `internal/actor/node/actor.go` +
      `internal/worker/runner/types.go`: interjection identity tagging
      (`conversationIdentityTag`, `conversationEntryID`, `conversationEntryIdentity`,
      `decisionInterjectionID`), `appendConversationEntryWithIdentityLocked`, the `SubmitDecision`
      decision interjection keyed on the card id, and
      `mergePendingInterjections` rewritten to identity-only consume-once matching with **no** text
      comparison. **(QC-002, QC-009)**
- [x] T13.3 (RED) `TestNodeActor_BootstrapSessionContextRejectsZeroEpochOnUnstartedNode` +
      `TestLocalNodeControlPlaneBootstrapRejectsUnspecifiedEpoch`: an explicit `0` epoch never drains
      the queue on either control plane. **(QC-003)**
- [x] T13.4 (GREEN) `internal/actor/node/actor.go`: `req.Epoch == 0 || req.Epoch != state.CurrentEpoch`;
      `internal/worker/runner/types.go`: `epoch == 0 || epoch != c.CurrentEpoch()`. **(QC-003)**
- [x] T13.5 (RED) `TestRunActor_WakeFailedNodeHonoursNodeLevelPause` +
      `TestRunActor_WakeFailedNodeUsesTheSharedNodeEventTransition`
      `internal/actor/run/real_node_wakeup_test.go`: a node paused by the operator is not un-paused by
      the run wake, and a woken node's stale `ErrorMessage` is cleared by the shared transition.
      **(QC-004)**
- [x] T13.6 (GREEN) `internal/actor/run/run_actor.go`: `WakeFailedNode` passes
      `RunPaused: st.ManualPaused`, requires `resp.Epoch > rec.CurrentEpoch` before touching the Run,
      and delegates the Run transition to `OnNodeEvent(...)` instead of hand-rolling it.
      **(QC-004)**
- [x] T13.7 (RED) `TestRunActor_BoardMessageLeavesTheRunUntouchedWhenTheNodeRefusesTheWake`
      `internal/actor/run/real_node_wakeup_test.go`: the serialised run document stays byte-identical
      when the target node refuses to leave its epoch; plus the render-count assertions added to
      `TestNodeActor_CrossCrashTimelineReplayDeliversEveryMessageOnce` (`Answer:` exactly once, no
      synthesized `Human response (`). **(QC-008)**
- [x] T13.8 (GREEN) `internal/worker/runner/worker_runner.go`/`internal/actor/node/actor.go`: the
      identity mechanism above is what makes the epoch-3 replay single-delivery *and*
      single-render; no separate production change was needed beyond T13.2. **(QC-008)**
- [x] T13.9 (RED) `TestLocalNodeControlPlaneInterleavesCheckpointsWithBoardMessages`
      `internal/worker/runner/runner_test.go`: message → checkpoint → message, reload the persisted
      state file, and assert the rendered order via `session.FormatInterleavedTimeline`.
      **(QC-010)**
- [x] T13.10 (GREEN) `internal/worker/runner/types.go`: `LocalNodeControlPlane.BeginCheckpoint`
      override allocating from the shared `allocateTimelineSeqLocked`, the persisted
      `checkpointTimelineSeqs` map, and the `ListCheckpoints`/bootstrap projection.
      **(QC-010)**
- [x] T13.11 (RED) `TestLocalNodeControlPlaneBootstrapRollsBackFailedDrain`: with the state path
      unwritable the bootstrap fails and the live FIFO plus counter are unchanged; after the path is
      restored a retry delivers the legacy FIFO-only item exactly once. **(QC-011)**
- [x] T13.12 (GREEN) `internal/worker/runner/types.go`: the drain is a transaction — snapshot the
      interjections/conversation/counter/`nextTimelineSeq`, persist, and restore the snapshot on any
      persist error before returning it. **(QC-011)**
- [x] T13.13 (GREEN) `internal/worker/runner/qc_negotiation_test.go` and
      `internal/actor/run/run_test.go` restored: `runSeededQCNegotiationScenario` moved into
      `internal/worker/runner/runner_test.go`, and `newRunHarnessWithNodeController` into
      `internal/actor/run/run_actor_test.go`. `run_test.go` is byte-identical to its base commit;
      the `NodeController.EnqueueInterjection` implementation moved to `run_actor_test.go` (T13.16).
      **(QC-012)**
- [x] T13.15 (RED→GREEN) `internal/actor/node/node_test.go`: the `TimelineSeq` round-trip coverage
      from T1.1 re-housed as `TestNodeActor_CheckpointTimelineSeqSurvivesStateRoundTrip` (state JSON
      round-trip, `omitempty` when zero, fresh-actor rehydration), and
      `internal/checkpoint/checkpoint_test.go` reverted to its base-commit content so the package's
      only diff is the allowed `model.go`. RED verified by temporarily tagging the field `json:"-"`.
      **(QC-013)**
- [x] T13.14 (REFACTOR) Contracts and data model reconciled: `contracts/node-conversation-rpc.md`
      §1/§3.2 (identity tagging, consumption rule), `contracts/runner-timeline-replay.md` §1
      (identity-only merge), `contracts/run-node-wakeup.md` §2 (run-paused derivation, epoch-progress
      guard, shared `OnNodeEvent` transition, byte-identical rejection), `data-model.md` §3.1
      (standalone allocator/parity), `research.md` §3.2 (round-2 RED evidence).
- [x] T13.16 (RED→GREEN) `internal/actor/run/run_test.go` (outside the spec §5 lock) restored to its
      exact base-commit content, removing the `enqueueCalls` field and the
      `fakeNodeController.EnqueueInterjection` method; the method — a method on a type declared in
      another file of the same package — is declared in the allowlisted
      `internal/actor/run/run_actor_test.go` together with the `fakeEnqueueLog` side table (keyed by
      the fake pointer plus the fake's own `runID::addr` key, so per-fake/per-node isolation is
      preserved) and the `fakeEnqueuedInterjections` accessor. The three assertion sites
      (`TestRunActor_WakeFailedNodeRevivesOnlyTargetedNode`,
      `TestRunActor_WakeFailedNodeUsesRealNodeRecoveryPath`,
      `TestRunActor_BoardMessageNotificationWakesOnlyTargetFailedNode`) read the accessor instead of
      the removed field. RED = the package no longer satisfies `run.NodeController`
      (`type fakeNodeRecord has no field or method enqueueCalls`); GREEN = `run_test.go` has zero diff
      and every spec §5 path check passes. **(QC-014)**
- [x] T13.17 (RED→GREEN) `internal/actor/node/actor.go` + `internal/actor/node/node_test.go` +
      `internal/worker/runner/runner_test.go`: `AdvanceForRework` now queues the directive through
      `appendInterjectionLocked` and mirrors it through the identity-tagged appender using the
      returned FIFO record ID, so the drained record is consumed instead of synthesised.
      `TestNodeActor_ReworkInstructionMirrorCarriesTheInterjectionIdentity` asserts the mirror carries
      `#int=<record id>`; `TestWorkerRunnerBootstrapRendersReworkDirectiveOnce` drives a real
      `AdvanceForRework` → `BootstrapSessionContext` → `FormatInterleavedTimeline` replay and asserts
      the directive renders exactly once while `PendingUnrepliedHumanCount` is unchanged (a rework
      directive is not an operator message), plus a lookalike-text companion where an unrelated
      historical `human_message` must not consume the queued record. RED = removing the tag yields
      `expected 1 rendering of the rework directive, got 2`. **(QC-015)**
- [x] T13.18 (RED→GREEN) `internal/worker/runner/types.go` + `internal/worker/runner/runner_test.go`:
      `controlPlaneStateSnapshot` / `snapshotLocked` / `restoreLocked` / `commitLocked` make every
      `LocalNodeControlPlane` mutation transactional — `EnqueueInterjection`, `PostHumanBoardMessage`,
      `PostBoardMessage`, `SaveQCLedgerSnapshot`, `RegisterWorkBranch` and
      `BootstrapSessionContext` apply the mutation, persist, and restore the pre-mutation snapshot on
      any error, so a failed write is behaviourally a no-op and a retry is safe.
      `TestLocalNodeControlPlaneRollsBackFailedBoardWrites` injects a real filesystem failure
      (`os.RemoveAll(dir)` + regular-file blocker) and asserts a failed enqueue leaves the FIFO,
      timeline and counter byte-identical, that the retry publishes exactly once and that a reload from
      the state file agrees, and that a failed agent reply keeps the reply gate armed with no board
      entry. RED = the failed enqueue left `conv-1#int=queued-1` with count 1 and the retry duplicated
      it; the failed reply published an `agent_reply` entry. **(QC-016)**
- [x] T13.19 (RED→GREEN) `internal/worker/runner/types.go` + `internal/worker/runner/runner_test.go`:
      `LocalNodeControlPlane.AdvanceEpoch` is now an override that takes `c.mu` before delegating to
      the embedded store (lock order `c.mu` → store mutex), and `BootstrapSessionContext` reads the
      epoch once under `c.mu` and re-validates it immediately before the drain, so epoch advancement
      and the bootstrap drain are one ownership critical section as in the Dapr actor turn.
      `TestLocalNodeControlPlaneSerializesBootstrapWithEpochAdvance` covers the deterministic stale
      case and a `-race`-friendly interleaving (bootstrap started first, advance from another
      goroutine, 40 000 pre-seeded timeline entries to widen the window) asserting the stale caller is
      rejected with `checkpoint.ErrStaleEpoch`, that the successful bootstrap reports the pre-advance
      epoch, that the queue is only ever drained once and that the new epoch delivers the item.
      RED probe (fence read replaced by a per-call read plus a 5 ms sleep before the drain) printed
      `RED-PROBE: authoritative epoch moved mid-bootstrap 2 vs 1` in 8/8 rounds. **(QC-017)**
- [x] T13.20 (RED→GREEN) `internal/actor/run/run_actor.go` + `internal/actor/run/real_node_wakeup_test.go`:
      `WakeFailedNode` captures the run's mirrored epoch/status for the target node before the RPC and
      publishes its synthetic `QUEUED_SLOT` (and reconciles) only when `nodeMirrorMovedSince` reports
      that no authoritative notification superseded it; the response reports the freshly loaded node
      and run status. `newRealNodeRigWithNotifier` / `deferredRunNotifier` let
      `TestRunActor_WakeFailedNodeKeepsTheDispatchedNodeStatus` drive a real `NodeActor` whose
      notifier is the `RunActor`, where the enqueue dispatches synchronously and delivers `RUNNING`
      before returning: the test asserts the authoritative event was delivered (premise), that the
      mirror is `RUNNING` and never `QUEUED_SLOT`, that the sibling stays `FAILED`, and that the wake
      response reports `RUNNING`. RED = forcing `nodeMirrorMovedSince` to `false` regressed both the
      mirror and `wake.NodeStatus` to `QUEUED_SLOT`. **(QC-018)**
- [x] T13.21 (REFACTOR) Contracts and data model reconciled for round 5:
      `contracts/runner-timeline-replay.md` §1b (every FIFO-then-mirror writer, `AdvanceForRework`
      included, must tag its mirror with the FIFO record ID), `contracts/node-conversation-rpc.md` §5
      (transactional standalone writes and the shared ownership lock),
      `contracts/run-node-wakeup.md` §2.3 (fallback-publication guard),
      `data-model.md` §3.1 (write transaction / ownership lock note) and `research.md` §3.3
      (round-5 RED evidence and the four generalised invariants).
