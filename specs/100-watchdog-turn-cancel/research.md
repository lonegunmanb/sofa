# Research: Watchdog Turn Cancellation

**Feature**: `100-watchdog-turn-cancel`
**Method**: direct source inspection of the current working tree before any edit (no assumptions
about plugin behaviour).

## 1. Pre-change evidence (`file:line`)

| # | Observation | Evidence |
|---|---|---|
| R1 | The watchdog calls `sess.Abort` with a 5s timeout and then returns; it performs **only** that one action. | `internal/session/watchdog.go:244-248` (`abortCtx, cancel := context.WithTimeout(ctx, 5*time.Second)`; `_ = sess.Abort(abortCtx)`) |
| R2 | The turn goroutine passes the **parent** `ctx` to `sess.RunTurn`, so nothing host-side can interrupt a blocked `stream.Recv()`. | `internal/session/watchdog.go:261` (`sum, err := sess.RunTurn(ctx, prompt, wrappedEvent)`) |
| R3 | `turnFinished` is set under `abortMu` but is never used to unblock anything; it only guards a re-entrancy check at the top of the stall branch. | `internal/session/watchdog.go:239-242` (read), `internal/session/watchdog.go:262-264` (write) |
| R4 | The main goroutine blocks unconditionally on `<-doneCh`, so a turn that never returns hangs the whole call. | `internal/session/watchdog.go:268` |
| R5 | The self-healing branch (`if stalled { … sess.Resume(ctx) … }`) is therefore unreachable for a deadlocked plugin. | `internal/session/watchdog.go:145-161` |
| R6 | The parent-cancellation guard checks `ctx.Err()`, i.e. the parent context only — a child-context cancel cannot be misread as task cancellation. | `internal/session/watchdog.go:141-143` |
| R7 | The `doneCh` / `close(stopWatch)` / `watchWg.Wait()` ordering is already deadlock-free when the watchdog terminates; the new grace wait must preserve that. | `internal/session/watchdog.go:268-270` |
| R8 | `runtime.Session.RunTurn(ctx, …)` is the only per-turn surface that receives a context; `Abort`/`Resume` take their own. | `internal/harness/runtime/types.go:21-28` |
| R9 | The real gRPC session derives its own `turnCtx` from the context passed to `RunTurn` and streams on it, so cancelling the caller's context aborts `stream.Recv()`. | `internal/harness/runtime/client.go:285-288` |
| R10 | `sess.Abort` is a real `AbortTurn` RPC bound to the passed context (`internal/harness/runtime/client.go:518-525`), so the `min(5s, grace)` abort timeout is an effective bound. | `internal/harness/runtime/client.go:518-525` |
| R11 | Existing stall tests (`TestRetryExecutor_And_StallWatchdog`, `TestWatchdog_StallMidBuiltInTool_…`) rely on `Abort` unblocking the fake turn quickly; they never set a grace period, so the 2s default must not delay them (early exit on turn completion is required). | `internal/session/session_test.go:949-1049`, `internal/session/session_test.go:1116-1180` |

## 2. Root cause

`Abort` is a *cooperative* RPC. A plugin whose event loop is deadlocked (or whose SDK is blocked on
its own stream) cannot service `AbortTurn`, and it will never emit `TurnResult`. Because `RunTurn`
was given the parent context, the host has no remaining lever: the turn goroutine is parked inside
`stream.Recv()` forever, `doneCh` is never written, and `RunTurnWithRetryAndWatchdog` never observes
`stalled` — so `Resume` never runs. The 5s `Abort` timeout only bounds the *abort call*, not the turn.

## 3. Chosen approach: per-turn child context + grace window

```go
turnCtx, cancelTurn := context.WithCancel(ctx)
defer cancelTurn()
...
sum, err := sess.RunTurn(turnCtx, prompt, wrappedEvent)
```

