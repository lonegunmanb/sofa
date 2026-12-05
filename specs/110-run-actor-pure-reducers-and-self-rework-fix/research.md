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

Decision (final, after QC-003 in round 1): keep the explicit parked/terminal status set
(`SUCCEEDED`, `FAILED`, `FALLBACK_TRIGGERED`, `WAITING_HUMAN`, `PAUSED`) — which is what P0-3 actually
protects — and additionally protect a **live host that already finished its own work**, using
`rec.Status == RUNNING && rec.AfterChainArmed`, i.e. the helper closes with
`return rec.Status == node.StatusRunning && rec.AfterChainArmed`.

`AfterChainArmed` is the correct discriminator where `AfterChainResolved` is not: only
`resolveAfterChainLocked`/`seedExpandedInstanceChainLocked` set it, and only after a `SUCCEEDED` host
with a non-empty `after` chain. So it means exactly "the host's own work is done and it is draining
its chain" — which is the state `OnNodeEvent` keeps `RUNNING` instead of letting the node settle. It
is cleared together with `AfterChainResolved` on every rework/cascade path, so a reworked host is
dispatchable again (its `AfterChainArmed` is false and its first `RUNNING` applies). A pre-seeded
`QUEUED_SLOT` host is likewise unaffected.

History: the first implementation of this slice ended with a bare `return false`. QC-003 (round 1)
correctly showed that this loses the protection above — a delayed same-epoch `QUEUED_SLOT` rolled an
armed host back from `RUNNING`, and a delayed same-epoch `RUNNING` was accepted as fresh progress.
`TestRunActor_ArmedAfterChainHostRejectsLateSameEpochProgress` now pins all three cases (late
`QUEUED_SLOT`, late `RUNNING`, and a pre-seeded host's legitimate first dispatch), and
`TestRunActor_DynamicWorkerQueuedSlotSiblingsHoldSlotsAcrossReconciles` still pins why
`AfterChainResolved` cannot be used.

## R10 — Projection invalidation must key on the payload, not on status

The publication contract says the lock-free run frame is emitted when the *exposed projection*
changes. Gating it on `status`/`error_message` alone leaves two genuine stale-cache paths:

1. A multi-source merge: one source completes, so its candidate track moves to `merged` and
   `LatestTargetSHA` advances, while the merge node stays `RUNNING` because siblings are still
   pending. `statusChanged == false`, `mergeChanged == false`, `advanceAction == nil` → no frame.
2. An `after` step settles while its host stays `RUNNING` (`nodeEventChanged` was derived only from
   the node's previous status/error) → no frame.

Fix: `nodeProjectionFingerprint(st, rec)` renders every field the API exposes — the caller's own
`CommitSHA`/`WorkBranch`/`DynamicKeys`, every derived instance child row, `LatestTargetSHA`,
`TargetBranch`, `Result`, artifact ids/SHAs, sorted `TrapReworkCounts`, sorted `MergeCandidates`
(`SourceEpoch`/`State`/`ReworkBaseSHA`), sorted `EnqueuedSources`, and every `AfterStep`'s
index/status/outcome/error/`TrapCardID` — and both reducers compare the fingerprint before/after the
mutation.

Round 2 (QC-002) extended this from a record-only render to a state-aware one: `NodeRunSummary` also
exposes `CommitSHA`, `WorkBranch`, `WorkBranches` and `Slices`, so a commit-tip-only progress event or a
rolling `serialized_worker` slice-state move was still invisible. `WorkBranches`/`Slices` are derived
from the instance records under `DynamicKeys`, so hashing those child rows covers them without
duplicating the derivation logic. The frame is still published outside `a.mu` and still never calls `OperatorIndex.UpsertRun`
(payload-only progress must not change the operator's view of the run).

## R11 — Recovery wake paths need independent deadlines

`RecoverActiveRuns` used to create one `wakeCtx` per run and hand it to `PublishWake` and then to
`EnsureReconcileReminder`. Since `PublishWake` is called first and both share the same five-second
budget, a slow or timing-out publish left the fallback with an expired context — exactly when the
fallback matters — while the run was still reported as recovered. Each path now gets its own
`protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)`, and the
liveness of each is asserted *in flight* (a step context is released by its own deferred `cancel` the
moment the call returns, and `NewStepContext` drops the parent deadline, so inspecting `ctx.Err()`
after the call would report `context.Canceled` for a perfectly healthy context).

## R12 — Which legacy path a test can actually reach

`SubmitTrapDecision` resolves only **Run-owned** cards: it scans `st.TrapDecisions`, and that mirror is
appended in exactly two places — `newMergeTrapDecisionCard` (hosts with no NodeActor) and the PR-closed
gate in `after_chain_poll.go`. Worker-host `trap "human"` cards live on the NodeActor, so they are
answered through `OnNodeEvent`'s `TrapAnswer` field, which has its own legacy inline loop.

Two consequences for the QC-004 coverage:

1. `answerTrap` (the harness helper) drives `OnNodeEvent`, so a test written with it never enters
   `applyTrapAnswerActions` — the first version of the legacy regression test proved nothing there.
2. The only Run-owned gate that can carry a **non-empty** serialized suffix is a PR-closed gate on the
   first slice of a rolling chain, because `serializedSliceSuffix` returns nothing for a merge host.

The regression test therefore parks a `trap "github_pr"` step on slice one of a three-slice
`serialized_worker` chain and answers it with `continue_rework` through `SubmitTrapDecision`.

## R13 — Why the harness is never in legacy mode

`newRunHarness` always installs `ClientProvider: func() daprclient.Client { return nil }`, so
`isAsyncMode()` is true for every existing harness test (the blueprint defines async mode as
`RelayPublisher != nil || ClientProvider != nil`). `run_actor_test.go` therefore adds
`useLegacyMode`, which rebuilds the actor from the same fakes with both fields nil; every
`NodeController`/`MergeController`/`ReminderScheduler` dependency is already injected explicitly, so no
default Dapr adapter is constructed.

## R14 — A skipped poll-reminder unregister cleans itself up

QC-007 removed the inline `UnregisterStepReminder` from the async abort tail. Nothing leaks:
`prepareTrapPollReminder` unregisters a reminder whose bound after-step no longer exists when it next
fires, so an abort that leaves a stale registration is cleaned on the first (harmless) fire, and the
woken `Reconcile` sweeps `TrapPollReminders` immediately anyway.
