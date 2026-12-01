# Feature Specification: Watchdog Turn Cancellation

**Feature Branch**: `100-watchdog-turn-cancel`
**Created**: 2026-12-01
**Status**: Draft
**Blueprint**: `docs/stage5/bugfix-harness-observability-and-hang-prevention.md` — 子任务 D
(`bugfix-harness-d-watchdog-turn-cancel`, D.1/D.2/D.3)
**Input**: Even with the stall watchdog enabled, a deadlocked harness plugin keeps the host turn
goroutine blocked forever, so the watchdog's `Abort` + `Resume` self-healing path is unreachable.

## Problem Statement

`RetryExecutor.runSingleTurnWithWatchdog` (`internal/session/watchdog.go`) starts a watchdog
goroutine that, after `StallTimeout` of no activity, calls `sess.Abort(abortCtx)` with a 5s bound and
sets `stalled`. The main goroutine waits on `<-doneCh`, and the turn goroutine waits inside
`sess.RunTurn(ctx, ...)` — which was passed the **parent** `ctx`.

If the plugin does not answer `AbortTurn` and never sends a `TurnResult` (event-loop deadlock, SDK
blocked in `stream.Recv()`), `RunTurn` never returns:

- `doneCh` is never written, so `runSingleTurnWithWatchdog` blocks forever;
- `RunTurnWithRetryAndWatchdog` never reaches its `if stalled { … sess.Resume(ctx) … }` branch;
- `stopWatch` is never closed, so the watchdog goroutine stays alive too.

The observable failure is the production hang (14–17 minutes, no logs, no progress) described in
section 0/D of the blueprint. `Abort` alone is insufficient because it is a *cooperative* request:
a deadlocked plugin cannot honour it, and the host has no way to break the gRPC stream.

## Actors

- **Operator**: runs `sofa server` and needs a stalled node to self-heal (abort → resume →
  continue) or to fail fast, instead of hanging indefinitely.
- **Worker runner / session layer**: calls `RunTurnWithRetryAndWatchdog` and relies on its
  `stalled` result and `ErrStallRecoveryExhausted` semantics.
- **Harness plugin author**: must keep the documented lifecycle (`Abort` → flush tail → return)
  working; the hard cancel is only the last resort.

## User Stories

### US-1 — Stalled turn recovers when the plugin ignores `Abort` (P1)

As an operator, when a harness plugin deadlocks and ignores `Abort`, I want the host to cancel the
single-turn context after a short grace window so `RunTurn` returns and the existing
`stalled` → `Resume` → continuation-prompt recovery runs.

**Acceptance scenarios**

1. **Abort ignored** — Given `StallTimeout: 30ms`, `AbortGracePeriod: 20ms`, a plugin whose first
   `RunTurn` blocks until its context is cancelled and whose `Abort` returns an error, when the
   turn runs, then `RunTurnWithRetryAndWatchdog` returns the second turn's successful summary in well under
   500ms, `Abort` was called exactly once, and `Resume` was called exactly once — recovery happens
   because `LifecycleRetries` still has budget, not unconditionally (see scenario 4).
2. **Abort honoured** — Given a plugin that finishes the blocked `RunTurn` normally when `Abort`
   arrives, when the stall fires, then the call returns before `AbortGracePeriod` elapses and turn 1's
   own result is forwarded with its context still live at return. The stall still costs exactly one
   recovery turn — a `stalled` turn that has lifecycle budget left performs one `Resume` and one
   continuation turn, and this slice adds no extra one.
3. **Parent cancelled** — Given the caller cancels the parent context while `RunTurn` blocks on it,
   when the turn returns, then the error satisfies `errors.Is(err, context.Canceled)`, `Resume` was
   never called, and the call returns promptly. The same holds when the parent is cancelled *during*
   the grace window (the expiry-branch decision re-checks `ctx.Err()`).
4. **No recovery budget** — Given `LifecycleRetries: 0` and a stalled turn, when the watchdog fires,
   then the error satisfies `errors.Is(err, ErrStallRecoveryExhausted)`, `Resume` is never called, and
   `RunTurn` ran exactly once. Recovery is therefore conditional, not guaranteed.

### US-2 — No behavioural drift for healthy or already-recovering sessions (P1)

As a maintainer, I want existing watchdog, retry, `SESSION_NOT_FOUND`, and gate-cleanup behaviour
unchanged for callers that do not set `AbortGracePeriod`.

**Acceptance scenarios**

1. **Caller omits the option** — `AbortGracePeriod <= 0` means a 2s default; every existing caller
   keeps compiling. One deliberate compatibility change: the stalled `Abort` RPC budget drops from the
   previous fixed `5s` to `min(5s, 2s) = 2s`; a caller that needs the old budget sets
   `AbortGracePeriod >= 5s`.
2. **Turn publishes before the cancel decision** — mutual-exclusion ordering guarantees the decision
   sees `turnFinished` and leaves the context alone; turn 1's own summary is forwarded, with no extra
   `Abort`, `Resume`, warning, or error. (Only this ordering is guaranteed — see FR-4.)
3. **Watchdog disabled** — `StallTimeout: 0` starts no goroutine and the turn context is still
   properly released when the turn returns.

### US-3 — Bounded watchdog timing (P1)

As an operator, I need the stall path to stay inside a single documented deadline even when the
plugin's `AbortTurn` RPC itself blocks, so the host can never hang inside its own watchdog.

**Acceptance scenarios**

