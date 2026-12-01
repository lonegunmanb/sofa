# Implementation Plan: Watchdog Turn Cancellation

**Feature**: `100-watchdog-turn-cancel`
**Blueprint**: `docs/stage5/bugfix-harness-observability-and-hang-prevention.md` — 子任务 D
**Scope**: `internal/session/watchdog.go` + new `internal/session/watchdog_cancel_test.go`
**Depends on**: nothing (independent of sibling slices A/B/C; file sets are disjoint)

## Architecture

```
RetryExecutor.RunTurnWithRetryAndWatchdog        (unchanged semantics)
  └─ runSingleTurnWithWatchdog                   (changed)
       turnCtx, cancelTurn := context.WithCancel(ctx)   ← new
       defer cancelTurn()                              ← new
       watchdog goroutine:
         tick … stall detected
           stallStart := time.Now()                  ← new (QC-001 shared budget)
           abortMu.Lock
             if turnFinished { unlock; return }        existing
             stalled.Store(true)                       existing
             abortTimeout = min(5s, grace)             ← changed (was hard-coded 5s)
             _ = sess.Abort(abortCtx); cancelAbort()   existing
           abortMu.Unlock
           graceLeft = max(0, grace - since(stallStart))                     ← new
           grace timer select {turnFinishedCh, stopWatch, ctx.Done, timer}  ← new
           abortMu.Lock                                                    ← QC-002
             if ctx.Err() == nil && !turnFinished { cancelTurn() }          ← single ordered decision
           abortMu.Unlock
       turn goroutine:
         sess.RunTurn(turnCtx, prompt, wrappedEvent)   ← changed (was ctx)
         abortMu.Lock; turnFinished.Store(true); close(turnFinishedCh); pause
         doneCh <- result                              existing
       res := <-doneCh; close(stopWatch); watchWg.Wait()   existing
  └─ if ctx.Err() != nil { return ctx.Err() }          unchanged (parent only)
  └─ if stalled { gates barrier → Resume → continue }   now reachable
```

Why the child context: `RunTurn` is a gRPC bidirectional stream. The only host-side lever that
breaks a `stream.Recv()` that will never produce another message is cancelling the context it was
called with. Deriving `turnCtx` from the parent keeps deadline/cancellation propagation intact while
adding a per-turn kill switch.

Why `Abort` first: a healthy plugin flushes its tail (final events, checkpoint materialization) when
it receives `AbortTurn`. Cancelling immediately would discard that tail and produce a spurious
`context.Canceled` turn result on every stall, converting recoverable stalls into error turns. The
grace window therefore gives `Abort` its chance, and only then hard-cancels.

Why grace is *shared* with `Abort` (QC-001, and an explicit deviation from blueprint D.2 — QC-005):
D.2 orders `Abort` and *then* a wait of `AbortGracePeriod`, and never claims the watchdog cannot outlive
the grace window, so the shared budget must be labelled as a narrowing, not attributed to the
blueprint (`contracts/watchdog-turn-cancel.md` §2.0). Granting a fresh grace timer after `Abort`
returns stacks two windows, so a blocking `AbortTurn` RPC would stretch the stall path to `≈ 2 × grace`
(measured `421.8ms` for `grace = 200ms`). Recording `stallStart` and waiting only
`graceLeft = max(0, grace - elapsed)` keeps the post-detection bound at `grace + ε` — and
`StallTimeout + CheckInterval + grace + ε` measured from the last plugin activity, since detection is
sampled once per `CheckInterval` (that sampling delay is unchanged by this slice); a blocking `Abort`
simply consumes the budget and the hard cancel fires immediately.

Why one ordered decision (QC-002): completion publication and the hard cancel share `abortMu`, so a
turn that *published* its result before the decision acquired the lock is not cancelled. That is the
whole guarantee (QC-006): a physical `RunTurn` return that has not yet taken `abortMu` does not
automatically win, there is no exact-timer-tie rule, and the turn's result is always forwarded
verbatim — a hard-cancelled turn can still carry a summary alongside `context.Canceled`. The expiry
path also re-checks `ctx.Err() == nil` before cancelling as defence in depth for a parent cancel
landing at the boundary. Note a cancel after publication is not externally observable — `cancelTurn`
is also deferred on return — so the tests assert the observable half (a turn that publishes inside the
window keeps its own result and sees a live context) and the ordering itself under `-race`.

Why the outer loop is not confused: `RunTurnWithRetryAndWatchdog` checks the **parent** `ctx.Err()`
after `runSingleTurnWithWatchdog` returns. Cancelling `turnCtx` leaves the parent untouched, so the
flow enters the `if stalled` branch (dual barrier → `Resume` → continuation prompt) instead of
returning `context.Canceled`.

Deadlock freedom:

- The watchdog never holds `abortMu` while waiting on the grace timer; otherwise the turn goroutine
  could not record completion and `turnFinishedCh` would never close.
- `sess.Abort` is bounded by `abortTimeout <= min(5s, grace)`, so holding `abortMu` across it is safe
  and the watchdog is bounded by `grace + ε` after detection (`StallTimeout + CheckInterval + grace + ε`
  from last activity, the `CheckInterval` term being the unchanged sampling delay).
- The turn goroutine closes `turnFinishedCh` exactly once while holding `abortMu`; the watchdog's
  expiry decision re-reads `turnFinished` **under the same mutex** and only then cancels, so a
  cancellation can never be ordered against a publication that already holds the lock (a publication
  arriving later simply loses the race; `cancelTurn` is idempotent anyway).
- The watchdog always returns on any of `turnFinishedCh`, `stopWatch`, `ctx.Done()`, the grace timer,
  or the existing `stopWatch`/`ctx.Done()` cases of its loop; `close(stopWatch)` + `watchWg.Wait()` can
  therefore never hang.

