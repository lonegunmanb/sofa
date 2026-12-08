# Implementation Plan: Harden Timing-Sensitive Tests (`fix-issue30-harden-flaky-tests`)

## Architecture

Test-only hardening; no behavioural change to the code under test.

```
internal/actor/merge/merge_test.go
  blockingSlotManager (gate)  ──ClaimSlot blocks until Release()
  requireIntakeReturnsWhileSlotManagerBlocked(label, call)
        Arm → call in goroutine → call returns while still Armed → (assert) → Release
  waitForGatedClaim(label, before)  ── Eventual proof dispatch actually reached ClaimSlot

internal/mcpserver/server.go
  reapIdleSessions()        ── ticker loop, calls reapIdleSessionsOnce(time.Now())
  reapIdleSessionsOnce(now) ── unchanged eviction predicate, explicit instant

internal/mcpserver/export_test.go
  (*Handler).ReapIdleSessionsNow(now) ── test-only façade for the external test package

internal/mcpserver/mcpserver_session_test.go
  MCPSessionTimeout = time.Hour + explicit reap passes (keep live → advance → evict)

internal/mcpserver/webhook_test.go
  require.Eventually(second WAITING_HUMAN attempt) before webhook-id / cursor assertions
  require.Eventually(settled safe cursor) before the truncated-replay renewal assertion
```

## Changes

### `internal/actor/merge/merge_test.go`
- Replace `slowSlotManager` (300ms `time.Sleep`) with `blockingSlotManager`: `Arm` installs a closed
  gate, `ClaimSlot` counts the blocked attempt and waits on the gate (ignoring `ctx.Done()`, so only
  `Release` can unblock it), `Release` opens it through a `sync.Once`, `Armed` / `BlockedClaims`
  expose the state.
- Add `requireIntakeReturnsWhileSlotManagerBlocked` (30s liveness deadline only, plus a
  `t.Cleanup(slots.Release)` failure-safe release) and `waitForGatedClaim` (10/30s `Eventually`).
- Add `TestBlockingSlotManagerGateOnlyReturnsOnRelease` as the control: a gated claim with a 50ms
  derived deadline must still be blocked until `Release`, so a best-effort inline claim cannot pass.
- Rewrite the async intake test: every intake path runs with the gate held; the three paths that
  trigger a dispatch (`EnqueueCandidate`, `ReportCandidateResult`, `OnWorkerDead`, `CancelByRun`) also
  prove the wake reached `ClaimSlot` before the gate is released. The second `EnqueueCandidate` proves
  a queued successor does not claim a slot while a ticket is in flight.
- Keep every downstream assertion (in-flight ticket handoff, worker-dead re-dispatch, cancel dispatch).

### `internal/mcpserver/server.go`
- Extract `reapIdleSessionsOnce(now time.Time)` from the ticker loop. Predicate, interval and goroutine
  lifetime are unchanged.

### `internal/mcpserver/export_test.go` (new)
- `(*Handler).ReapIdleSessionsNow(now)` drives exactly one pass for the external test package.

### `internal/mcpserver/session_internal_test.go`
- Add `TestReaperGoroutineEvictsExpiredSessions`: a `sessionRecord` backdated one hour must be evicted
  by the real reaper goroutine started by `New` (80ms timeout → 20ms tick), pinning the tick wiring the
  external predicate test deliberately isolates.

### `internal/mcpserver/mcpserver_session_test.go`
- Reaping subtest: one-hour idle window (real ticker never fires during the test), keep-live pass at
  `time.Now()`, evicting pass at `time.Now()+2h`. Removes the 6s window + 20s polling race.

### `internal/mcpserver/webhook_test.go`
- Watermark subtest: replace the immediate `len(attempts) >= 2` check with a 10s/10ms `Eventually`
  wait for the retry attempt; the `webhook-id` reuse and cursor assertions are unchanged. The retry
  gate is opened by a `sync.Once` `release()` from both the happy path and a `t.Cleanup` registered
  after the dispatcher teardown, so an aborted assertion cannot leave a handler parked on the gate and
  block `Shutdown`/`httptest.Server.Close`.
- `TestSEP3415Webhook_GapEnvelopePrecedesTruncatedReplay`: replace the immediate `tailSeq+1` renewal
  assertion with a 10s/10ms `Eventually` that renews until the dispatcher publishes the settled safe
  cursor (the endpoint records a delivery before the dispatcher settles it).

## Verification

- `go test -count=20 ./internal/actor/merge/... ./internal/mcpserver/...`
- `go run ./scripts/check-go-quality.go`

## QC round 2 (accepted blockers)

- `internal/mcpserver/session_internal_test.go`: capture `len(h.sessions)` inside the insertion's `h.mu`
  critical section instead of reading `SessionCount()` after unlocking, so the real ticker cannot race
  the witness.
- `internal/actor/merge/merge_test.go`: rewrite `TestBlockingSlotManagerGateOnlyReturnsOnRelease` on
  `testing/synctest` — `synctest.Wait()` for the park, `time.Sleep(200ms)` on the virtual clock to fire
  the 50 ms derived deadline, `synctest.Wait()` for quiescence, then assert non-return and release. The
  failure-safe `defer slots.Release()` keeps an aborted bubble from deadlocking.
- `/.sofa/artifacts/summary.md`: report the reaper ticker test cost in tens of milliseconds.
