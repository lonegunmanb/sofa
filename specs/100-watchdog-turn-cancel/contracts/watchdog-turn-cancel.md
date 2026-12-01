# Contract: Watchdog Turn Cancellation

**Feature**: `100-watchdog-turn-cancel`
**Package**: `github.com/lonegunmanb/sofa/internal/session`
**Files**: `internal/session/watchdog.go` (implementation), `internal/session/watchdog_cancel_test.go` (verification)

## 1. API contract (frozen)

```go
type WatchdogTurnOptions struct {
	Gates              *GateController
	StallTimeout       time.Duration
	CheckInterval      time.Duration
	AbortGracePeriod   time.Duration // NEW; <= 0 ⇒ 2s
	ContinuationPrompt string
	OnEvent            func(runtime.Event)
}
```

Compatibility: adding a field is source-compatible for existing keyed-literal callers
(`internal/session/runner.go:454`). Omitted/zero value MUST behave as the 2s default.

**Behavioural compatibility note (intentional):** before this slice the `AbortTurn` RPC was given a
fixed `5s` budget (`internal/session/watchdog.go` pre-change `context.WithTimeout(ctx, 5*time.Second)`
at the stall branch). With the `2s` default grace, `Abort` now gets `2s`; callers that need the old
`5s` must set `AbortGracePeriod >= 5s`. The slice's owner (`internal/session/runner.go`) does not set
it, so the effective default in production becomes `2s`.

## 2. Timing & ordering contract

Given `stallGrace = AbortGracePeriod` (resolved: `2s` if `<= 0`), `abortTimeout = min(5s, stallGrace)`,
and `stallStart = time.Now()` captured by the watchdog tick that detects the stall.

### 2.0 Relationship to blueprint D.2 (explicit deviation)

Blueprint D.2 (`docs/stage5/bugfix-harness-observability-and-hang-prevention.md:154-173`) orders the
stall branch as: set `stalled`; `Abort` with a bounded timeout; **wait `AbortGracePeriod`**; then
`cancelTurn()` if `turnFinished` is still false. Read literally, that is a grace window granted
*after* `Abort` returns, and the blueprint makes no claim about a shared budget.

This slice deliberately implements a **single shared post-stall budget** instead of a post-`Abort`
grace. The deviation is recorded here rather than attributed to the blueprint, and it is justified by:

- **Hang prevention (the P0 goal of the parent bugfix).** A post-`Abort` grace makes the stall path
  `abortTimeout + stallGrace` when `AbortTurn` itself blocks — i.e. up to `2 × stallGrace`, and up to
  `5s + stallGrace` for a large configured grace. That reintroduces a multi-second window in which the
  host cannot bound its own watchdog, which is precisely the class of defect this slice removes. The
  measured defect was `421.8ms` against a `370ms` bound for `stallGrace = 200ms`
  (`TestWatchdog_GraceBudgetIsSharedWithAbort`, RED before the change).
- **No loss of the graceful path.** `Abort` is still attempted first and still gets up to
  `min(5s, stallGrace)`; a healthy plugin that flushes quickly leaves most of the window unused and
  keeps its result (`TestWatchdog_GracefulAbortReturnsBeforeCompletionCancel`).
- **Bounded worst case.** When `Abort` consumes the whole window, `graceLeft` clamps to `0` and the
  hard cancel fires immediately, so the worst case equals the best case bound.

The deviation therefore narrows the blueprint's timing behaviour; it does not change the ordering
(`Abort` always precedes `cancelTurn`) or the recovery path.

### 2.1 Ordering

**The grace window is a single shared post-stall budget**: the time consumed by `Abort` is charged to
it, and the grace wait only covers the remainder. Grace is *not* granted again after `Abort` returns
(deviation from blueprint D.2, see §2.0).

1. **Before stall**: `sess.RunTurn(turnCtx, …)` runs with a child of the caller's context. Every
   `wrappedEvent` refreshes `lastActivity` (unchanged).
2. **Stall detection** (unchanged trigger): the watchdog samples `lastActivity` once per
   `CheckInterval` and fires when `time.Since(lastActivity) >= StallTimeout` and `!turnFinished`.
   `CheckInterval` derivation is untouched (default `StallTimeout/4`, clamped to `[5ms, 100ms]`).
3. **Ordering (mandatory)**:
   a. `stalled.Store(true)` and `stallStart = now`, inside the critical section that observes
   `!turnFinished`;
   b. `sess.Abort(abortCtx)` where `abortCtx` is bounded by `abortTimeout`; `cancelAbort()` after.
   `Abort` is always attempted before any hard cancel, so a healthy plugin gets the chance to flush
   its tail;
   c. wait out **only the remainder** of the shared window:
   `graceLeft = max(0, stallGrace - time.Since(stallStart))`, waking early on turn completion,
   `stopWatch`, or parent `ctx.Done()`;
   d. make **one** ordered decision while holding `abortMu`:
   `shouldCancel := ctx.Err() == nil && !turnFinished`; if `shouldCancel`, `cancelTurn()`;
   otherwise leave the context alone.

