# Feature Specification: Harden Timing-Sensitive Tests (`fix-issue30-harden-flaky-tests`)

**Feature Branch**: `fix-issue30-harden-flaky-tests`

**Created**: 2026-12-08

**Status**: Implemented

**Input**: GitHub Issue #30 — `test(flaky): harden timing-sensitive tests in internal/actor/merge and
internal/mcpserver under CPU contention`.

## Problem

Three unit tests intermittently fail when the suite runs inside several containers at once:

1. `internal/actor/merge` —
   `TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager` asserts every intake RPC
   completes in `< 15ms` while a `slowSlotManager` sleeps 300ms. Because the assertion measures wall
   clock time, a GC pause or scheduler stall under CPU contention (observed `19.445ms`) fails a test
   whose real subject is *non-blocking behaviour*, not latency.
2. `internal/mcpserver` —
   `TestMCPSessionLifecycle_HandshakeDeleteShutdownAndStream/idle_sessions_are_reaped_when_the_transport_times_them_out`
   waits for a real idle window to expire. A short idle window lets the reaper delete the session
   *between* the handshake returning and the `MCPSessionCount() == 1` assertion, so the test depends on
   scheduling luck.
3. `internal/mcpserver` —
   `TestSEP3415Webhook_VerificationChallengeDualSignAndContiguousWatermark/contiguous_watermark,_dual_signing_and_restart_replay`
   asserts the failing event's retry attempt exists immediately after the *second* event is delivered.
   Retry timer and second delivery race each other, so under CPU contention the second attempt may not
   have reached the endpoint yet.

## Required Behavior

1. **Non-blocking intake is proven by causal ordering, not wall-clock latency.** The fake slot manager
   must hold `ClaimSlot` on a test-controlled gate. Each intake RPC (`EnqueueCandidate`,
   `ReportCandidateResult`, `OnWorkerDead`, `CancelByRun`) is invoked with the gate closed and must
   return before the gate is released; a blocking implementation can only time out. The test must also
   prove the gate really held dispatch (the wake reached `ClaimSlot`), otherwise it proves nothing.
   The only remaining time bound is a liveness deadline far above any plausible CPU-contention stall
   (30s), never a tight latency budget. `Release` MUST be the only way a gated claim returns: a fake
   that also returned on `ctx.Done()` would let an intake path that claims inline with its own short
   deadline and swallows the timeout still pass. A dedicated control test
   (`TestBlockingSlotManagerGateOnlyReturnsOnRelease`) pins that a gated claim ignores a 50ms derived
   deadline, and the intake helper registers a `sync.Once`-guarded release cleanup so an aborted test
   cannot leave a dispatch parked on the gate and wedge the relay drain.
2. **Session reaping is driven by an injected instant.** `Handler` gains
   `reapIdleSessionsOnce(now time.Time)`, used by the ticker loop and exposed to the external test
   package through `export_test.go`. The lifecycle test uses a one-hour idle window so the real ticker
   cannot evict the session mid-test, asserts a pass at `time.Now()` keeps a live session, and asserts a
   pass past the window evicts it. No sleep-based race remains. Because that predicate test bypasses
   the ticker, a package-internal test (`TestReaperGoroutineEvictsExpiredSessions`) additionally drives
   the real reaper goroutine started by `New` with a backdated registry entry, so removing the reap call
   from the tick branch fails.
3. **The retry assertion waits for the retry, and its gate is failure-safe.** The watermark test waits (`require.Eventually`, 10s
   window, 10ms poll) for the failing event's second attempt before comparing `webhook-id` reuse and
   cursor monotonicity. The retry gate is opened through a `sync.Once` `release()` by both the happy
   path and a `t.Cleanup` registered after the dispatcher teardown, so a failing assertion unblocks the
   parked handler before `Shutdown` and `httptest.Server.Close` wait on it. Every other assertion keeps
   its existing `Eventually` guard; no `Eventually` window is shortened.
4. **The truncated-replay cursor assertion stops sampling mid-settle.**
   `TestSEP3415Webhook_GapEnvelopePrecedesTruncatedReplay` asserted `tailSeq+1` immediately after the
   endpoint recorded the delivery, before the dispatcher settled it; it now renews the subscription
   inside a 10s/10ms `Eventually` until the settled safe cursor is published.

## Acceptance Criteria

- All three tests pass deterministically; no assertion depends on elapsed time below one second.
- The merge test still fails immediately if any intake path starts allocating a slot inline, even with
  a short derived deadline, because only `Release` opens the gate.
- Removing the reap call from the reaper tick branch fails `TestReaperGoroutineEvictsExpiredSessions`.
- Aborting the watermark subtest while the retry is gated fails fast instead of hanging teardown.
- `go test -count=20 ./internal/actor/merge/... ./internal/mcpserver/...` passes.
- `go run ./scripts/check-go-quality.go` passes.
- No production behaviour changes: the reaper predicate, its interval, and its goroutine are unchanged.

## QC round 2 refinements

5. **The reaper regression test has no post-unlock registry read.** The fixture insertion and its
   witness (`len(h.sessions)`) happen in the same `h.mu` critical section, so a tick of the 20ms
   ticker can never race the assertion; the only liveness assertion is the bounded
   `require.Eventually(SessionCount()==0)` on the real goroutine.
6. **The gate control proves blocking on virtual time.** `TestBlockingSlotManagerGateOnlyReturnsOnRelease`
   uses `testing/synctest`: `synctest.Wait()` parks the claim, virtual time is advanced past the 50 ms
   derived deadline (`context.DeadlineExceeded` observed), the claim must still be parked with the gate
   armed, and only `Release` completes it. No sub-second wall-clock budget is involved.
