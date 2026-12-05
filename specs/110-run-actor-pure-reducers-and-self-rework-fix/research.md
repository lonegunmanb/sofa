# Research: Slice 110

## R1 — Why `GetMergeState` must disappear

`RunActor.Reconcile` enqueues a merge candidate (`MergeController.EnqueueCandidate`) and, when the
ticket is already `COMPLETED`, immediately asked `MergeActor.GetMergeState` for the authoritative
tip. Both actors are Dapr actors; a RunActor turn holding `a.mu` while invoking MergeActor creates the
classic issue #16 cycle: the MergeActor may already be invoking `RunActor.OnMergeCandidateResult`,
and the second hop blocks until the 30s actor timeout.

`MergeActor` already stamps `CandidateTicket.LatestTargetSHA` / `MergedCommitSHA` and
`MergeCandidateResult.LatestTargetSHA` / `MergedCommitSHA`. The fix is to trust those bytes verbatim
(`nonEmptyString` / `firstNonBlankVerbatim`) and delete every callback. `MergeController.GetMergeState`
stays on the interface (and its Dapr adapter) because tests still need the seam for bomb stubs, and
removing it would touch out-of-scope files.

## R2 — Reachable `target` values in `routeTrapReworkLocked`

`internal/trap/spec/schema.go:decodeReworkTarget` returns `"caller"` when the `target` attribute is
absent, and only accepts `"caller"` or `worker.<name>`. Therefore the `target == ""` arm is the
defensive branch for plans produced before the planner started emitting `target`; the planner always
emits `"caller"` for the reachable form. Both arms share one code block, so the tests exercise the
shared block through the `"caller"` form (documented inline in the test).

## R3 — Guard lifecycle

`fallbackAdvanceGuard` is persisted on the trigger record. `Reconcile` collects it via
`collectFallbackAdvanceActions`: reset each `ResetNodeAddrs`, `AdvanceForRework` the
`TargetNodeAddr` with `ExpectedEpoch`, then `completeFallbackAdvance(sourceEpoch, reportedEpoch)`.
`completeFallbackAdvance` clears the guard only when `SourceEpoch` matches **and**
`reportedEpoch >= ExpectedEpoch`. Hence passing `0` as `sourceEpoch` (the current bug) leaves the guard
armed forever. The reset/target equality is what makes the persisted guard safe under replay.

## R4 — Async wake transport

`relay.Publisher` exposes `PublishOutbox` and `PublishWake`; `protocol.WakeEnvelope` carries
`TargetActorType`, `TargetActorID`, `TargetMethod` and `Reason`. `protocol.DefaultRelayWakeDelay` is
10ms and `DefaultRelayPublishTimeout` is 2s. Embedded/direct mode has no relay topic, so the wake must
degrade to `ReminderScheduler.EnsureReconcileReminder` with the same 10ms due time.

## R5 — Publication rules

Dapr PubSub calls and actor-to-actor invokes are network operations. They must never run inside
`a.mu`: `saveStateLocked` is the only writer and everything else must publish after `Unlock`.
`OperatorIndex.UpsertRun` updates the global `OperatorActor` singleton; calling it for every child
node transition serializes all Runs, so child-progress publication uses `sofa.run.events` only.

`protocol.NewStepContext(context.WithoutCancel(ctx), timeout)` keeps the publish alive after the
caller's turn context is cancelled while still bounding it.

## R6 — Test harness shape

`run_test.go` builds a legacy `RunActor` (no `RelayPublisher`, no `ClientProvider`). Async tests
therefore build a second `RunActor` over the same `memoryStateManager`, blob store and fakes, then
swap `h.runActor`/`h.runClient` — the same technique `rebuildColdRunActor`/`useDaprRelayMode` already
use. The new helper lives in `run_actor_test.go` because `run_test.go` is out of scope.

`fakeMergeController.GetMergeState` already counts calls; the bomb variant embeds the fake's
interface and `t.Fatal`s, which keeps the compile-time interface complete while proving no call.

## R7 — Idempotency keys

- Node events: `(LastAckedEventEpoch, LastAckedEventStatus)` already deduplicates exact repeats.
- Trap answers need a per-card key because the notification carries `TrapAnswer` (so the
  exact-event dedupe is skipped by design): `nodeStateRecord.LastAckedTrapCardID`.
- Fallback guards are keyed by `(FallbackName, SourceEpoch, TargetNodeAddr, ExpectedEpoch)`.

## R8 — Poison pill

`RelayBus` classifies handler responses. A Go `error` becomes a retryable/poison delivery, so a
deterministic `ErrInvalidInput`/`ErrInvalidDecision` trap answer would loop forever. Returning
`{Accepted: false, ErrorCode: ErrCodeInvalidInput}` with `nil` error acknowledges the envelope while
keeping the card pending. Legacy tests assert the Go error, so this conversion is async-only.

## R9 — `AfterChainResolved` is not a terminality signal (deviation D6)

The blueprint's monotonicity helper closes with `return rec.AfterChainResolved`. That cannot be
implemented verbatim without breaking legacy behaviour: `applyAfterChain` sets
`rec.AfterChainResolved = true` at **materialization** time — the empty-chain branch latches it while
the node is still `QUEUED_SLOT`, and the non-empty branch latches it while every after step is still
`PENDING`. Treating it as "the host is finished" makes `isSupersededSameEpochProgressEvent` return
true for any live host, so a legitimate `QUEUED_SLOT -> RUNNING` transition is dropped. Observed
failure: `TestRunActor_DynamicWorkerQueuedSlotSiblingsHoldSlotsAcrossReconciles` expected `RUNNING`
but persisted `QUEUED_SLOT`.

Decision: keep the explicit parked/terminal status set (`SUCCEEDED`, `FAILED`,
`FALLBACK_TRIGGERED`, `WAITING_HUMAN`, `PAUSED`) — which is what P0-3 actually protects — and return
`false` otherwise, with an inline comment pointing at the materialization semantics. A node parked by
an after-chain trap is `WAITING_HUMAN` at the node level once the host reports the park, so it is
still covered; the after-step park alone leaves `rec.Status == RUNNING`, so the test parks the node
record explicitly before delivering the late `RUNNING`.