### 2.2 Completion boundary (exactly what is guaranteed)

The only serialized guarantee is **mutex-ordered publication**:

- The turn goroutine publishes completion (`turnFinished.Store(true)` **and**
  `close(turnFinishedCh)`) inside one `abortMu` critical section.
- The hard-cancel decision reads `turnFinished` inside another `abortMu` critical section.
- Therefore, if publication **acquired `abortMu` before** the decision, the decision observes
  `turnFinished == true` and does not call `cancelTurn()`.
- Conversely, if the decision acquires `abortMu` first, it cancels, and the publication happens
  afterwards.

What is **not** guaranteed, and is deliberately not claimed:

- A physical return from `RunTurn` that has not yet acquired `abortMu` does **not** automatically win;
  the cancel may win the lock and the turn's result is then forwarded with an already-cancelled
  context.
- There is no notion of an "exact timer tie" winning. The result is decided by lock acquisition order.
- A hard-cancelled turn is **not** guaranteed to publish no summary: `runSingleTurnWithWatchdog`
  always forwards whatever `RunTurn` returned (`res.summary`, `res.err`, plus `stalled`). If a plugin
  returns a summary together with a `context.Canceled` error, that summary is forwarded.
- A cancel that was issued after publication is not observable: `cancelTurn` is also deferred on
  function return, so the child context is always cancelled by the time
  `runSingleTurnWithWatchdog` returns. Tests therefore assert the observable half (a turn that returns
  and publishes before the decision keeps its own result and sees a live context), and the ordering
  itself is asserted structurally plus under `-race`.

### 2.3 Bounds

Let `ε` be goroutine/timer scheduling overhead (single-digit milliseconds in practice, bounded by the
test's 5s fail-fast guard).

| Reference point | Bound | Note |
|---|---|---|
| The watchdog tick that detects the stall | `stallGrace + ε` | the shared budget starts at `stallStart` |
| **Last plugin activity** (`lastActivity`) | `StallTimeout + CheckInterval + stallGrace + ε` | detection is **sampled**: the tick can be up to one `CheckInterval` late |

`sess.Abort` never receives a context with more than `5s` and never more than the grace period, and any
time it consumes comes out of the same window. A blocking `Abort` therefore cannot extend the
post-detection bound: it eats the budget, `graceLeft` clamps to `0`, and the hard cancel fires
immediately. (A plugin stub that ignores its own context is out of contract, exactly as before this
change.) The pre-detection delay (`StallTimeout` plus up to one `CheckInterval` of sampling) is
unchanged by this slice — see `TestRetryExecutor_And_StallWatchdog`, which keeps passing.

### 2.4 Parent cancellation

The watchdog exits the grace wait on `ctx.Done()`, and the expiry-branch
decision re-checks `ctx.Err() == nil` before cancelling as defence in depth. `RunTurn(turnCtx, …)`
observes the parent cancellation through context propagation. `RunTurnWithRetryAndWatchdog`
returns `context.Canceled` and MUST NOT call `Resume`. Covered by
`TestWatchdog_ParentCancelInsideGraceWindow` (cancel *during* the grace window) and
`TestWatchdog_ParentContextCancelDoesNotResume` (cancel before any stall).

### 2.5 Termination

`runSingleTurnWithWatchdog` returns exactly when `RunTurn` returns; the watchdog
   goroutine always terminates before `runSingleTurnWithWatchdog` returns (`close(stopWatch)` +
`watchWg.Wait()`). `cancelTurn` is deferred so the child context is always released, including on the
`stopWatch`/disabled-watchdog path (`TestWatchdog_DisabledWatchdogReleasesTurnContext`).

### 2.6 Recovery accounting

`stalled` only records that the watchdog fired. The outer loop then spends
one unit of the `LifecycleRetries` budget: with budget remaining it performs `WaitForZeroActiveTools`
→ one `Resume` → one continuation turn; with no budget left it returns `ErrStallRecoveryExhausted`
**without** resuming. A stall is therefore *not* an unconditional recovery — it is exactly one
recovery attempt per unit of budget (`TestWatchdog_StallRecoveryRequiresLifecycleBudget`).

## 3. Observable behaviour (D.3 acceptance scenarios)

### S1 — `Abort` ignored (hard cancel required)

Config: `StallTimeout: 30ms`, `AbortGracePeriod: 20ms`, `LifecycleRetries: 1`;
turn 1 blocks on `<-turnCtx.Done()`; `Abort` returns an error; `Resume` succeeds; turn 2 succeeds.

- `RunTurnWithRetryAndWatchdog` returns turn 2's summary with `err == nil`.
- Elapsed time `< 500ms` (expected ≈ 50–60ms).
- `Abort` called exactly once; `Resume` called exactly once; turn 2 received the **continuation**
  prompt (`contains "stalled"`).
- A regression fails the test's own 5s guard instead of hanging CI.

### S2 — `Abort` honoured (graceful preferred)

Config: `StallTimeout: 20ms`, `AbortGracePeriod: 400ms`; turn 1 blocks on `ctx.Done()` **or** the
abort signal; `Abort` immediately releases the turn, which returns a normal summary.

- The final summary is the continuation turn's summary with `err == nil` (a stalled turn with
  lifecycle budget left costs exactly one recovery turn, unchanged from the pre-existing outer-loop
  contract; the graceful path does not add a second one — see §2.6 for the no-budget case).