- **Why `WithCancel` and not `WithTimeout`:** the stall timeout is measured from *activity* (events,
  host tool activity) inside `wrappedEvent`, not from absolute turn start; a fixed deadline would
  kill legitimately long turns. The watchdog already implements the activity clock, so the child
  context only needs a manual kill switch.
- **Why keep `defer cancelTurn()`:** releases the context's resources (timer/child registration) and
  guarantees no leak when the turn returns normally.

### Graceful-first ordering

On stall detection the watchdog performs:

1. `stallStart := time.Now()`;
2. in one critical section (`abortMu`): `stalled.Store(true)`;
3. `abortTimeout := min(5s, grace)`; `abortCtx, cancel := context.WithTimeout(ctx, abortTimeout)`;
   `_ = sess.Abort(abortCtx)`; `cancel()`; release `abortMu`;
4. release the mutex, then wait out `graceLeft := max(0, grace - time.Since(stallStart))` selecting on
   `turnFinishedCh`, `stopWatch`, `ctx.Done()`, `graceTimer.C`;
5. re-take `abortMu` and make a single ordered decision: `shouldCancel := ctx.Err() == nil &&
   !turnFinished`; if true, `cancelTurn()`; release.

Rationale for each step:

- **Abort first, always.** A healthy plugin responds to `AbortTurn` by winding down and flushing its
  final events/checkpoint tail. Cancelling first would turn every stall into `context.Canceled` and
  lose the tail, converting a recoverable stall into an error turn and inflating
  `stallRecoveries`.
- **Grace is one shared post-stall budget — a deliberate deviation from blueprint D.2.** D.2
  (`docs/stage5/bugfix-harness-observability-and-hang-prevention.md:154-173`) orders the stall branch
  as: set `stalled`; `Abort` with a bounded timeout; **then wait `AbortGracePeriod`**; then
  `cancelTurn()` if the turn has not finished. Read literally that grants a *fresh* grace window after
  `Abort` returns, and the blueprint never claims the watchdog cannot outlive the grace window. This
  slice narrows it: if `Abort` consumed its own `min(5s, grace)` and a fresh `grace` timer were then
  armed, a blocking `AbortTurn` RPC would stretch the stall path to `≈ 2 × grace` (and up to
  `5s + grace` for a large configured grace), leaving the host unable to bound its own watchdog — the
  exact defect recorded as RED at `TestWatchdog_GraceBudgetIsSharedWithAbort` (observed `421.8ms`
  against a `370ms` bound for `grace = 200ms`). Charging `Abort` to the same window keeps the
  post-detection bound at `grace + ε`; when `Abort` eats the whole budget, `graceLeft` clamps to `0`
  and the hard cancel fires immediately. Ordering is unchanged (`Abort` always precedes
  `cancelTurn`), so the graceful-flush path is preserved. The `min(5s, grace)` cap is kept so a large
  configured grace still cannot hand the RPC more than the previous 5s ceiling. Recorded as an
  explicit deviation in `contracts/watchdog-turn-cancel.md` §2.0 and in `spec.md` FR-3.
- **Wait without `abortMu`.** The turn goroutine must take `abortMu` to set `turnFinished` and close
  `turnFinishedCh`; holding the mutex across the grace sleep would deadlock the normal completion
  path.
- **`turnFinishedCh` instead of polling `turnFinished`.** The watchdog needs an immediate wake-up;
  a closed channel is the race-free "exactly once" completion signal. `turnFinished` is retained
  (and still guarded by `abortMu`) so the existing re-entrancy check keeps its meaning.
- **One ordered decision under `abortMu`.** The pre-review code read `turnFinished` after unlocking
  and then cancelled, so a turn completing between the read and `cancelTurn` could be cancelled
  after its result was already published. Publication and the decision now share `abortMu`, which
  defines the completion boundary: completion published before the decision wins; otherwise the
  cancel happens and no summary is published. `ctx.Err() == nil` is re-checked there as defence in
  depth for parent cancellation at the boundary (the child context is already dead in that case).
  Note that `cancelTurn` is also deferred, so the hard cancel is observable only through the
  ordering guarantee inside the critical section, not through later `turnCtx.Err()` reads.

