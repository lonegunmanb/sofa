# Data Model: Watchdog Turn Cancellation

**Feature**: `100-watchdog-turn-cancel`
**Package**: `github.com/lonegunmanb/sofa/internal/session`

## 1. `WatchdogTurnOptions` (extended)

```go
type WatchdogTurnOptions struct {
	Gates              *GateController
	StallTimeout       time.Duration // 0 disables the watchdog goroutine
	CheckInterval      time.Duration // <= 0 derives from StallTimeout (5ms..100ms)
	AbortGracePeriod   time.Duration // NEW: <= 0 resolves to defaultAbortGracePeriod (2s)
	ContinuationPrompt string
	OnEvent            func(runtime.Event)
}
```

| Field | Type | Default | Meaning |
|---|---|---|---|
| `AbortGracePeriod` | `time.Duration` | `2s` when `<= 0` | Single shared post-stall window: `Abort` is charged to it and the remainder is the wait for a healthy plugin to flush and return before the host hard-cancels the turn context. |

Constants in `watchdog.go`:

```go
const (
	defaultAbortGracePeriod = 2 * time.Second
	maxAbortTimeout         = 5 * time.Second
)
```

Effective abort timeout rule (`grace = abortGrace`, `stallStart` recorded at detection):

```
abortTimeout = min(maxAbortTimeout, grace)          // 5s ceiling, never above the window
graceLeft    = max(0, grace - time.Since(stallStart))
post-detection budget   = grace + ε                 (Abort is charged to it, not added on top)
from-last-activity bound = StallTimeout + CheckInterval + grace + ε
```

The second bound carries the `CheckInterval` term because the watchdog *samples* `lastActivity` once
per `CheckInterval` (default `StallTimeout/4`, clamped to `[5ms, 100ms]`), so a stall can be observed up
to one interval after it became detectable. That sampling delay is unchanged by this slice.

**Deviation from blueprint D.2 (QC-005).** D.2 orders `Abort`, *then* a full `AbortGracePeriod` wait,
and makes no claim that the watchdog cannot outlive the grace window. Sharing one budget with `Abort`
is therefore a deliberate narrowing (justified by hang prevention), recorded as such in
`contracts/watchdog-turn-cancel.md` §2.0 and `spec.md` FR-3 — never attributed to the blueprint.

With the 2s default the `Abort` RPC now gets `2s` (this is the intentional compatibility change: it
previously had a fixed `5s`); an operator restoring the previous budget sets `AbortGracePeriod: 5s`
or more, which clamps to `5s`.

## 2. Per-turn runtime state

| State | Type | Lifetime | Owner | Purpose |
|---|---|---|---|---|
| `turnCtx` | `context.Context` | one `runSingleTurnWithWatchdog` call | main goroutine (`defer cancelTurn()`) | Context handed to `sess.RunTurn`; cancelling it breaks the gRPC stream. |
| `cancelTurn` | `context.CancelFunc` | same | watchdog (hard cancel) + deferred cleanup | Idempotent kill switch. |
| `lastActivity` | `atomic.Int64` (unix nanos) | one turn | main (via `wrappedEvent`) | Activity clock for stall detection. |
| `stalled` | `atomic.Bool` | one turn | watchdog | Consumed by `RunTurnWithRetryAndWatchdog` to enter recovery. |
| `turnFinished` | `atomic.Bool` | one turn | turn goroutine | Guarded by `abortMu`; true once `RunTurn` returned. |
| `turnFinishedCh` | `chan struct{}` | one turn | turn goroutine (closed exactly once) | Wakes the watchdog's grace select immediately on completion. |
| `abortMu` | `sync.Mutex` | one turn | both | Serializes `turnFinished` set + `turnFinishedCh` close against stall handling **and** against the final hard-cancel decision. |
| `stopWatch` | `chan struct{}` | one turn | main (`close` after `doneCh`) | Terminates the watchdog loop. |
| `doneCh` | `chan turnResult` (cap 1) | one turn | turn goroutine | Delivers `RunTurn` result. |

Invariants:

- `turnFinishedCh` is closed exactly once, by the turn goroutine, while holding `abortMu`, strictly
  after `turnFinished.Store(true)`.