- Elapsed `< 250ms` (i.e. before `StallTimeout + AbortGracePeriod`), proving the watchdog exited on
  turn completion (`turnFinishedCh`) rather than on the grace timer path.
- The turn context observed by turn 1 is **not** cancelled when `Abort` releases it.
- `Abort` called exactly once; `Resume` exactly once; `RunTurn` invoked exactly twice (no extra
  recovery caused by a hard cancel).

### S3 — parent context cancelled

Config: watchdog enabled; turn blocks on `<-ctx.Done()`; caller cancels.

- Returned error satisfies `errors.Is(err, context.Canceled)`.
- `Resume` never called.
- Returns promptly (< 1s).

### S4 — ordering: context live through `Abort` and until the window ends

Config: `StallTimeout: 20ms`, `AbortGracePeriod: 300ms`; `Abort` returns quickly with an error while
turn 1 records `turnCtx.Err()` at three checkpoints: while `Abort` runs, `grace/3` later, and `2·grace/3`
after `Abort`.

- `turnCtx.Err()` is `nil` at all three checkpoints (the context is live through `Abort` and until the
  window ends).
- The hard cancel observed by turn 1 lands `>= 3·grace/4` after the first `Abort` (upper bound
  `grace + 500ms`), measured with the fake's recorded first-`Abort` timestamp. A cancel at half the
  window fails this bound (verified by mutation).
- Exactly one `Resume`.

### S5 — shared budget with a blocking `Abort`

Config: `StallTimeout: 20ms`, `AbortGracePeriod: 200ms`; `Abort` blocks until its own context is done.

- The `Abort` deadline is ≈ `grace` (within `[-50ms, +100ms]`), i.e. capped by the grace window.
- Total elapsed `<= 20ms + 200ms + 150ms`. A post-`Abort` grace would take ≈ `2 × grace` and fails
  this bound (observed pre-fix: `421.8ms` for a `370ms` bound).
- Exactly one `Resume`.

### S6 — deadline caps and default resolution

- `AbortGracePeriod: 10s` ⇒ the `Abort` deadline is `<= 5s` (the `maxAbortTimeout` cap) and the call
  returns before the grace timer.
- `AbortGracePeriod` omitted (`0`) ⇒ the `Abort` deadline is ≈ `2s` (`defaultAbortGracePeriod`).

### S7 — a turn that publishes inside the grace window keeps its own result

Config: `AbortGracePeriod: 300ms`, `Abort` returns an error, turn 1 returns a summary `5·grace/6` after
`Abort`.

- Turn 1's own summary is forwarded unchanged with `err == nil` and `turnCtx.Err() == nil` at return.
- Exactly one `Abort`, exactly one `Resume`.

Per §2.2 this asserts the *observable* half only: a cancel issued after publication cannot be observed
because `cancelTurn` is also deferred on return.

### S8 — disabled watchdog

`StallTimeout: 0` ⇒ no watchdog goroutine, no `Abort`, no `Resume`, a single `RunTurn`, and the
per-turn context is released (`context.Canceled`) once the turn loop returns.

### S9 — parent cancellation inside the grace window

`AbortGracePeriod: 2s`, `Abort` returns an error, the caller cancels 20ms after stall detection ⇒
`errors.Is(err, context.Canceled)`, no `Resume`, no second `Abort`, returns `< 500ms`.

### S10 — recovery is conditional on the lifecycle budget

`LifecycleRetries: 0` with a stalled turn ⇒ `errors.Is(err, ErrStallRecoveryExhausted)`, `Resume`
never called, `RunTurn` invoked exactly once. This pins that a stall is *not* an unconditional recovery
(§2.6).

## 4. Non-behaviour (guardrails)

- No new exported symbols besides the `AbortGracePeriod` field.
- No change to stall detection arithmetic, `CheckInterval` derivation, gate cleanup
  (`AbortTurnCleanup`), dual-barrier `WaitForZeroActiveTools`, retry policy handling, or
  `ErrStallRecoveryExhausted` formatting.
- No `.proto`, plugin, CLI/server, `runner.go`, harness runtime, or worker-runner changes.