### Why cancelling `turnCtx` is not mistaken for parent cancellation

`RunTurnWithRetryAndWatchdog` returns early only when the **parent** `ctx` is done (`watchdog.go:141`).
A child cancel leaves the parent untouched, so `runSingleTurnWithWatchdog` returns
`(zero summary, stalled=true, context.Canceled)` and the loop enters the `stalled` branch:
`WaitForZeroActiveTools` → `Resume(ctx)` → continuation prompt → next turn. On the next turn a fresh
`turnCtx` is derived from the still-live parent.

### Termination analysis

- Watchdog exits on: stall check with `turnFinished` true; `stopWatch`; parent `ctx.Done()`;
  grace select (`turnFinishedCh` / `stopWatch` / `ctx.Done()` / timer); or after `cancelTurn`.
  Every path returns, so `watchWg.Wait()` cannot block.
- Threads that can block: `sess.Abort` (bounded by `abortTimeout`), the grace `select` (bounded by
  the timer), `cancelTurn` (non-blocking by contract), and `doneCh`/`turnFinishedCh` operations
  (non-blocking). No unbounded wait remains on the host side.

## 4. Alternatives considered and rejected

| Alternative | Rejection reason |
|---|---|
| Poll `turnFinished` on a ticker instead of a channel | Adds latency and a race window; a closed channel wakes the watchdog immediately and is naturally exactly-once. |
| Use `context.WithTimeout` for the whole turn | Kills legitimately long turns; the stall clock is activity-based, not wall-clock-from-start. |
| Cancel `turnCtx` immediately when the stall fires (no grace) | Destroys the graceful-flush path, turns recoverable stalls into errors, and breaks the blueprint's "Abort first" requirement. |
| Arm a fresh `grace` timer *after* `Abort` returns (the literal blueprint D.2 reading) | Stacks two windows: a blocking `AbortTurn` RPC pushes the stall path to `≈ 2 × grace` (up to `5s + grace`), so the host cannot bound its own watchdog. Measured `421.8ms` for `grace = 200ms` (RED). Rejected in favour of the shared budget; the deviation from D.2 is recorded explicitly rather than silently. |
| Read `turnFinished` outside `abortMu` before cancelling | A turn completing between the read and `cancelTurn()` would be cancelled after its result was published; publication and the decision must share one lock. |
| Add a new `Session.HardCancel` RPC / `.proto` change | Out of scope (no `.proto` changes allowed) and unnecessary: context cancellation already aborts the gRPC stream (`client.go:285-288`). |
| Change `runner.go` to pass a cancelable context | Forbidden by file ownership (子任务 C owns `runner.go`) and would not bound the watchdog anyway. |

## 5. Interaction with sibling slices

- **A (plugin log capture)**: orthogonal; the hard cancel produces a normal `RunTurn` error which the
  existing retry/error classification already handles.
- **B (default `StallTimeout`)**: enables the watchdog in production; without this fix a stall would
  still hang forever there. No shared files.
- **C (bounded session close)**: runs after the turn; the hard cancel guarantees the turn returns so
  `runOneTurn` can reach session close at all. No shared files.

## 6. Test strategy

Tier-1 only (no daemons). A local fake session in `watchdog_cancel_test.go` implements
`runtime.Session`; assertions use wall-clock bounds with generous margins and a 5s hard guard so a
regression fails instead of hanging CI. Timing assertions are paired with mutation checks recorded in
`tasks.md` (stacked grace → budget test fails; cancel without the grace wait → ordering and
in-grace parent-cancel tests fail). The completion boundary itself is not externally observable
because `cancelTurn` is also deferred on function return, so it is asserted structurally (single
`abortMu` critical section) and covered by `-race` rather than by a wall-clock assertion.