- `cancelTurn` is called at most once on the hard-cancel path — a single ordered decision
  `ctx.Err() == nil && !turnFinished` taken **while holding `abortMu`** — plus the deferred call;
  `context.CancelFunc` is idempotent.
- **Completion boundary (exactly what is guaranteed)**: publication (`turnFinished.Store(true)` +
  `close(turnFinishedCh)`) and the hard-cancel decision are in mutually exclusive `abortMu` sections.
  If publication acquired the lock first, the decision observes `turnFinished == true` and does not
  cancel; if the decision acquired it first, `cancelTurn` runs and the turn publishes afterwards.
  Nothing stronger holds: a physical `RunTurn` return that has not yet taken `abortMu` does not
  automatically win, an "exact timer tie" has no special rule, and `runSingleTurnWithWatchdog` always
  forwards whatever `RunTurn` returned — so a hard-cancelled turn may still yield a summary together
  with `context.Canceled`.
- `stopWatch` is closed exactly once, by the main goroutine, after `doneCh` is received.
- No goroutine waits on `doneCh` before the watchdog can terminate, and the watchdog never holds
  `abortMu` across the grace wait (it holds it only across `Abort`, which is bounded by
  `min(5s, grace)`).

## 3. State machine (one turn)

```
        ┌─────────┐
        │ healthy │◀──────── activity (event / host tool) refreshes lastActivity
        └────┬────┘
             │ time.Since(lastActivity) >= StallTimeout  AND !turnFinished
             ▼
        ┌─────────┐   turnFinishesBeforeAbort? yes → complete(summary, stalled=true) / no ↓
        │ stalled │   (stallStart = now)
        └────┬────┘
             │ sess.Abort(ctx, timeout=min(5s,grace)) ; charged to the shared window, holds abortMu
             ▼
        ┌─────────┐
        │ aborting│
        └────┬────┘
             │ graceLeft = max(0, grace - time.Since(stallStart))
             │ grace select (turnFinishedCh | stopWatch | ctx.Done | timer)
             ├── turnFinishedCh → complete(summary, stalled=true)     [graceful path, NO cancelTurn]
             ├── stopWatch      → watchdog exits                     [turn already returned]
             ├── ctx.Done()     → watchdog exits (parent cancel)     [outer loop returns ctx.Err()]
             └── timer fires ↓
        ┌──────────────────┐
        │ expiry decision  │  under abortMu: shouldCancel := ctx.Err()==nil && !turnFinished
        └────┬─────────────┘
             ├── !shouldCancel → return (publication already held abortMu, or parent already cancelled)
             └── shouldCancel  ↓
        ┌─────────────┐
        │ hard-cancel │→ cancelTurn() → RunTurn returns ctx.Canceled
        └────┬────────┘
             ▼
   runSingleTurnWithWatchdog returns (whatever RunTurn returned, stalled=true, its error)
             │
             ├── parent ctx.Err() != nil → return context.Canceled (NO Resume)
             └── else stalled → (budget left?) WaitForZeroActiveTools → sess.Resume → continuation
                                  (no budget)  → ErrStallRecoveryExhausted, no Resume
```

## 4. Result semantics

| Situation | `stalled` | `err` | Outer loop outcome |
|---|---|---|---|
| Healthy turn | `false` | `nil` | returns summary |
| Stall, `Abort` flushed turn | `true` | turn's own error/summary | `Resume` → continuation |
| Stall, hard cancel | `true` | whatever `RunTurn` returned (typically `context.Canceled`) | parent alive + lifecycle budget → one `Resume` → continuation; no budget → `ErrStallRecoveryExhausted` |
| Parent cancelled (before or during the window) | any | `context.Canceled` | `ctx.Err()` returned, no `Resume` |
| Retries exhausted | `true` at barrier | wrapped `ErrStallRecoveryExhausted` | error returned |

## 5. Observability

No new event kinds. The turn result continues to carry the plugin/host error; a `context.Canceled`
from a hard cancel is only surfaced to the caller when `LifecycleRetries` is exhausted (wrapped in
`ErrStallRecoveryExhausted`) — unchanged from the existing contract.