1. **Ordering** — with `AbortGracePeriod: 300ms`, the per-turn context is still live while `Abort`
   runs, a third into the window, and two thirds into it; the hard cancel lands at least three
   quarters of a window after the first `Abort`.
2. **Shared budget** — with `AbortGracePeriod: 200ms` and an `Abort` that blocks until its own
   context expires, the `Abort` deadline is ≈ `200ms` and total elapsed stays within
   `StallTimeout + 200ms + 150ms`; a grace granted again after `Abort` (the literal blueprint D.2
   reading) would cost ≈ `400ms` and fail. This is the documented deviation in FR-3.
3. **Bounds** — the enforceable post-detection bound is `AbortGracePeriod + ε`; measured from the last
   plugin activity it is `StallTimeout + CheckInterval + AbortGracePeriod + ε`, because the watchdog
   samples `lastActivity` once per `CheckInterval` and can therefore detect up to one interval late.
4. **Caps and default** — `AbortGracePeriod: 10s` gives `Abort` a `5s` deadline; an omitted value
   gives `Abort` a `2s` deadline.
5. **Parent cancelled inside the window** — cancelling the caller context during the grace wait
   returns `context.Canceled` promptly with no `Resume` and no second `Abort`.

## Functional Requirements

- **FR-1**: `WatchdogTurnOptions` MUST expose `AbortGracePeriod time.Duration`; a value `<= 0` MUST
  resolve to a 2s default inside `runSingleTurnWithWatchdog` so all existing callers are unaffected.
- **FR-2**: `runSingleTurnWithWatchdog` MUST derive `turnCtx, cancelTurn := context.WithCancel(ctx)`,
  defer `cancelTurn()`, and pass `turnCtx` to `sess.RunTurn`.
- **FR-3**: On stall, in this order: mark `stalled` and record `stallStart`; call `sess.Abort` with
  a timeout of `min(5s, AbortGracePeriod)`; wait out **only the remainder** of the same window,
  `graceLeft = max(0, AbortGracePeriod - time.Since(stallStart))`, while also watching turn
  completion, `stopWatch`, and parent `ctx.Done()`; then make one ordered decision under `abortMu`:
  cancel `turnCtx` only if `ctx.Err() == nil && !turnFinished`. Grace is a single shared post-stall
  budget, never granted a second time after `Abort` — a deliberate narrowing of blueprint D.2, which
  reads `Abort` *then* a full `AbortGracePeriod` wait (`contracts/watchdog-turn-cancel.md` §2.0
  records the deviation and its rationale). The enforceable bound is therefore `AbortGracePeriod + ε`
  measured from the detecting watchdog tick, and `StallTimeout + CheckInterval + AbortGracePeriod + ε`
  measured from the last plugin activity, because detection itself is sampled every `CheckInterval`
  (unchanged by this slice). A blocking `Abort` cannot extend either bound: it consumes the shared
  window and the hard cancel fires as soon as the remainder reaches zero.
- **FR-4**: The turn goroutine MUST publish completion exactly once — `turnFinished.Store(true)` and
  `close(turnFinishedCh)` in the same `abortMu` critical section — and the hard-cancel decision MUST
  read `turnFinished` under that same mutex. The guarantee is **mutex-ordered publication**: if
  publication acquired `abortMu` before the decision, the decision sees `turnFinished == true` and
  does not cancel. Nothing stronger is claimed — a physical `RunTurn` return that has not yet acquired
  `abortMu` does not automatically win, there is no exact-timer-tie rule, and a hard-cancelled turn is
  **not** guaranteed to publish no summary: `runSingleTurnWithWatchdog` always forwards whatever
  `RunTurn` returned (`summary`, `err`, plus `stalled`). Cancelling only breaks the stream so that
  `RunTurn` returns, which is what makes the outer `if stalled` recovery branch reachable.
- **FR-5**: `Abort` MUST be attempted before the hard cancel (graceful flush opportunity), and the
  watchdog goroutine MUST always terminate; `doneCh` receive / `close(stopWatch)` / `watchWg.Wait()`
  ordering MUST remain deadlock-free.
- **FR-6**: Parent `ctx` cancellation MUST still return `context.Canceled` and MUST NOT call
  `Resume`; cancelling the child `turnCtx` MUST NOT be mistaken for parent cancellation.
- **FR-7**: No new dependencies, no `.proto` changes, no changes to `internal/session/runner.go`,
  CLI/server, harness runtime, worker runner, or the copilot plugin.

## Non-Goals

- Changing `harness.proto` or any plugin's `Abort`/`Stop` implementation (covered by sibling slices
  C and A).
- Session close timeouts (子任务 C) and default production `StallTimeout` wiring (子任务 B).
- New retry policy fields, new event kinds, or any change to `ErrStallRecoveryExhausted` semantics.
- Reworking `GateController` or the dual-barrier `WaitForZeroActiveTools` logic.

## Key Entities

- `WatchdogTurnOptions` — per-turn watchdog configuration (`StallTimeout`, `CheckInterval`,
  `AbortGracePeriod`, `ContinuationPrompt`, `Gates`, `OnEvent`).
- `turnCtx` / `cancelTurn` — single-turn child context; cancellation is the hard escape hatch.
- `turnFinished` / `turnFinishedCh` — turn-completion signal shared by turn and watchdog goroutines.
- `stalled` — whether the recovery branch should run after the turn returns.

See `data-model.md` for the state machine and `contracts/watchdog-turn-cancel.md` for the timing
contract.
