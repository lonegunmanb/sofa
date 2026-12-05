# Feature Specification: MergeActor Async Outbox and Fast Intake

**Feature Branch**: `107-merge-actor-async-outbox-and-fast-enqueue`
**Status**: Implemented (Stage 7, slice 107)
**Input**: `docs/stage7/107-merge-actor-async-outbox-and-fast-enqueue.md` and `docs/stage7/actor-async-messaging-and-lock-free-reads-design.md` §1.2 (H1/H3), §2.1–§2.5, §3 row 107.

## 1. Problem

`MergeActor` today performs three categories of work inside its own Dapr turn lock:

1. **Synchronous cross-actor delivery.** `flushPendingAcks` / `ReportCandidateResult` call
   `RunActor.OnMergeCandidateResult` inline. Because the caller's Go method has not returned yet,
   `daprd` still owns the `MergeActor` turn lock, so `RunActor` calling back into `MergeActor`
   (e.g. `GetState`) deadlocks for the full 30 s `DefaultStepRPCTimeout` (issue #16, H0/H1).
2. **Synchronous dispatch.** `EnqueueCandidate`, `ReportCandidateResult`, `CancelByRun` and
   `OnWorkerDead` all call `tryDispatchNext` inline, which serially invokes `ConfigActor`,
   `ProcessRegistryActor` and the `WorkerDaemon` inside the inbound turn. A slow slot manager
   blocks `RunActor` callers for as long as allocation takes (H3).
3. **Upward registration RPC.** `tryDispatchNext` calls `RunActor.RegisterManagedBranch` from the
   lower tier, forming a bidirectional call cycle with downward `PauseNode`/`ResetForRerun`
   traffic (H3).

## 2. User Scenarios

### 2.1 Async outbox head delivery (primary)
A merge candidate finishes on a worker. `MergeActor.ReportCandidateResult` persists the ticket
and the durable `PendingAcks` notification, then returns within a few milliseconds. The head
notification is handed to `RelayPublisher.PublishOutbox`; `RelayBus` invokes
`RunActor.OnMergeCandidateResult` outside the merge turn, and a `RunActor` handler that calls
back into `MergeActor.GetState` succeeds immediately instead of deadlocking. The relay settles
the sender by invoking `MergeActor.AckOutbox`, which removes exactly the acknowledged
`MessageID` and relays the next head — no synchronous loop, no reverse RPC.

### 2.2 Fast intake on every dispatch entry
Every inbound path that can potentially start the next ticket
(`EnqueueCandidate`, `ReportCandidateResult`, `OnWorkerDead`, `CancelByRun`) persists state,
registers the retry reminder and publishes a `TryDispatch` wake, then returns immediately even
when slot allocation takes hundreds of milliseconds. The actual dispatch happens in the wake
turn.

### 2.3 Epoch-fenced SHA refresh
When several successes queue up on the same `MergeEpoch`, the republished head notification is
stamped with the newest authoritative target tip so `RunActor` never uses a stale tip for the
same generation. When the merge node is reset to a new `MergeEpoch`, late notifications from the
old epoch keep their own tip and are never contaminated with the new epoch's SHA.

### 2.4 No reverse registration
In async mode the merge branch is pre-registered by `RunActor` (`BranchPreRegistered: true`).
`MergeActor` rejects an unprepared enqueue with a validation error and never calls
`RunActor.RegisterManagedBranch` from `tryDispatchNext`.

### 2.5 Legacy compatibility
Pure in-memory test rigs constructed without `ClientProvider` and without `RelayPublisher` keep
the historical synchronous dispatch/ack behaviour byte-for-byte.

## 3. Functional Requirements

- **FR-001**: `Options` MUST accept an optional `RelayPublisher relay.Publisher`; when set, the
  actor operates in async mode.
- **FR-002**: `isAsyncMode()` MUST be true iff `relayPublisher != nil || clientProvider != nil`.
- **FR-003**: In async mode `EnqueueCandidate` MUST reject `!req.BranchPreRegistered` with a
  wrapped `ErrInvalidTarget` error and MUST NOT enqueue.
- **FR-004**: In async mode all four intake paths MUST persist state and return without invoking
  `tryDispatchNext`; they MUST call `wakeTryDispatchAsync` when more work may be dispatchable.
- **FR-005**: Async outbox delivery MUST publish only the head `PendingAcks[0]` as a
  `protocol.OutboxEnvelope` with `Boundary` = `MERGE_TO_RUN`, target `RunActor`
  `OnMergeCandidateResult`, and a deterministic `MessageID` derived from the ticket.
- **FR-006**: `MergeActor.AckOutbox` MUST look up the frozen outbox transition table and, when
  clearing, remove exactly the entry whose deterministic `MessageID` matches; it MUST relay the
  new head when the queue is non-empty and unregister `DefaultAckRetryReminderName` when empty.
- **FR-007**: `Result.LatestTargetSHA` refresh MUST require `MergeStatusSucceeded`, a non-blank
  authoritative SHA, and `notice.MergeEpoch == latestTargetEpoch`, in both async and legacy
  paths.
- **FR-008**: `MergeActor.TryDispatch` MUST invoke `tryDispatchNext` and report
  `Dispatched: true`.
- **FR-009**: In async mode `tryDispatchNext` MUST NOT call `RunActor.RegisterManagedBranch`.
- **FR-010**: `ReminderCall(DefaultAckRetryReminderName)` in async mode MUST perform exactly one
  head delivery and return.
- **FR-011**: Legacy mode (`clientProvider == nil && relayPublisher == nil`) MUST preserve the
  existing synchronous behaviour and all existing tests.

## 4. Success Criteria

- **SC-001**: A `RunActor` stub that calls `MergeActor.GetState` inside
  `OnMergeCandidateResult` settles through `relay.NewInMemoryBus` +
  `relay.NewTurnLockedInvoker` in `< 30 ms`, leaving `PendingAcks` empty and the ack reminder
  unregistered.
- **SC-002**: Same-epoch retries carry the newest tip; cross-epoch retries keep their own tip.
- **SC-003**: Enqueue / report / worker-dead / cancel each return in `< 15 ms` while slot
  allocation blocks 300 ms.
- **SC-004**: Unpre-registered async enqueue fails and never reaches the `RunActor` notifier.
- **SC-005**: `go test ./internal/actor/merge/... -count=1` passes with every pre-existing test
  unmodified.