## Ordering (TDD)

1. Spec artifacts (this folder).
2. RED: `internal/session/watchdog_cancel_test.go` with the three cases from D.3 plus the ordering,
   shared-budget, cap/default, disabled-watchdog and in-grace parent-cancel cases; run
   `go test ./internal/session/ -run TestWatchdog_ -count=1` and record the failure (the core case
   hangs until the test's own 5s guard; the shared-budget case overshoots its bound).
3. GREEN: minimal change to `internal/session/watchdog.go` (option field, `turnCtx`, shared-budget
   grace wait, single ordered hard cancel).
4. REFACTOR: tidy names/consts, keep tests green.
5. Mutation checks: re-inject the two regressions (stacked grace; cancel without the grace wait) and
   confirm the corresponding assertions fail, then revert.
6. Full gates.

## Constitution Check

| Principle | Assessment |
|---|---|
| **I. Spec-First Delivery** | ✅ `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/watchdog-turn-cancel.md` and `tasks.md` are written before touching production code; scope is exactly blueprint 子任务 D. |
| **II. Strict TDD** | ✅ RED tests are authored and executed before each implementation step: the core case failed by exhausting its own 5s guard pre-fix (and the shared-budget case overshot `370ms` at `421.8ms` pre-fix), then passed post-fix. The graceful-path, ordering, arbitration, cap/default, disabled-watchdog and parent-cancel cases were written after the first fix as QC-driven strengthening; only the core deadlock case has documented pre-fix RED for the original defect, and that is labelled historical. Four regressions (post-`Abort` grace, half-grace cancel, no grace wait, no expiry arbitration) were re-injected afterwards to confirm the assertions fail, then reverted. Every acceptance scenario maps to a deterministic Tier-1 test. |
| **III. Pure Core & Real-Dependency Boundaries** | ✅ Change is confined to the pure session domain package; no `os/exec`, no container/Dapr/gRPC transport coupling. Tests use in-package fakes implementing `runtime.Session`. |
| **IV. Runtime Enforcement Over Prompt Trust** | ✅ The fix is deterministic host-side enforcement: the watchdog's cancellation, not an agent's promise, guarantees the turn ends. No prompt guidance is used. |
| **V. Single-Node & Distributed Parity** | ✅ `RunTurnWithRetryAndWatchdog` is transport-agnostic and shared by both modes; behaviour is identical in-process and behind Dapr actors. |
| **VI. Research-First & Surgical Task Sizing** | ✅ Pre-change evidence collected via `file:line` inspection (see `research.md`); single file + single new test file; sibling A/B/C file sets untouched. |

No `Complexity Tracking` exceptions are required.

## Verification

Commands and results are recorded at the bottom of this file after implementation.

| Gate | Command | Result |
|---|---|---|
| Format | `gofmt -l .` | ✅ empty output |
| Vet | `go vet ./...` | ✅ no diagnostics |
| Session tests | `go test ./internal/session/... -count=1` | ✅ `ok ... internal/session 0.766s` |
| Race | `go test ./internal/session/... -race -count=1` | ✅ `ok ... internal/session 1.852s` |
| Full repo | `go test ./... -count=1` | ✅ every package `ok` (no failures; incl. `internal/session`, `internal/harness/runtime`, `internal/server`, `internal/worker/runner`) |
| Focused watchdog suite | `go test ./internal/session/ -run 'TestWatchdog_' -count=1 -v` | ✅ 12/12 pass = 11 new tests in `watchdog_cancel_test.go` + 1 pre-existing `TestWatchdog_StallMidBuiltInTool_CleansUpNonHostAndRollsBackQuota` (`session_test.go`). The pre-existing `TestRetryExecutor_And_StallWatchdog` does **not** match this selector (it is still covered by the package gates above). |

Environment note: `proxy.golang.org` is blackholed in this sandbox, so the gates were run with
`GOPROXY=https://goproxy.cn,https://goproxy.io,direct` and `GOSUMDB=off` (the same policy
`internal/gatequality` applies); `go.sum` was not modified.

## RED → GREEN evidence

Historical (pre-fix, original deadlock): the core case exceeded the test's own 5s guard
(`RunTurnWithRetryAndWatchdog did not return within 5s`); after the fix it completes in ~0.05s.

QC-001 (shared budget): against the post-`Abort`-grace implementation,
`TestWatchdog_GraceBudgetIsSharedWithAbort` failed with
`"421.839543ms" is not less than or equal to "370ms"` (`grace = 200ms`, `StallTimeout = 20ms`); after
the shared-budget fix it passes in `0.22s`.

Mutations re-injected and reverted (`internal/session/watchdog.go` restored byte-identical afterwards,
verified with `git diff --stat`):

| Mutation | Test(s) that caught it |
|---|---|
| `graceLeft := abortGrace` (post-`Abort` grace, QC-001 regression) | `TestWatchdog_GraceBudgetIsSharedWithAbort` (`421.839543ms > 370ms`) |
| `graceLeft := abortGrace / 2` (cancel at half grace, QC-003) | `TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace` ("must not be cancelled two thirds into the grace window"; `200.762349ms` vs a `225ms` lower bound) and `TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled` ("must still be live when the turn returns inside the window") |
| No grace wait at all (`graceLeft := 0`) | 4 failures: `TestWatchdog_GracefulAbortReturnsBeforeHardCancel`, `TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace`, `TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled`, `TestWatchdog_ParentCancelInsideGraceWindow` |
| Read `turnFinished` outside `abortMu` (QC-002 regression, pre-revision) | `go test -race` on the core case |

Full transcripts are in `tasks.md` (T004 historical; T018–T022 for the QC revisions).
