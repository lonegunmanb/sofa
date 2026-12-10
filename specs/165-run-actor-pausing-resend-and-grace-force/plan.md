# Plan — Slice 165: `PAUSING` reconcile resend and `pause_grace` expiry force termination

Binding blueprint: `docs/stage10/165-run-actor-pausing-resend-and-grace-force.md`
Design source: `docs/stage10/cooperative-pause-design.md` (D8, D9, D16, §4)

## 1. Touch list (blueprint §2)

| Op | Path | Change |
| :-: | :--- | :--- |
| Modify | `internal/actor/run/run_actor.go` | `reconcilePlanResult.pausingTick`; `pausingTickActions` type; `pausingTickActionsLocked`; `executePausingTickActions`; paused-branch wiring; post-unlock execution next to `releaseAfterSlotLeases` |
| Create | `internal/actor/run/pause_grace_test.go` | 13 Tier 1 tests (blueprint §3.6) |

Deliberately untouched: `internal/actor/{node,merge,registry}/**`, `hasInFlightExecution`,
`contracts/actors/**`, `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`,
`wontonsched/**`.

## 2. Design

### 2.1 Tick computation (lock held, pure)

```
pausingTickActionsLocked(st):
  if st.Status != PAUSING: return zero
  active := sorted addresses with kind=="worker" && isNodeSlotActive(status) && !hasIncompleteAfterChain
  if deadline set && !now.Before(deadline):
      force = true; forceNodes = active
      forceMerges = merge records with repo_url+target_branch, req.Reason="pause:grace_expired"
      st.PauseGraceDeadline = zero; st.Status = PAUSED
      return
  resendNodes = active
```

The planner stores the result in `res.pausingTick` and sets `mutated`/`statusChanged` only on force.

### 2.2 Execution (lock released)

```
executePausingTickActions(st, tick):
  force: pauseWorkers(forceNodes, force=true, "pause_grace_expired"); forcePauseMerges(forceMerges)
  else:  pauseWorkers(resendNodes, force=false, "pause_resend")
  if force: reload state; syncOperatorAndEvents(reloaded); return reloaded
  return st
```

`pauseWorkers` is the slice-163 helper shared with `PauseRun`; `forcePauseMerges` is reused
verbatim (it already drops non-`MERGED` `EnqueuedSources`/`MergeCandidates`). Executing here, right
after `releaseAfterSlotLeases`, keeps every Node/Merge RPC outside `a.mu` and lets the pass' own
publish see the reloaded records.

### 2.3 Why a reload after force

`updateNodeEpochFromRPC` writes storage only; the in-memory snapshot the planner produced still has
the pre-kill `RUNNING` node records. Publishing that snapshot would project a `PAUSED` run whose
nodes look alive, so the forced path explicitly reloads and re-syncs.

### 2.4 Queued-resume hand-over (no new code)

The planner's existing `st.Status == PAUSED && st.ResumeQueued → a.reconcileWake = true` (slice
164) replays the loop; the loop-top reducer resumes the run. The force path therefore needs no
resume logic of its own.

## 3. TDD order

1. **Red** — author `internal/actor/run/pause_grace_test.go` with the 13 blueprint §3.6 tests; the
   resend / grace-expiry expectations fail against the current reconcile (no tick at all).
2. **Green** — add the type + field, the pure computation, the paused-branch wiring, and the
   post-unlock executor.
3. **Refactor** — `gofmt`, `go vet`, keep the planner RPC-free and the lock rhythm unchanged;
   verify the late `action` result still settles without panic.

## 4. Verification

```
gofmt -l internal        # empty
go vet ./...
go test ./internal/actor/run/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

Formal-verification red line: `git diff --name-only HEAD` must not touch `contracts/actors`,
`internal/actor/gen/{merge,registry}`, `verification/tla`, `wontonsched`.

## 5. Risks

- Lost persistence: the force tick flips `Status`/`PauseGraceDeadline`, so it must set both
  `mutated` and `statusChanged` or `saveStateLocked` is skipped.
- Lock inversion: the tick computation is pure; every RPC stays in the post-unlock executor.
- Repeated force: the deadline is cleared in the same save and the run converges to `PAUSED`, whose
  top-level early return stops further ticks.
- Host starvation: a host with an incomplete `after` chain is excluded from both resend and force,
  so a running `action` is never aborted; its callback settles through the existing path.
