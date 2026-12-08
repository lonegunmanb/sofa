# Tasks: `fix-issue30-harden-flaky-tests`

**Input**: `spec.md`, `plan.md`

## Phase 1 — RED (prove the current tests are timing-dependent)

- [x] T001 Reproduce the merge flake shape: confirm the intake assertions compare elapsed wall clock
      against `15ms` (`intakeBudget`) while `slowSlotManager` sleeps 300ms, so any scheduler stall fails
      a non-blocking-behaviour test.
- [x] T002 Inspect `internal/mcpserver/mcpserver_session_test.go` and `internal/mcpserver/server.go`:
      confirm the reaping subtest races a real idle window against `MCPSessionCount() == 1`.
- [x] T003 Inspect the SEP-3415 watermark subtest: confirm `len(attempts) >= 2` is asserted immediately
      after event 2 is delivered, racing event 1's retry timer.

## Phase 2 — GREEN (deterministic synchronization)

- [x] T004 `internal/actor/merge/merge_test.go`: replace `slowSlotManager` with gate-based
      `blockingSlotManager` (`Arm`/`Release`/`Armed`/`BlockedClaims`).
- [x] T005 Add `requireIntakeReturnsWhileSlotManagerBlocked` (30s liveness bound only) and
      `waitForGatedClaim` (Eventual proof the wake reached `ClaimSlot`).
- [x] T006 Rewrite `TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager` to hold
      the gate across `EnqueueCandidate` (first and queued successor), `ReportCandidateResult`,
      `OnWorkerDead` and `CancelByRun`, keeping every downstream dispatch assertion.
- [x] T007 `internal/mcpserver/server.go`: extract `reapIdleSessionsOnce(now time.Time)` and call it
      from the ticker loop (behaviour unchanged).
- [x] T008 `internal/mcpserver/export_test.go`: expose `(*Handler).ReapIdleSessionsNow(now)` to the
      external test package.
- [x] T009 `internal/mcpserver/mcpserver_session_test.go`: reaping subtest uses a one-hour idle window
      and two explicit reap passes (keep-live at `now`, evict at `now+2h`).
- [x] T010 `internal/mcpserver/webhook_test.go`: wait for the second `WAITING_HUMAN` attempt with
      `require.Eventually` (10s/10ms) before the `webhook-id` and cursor assertions.
- [x] T010b `internal/mcpserver/webhook_test.go`: fix the sibling `-count=20` flake in
      `TestSEP3415Webhook_GapEnvelopePrecedesTruncatedReplay` — renew inside a 10s/10ms `Eventually`
      until the settled safe cursor (`tailSeq+1`) is published instead of sampling mid-settle.

## Phase 4 — QC round 1 repairs

- [x] T016 QC-001: `blockingSlotManager.ClaimSlot` no longer returns on `ctx.Done()`; `Release` is the
      only exit and is idempotent via `sync.Once`.
- [x] T017 QC-001: `requireIntakeReturnsWhileSlotManagerBlocked` registers `t.Cleanup(slots.Release)` so
      an aborted test cannot wedge the relay drain.
- [x] T018 QC-001: add `TestBlockingSlotManagerGateOnlyReturnsOnRelease` (50ms derived deadline stays
      blocked); mutation-verified that a best-effort inline claim fails the intake test with
      "blocked on slot allocation while the slot manager gate was held".
- [x] T019 QC-002: add `TestReaperGoroutineEvictsExpiredSessions` in `session_internal_test.go` driving
      the real reaper goroutine with a one-hour backdated record; mutation-verified that deleting the
      tick-branch reap fails it.
- [x] T020 QC-003: retry gate uses `sync.Once` `release()` plus a `t.Cleanup` registered after the
      dispatcher teardown; mutation-verified that an assertion failure while gated aborts in ~0.03s
      instead of hanging.

## Phase 3 — VERIFY

- [x] T011 `gofmt -l` and `go vet ./internal/actor/merge/... ./internal/mcpserver/...` clean.
- [x] T012 `go test -count=3` on the three targeted tests, then
      `go test -count=20 ./internal/actor/merge/... ./internal/mcpserver/...` green (twice
      consecutively, plus `GOMAXPROCS=1` targeted runs).
- [x] T013 `go run ./scripts/check-go-quality.go` green.
- [x] T014 Mutation check: an inline `ClaimSlot` inside the gated intake window fails with
      "blocked on slot allocation while the slot manager gate was held".
- [x] T015 Write `/.sofa/artifacts/summary.md` with the change summary and `-count=20` evidence.
- [x] T021 Re-run `go test -count=20 ./internal/actor/merge/... ./internal/mcpserver/...` and
      `go run ./scripts/check-go-quality.go` after the QC repairs.

## Phase 5 — QC round 2 repairs

- [x] T022 QC-004: `TestReaperGoroutineEvictsExpiredSessions` no longer re-reads `SessionCount()` after
      unlocking (a tick of the 20ms ticker could evict the backdated fixture first); the registration
      witness is `len(h.sessions)` captured inside the same `h.mu` critical section, and the only
      liveness assertion left is the bounded `require.Eventually(SessionCount()==0)` on the real ticker.
- [x] T023 QC-005: `TestBlockingSlotManagerGateOnlyReturnsOnRelease` runs on `testing/synctest`'s
      virtual clock — `synctest.Wait()` proves the claim is parked, virtual time is advanced past the
      50ms derived deadline (asserting `context.DeadlineExceeded` was observed), the claim must still be
      parked and the gate still armed, and only `Release` may complete it. No sub-second wall-clock
      budget remains. Mutation-verified: re-injecting the `ctx.Done()` escape fails deterministically.
- [x] T024 QC-006: `/.sofa/artifacts/summary.md` reports the reaper ticker test as costing tens of
      milliseconds per run (it waits for a real 20ms tick) instead of microseconds.
- [x] T025 Re-run `go test -count=20 ./internal/actor/merge/... ./internal/mcpserver/...` twice,
      `GOMAXPROCS=1` targeted repeats, and `go run ./scripts/check-go-quality.go` after the round-2
      repairs.
