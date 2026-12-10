# Spec — Slice 165: `PAUSING` reconcile resend and `pause_grace` expiry force termination

Binding blueprint: `docs/stage10/165-run-actor-pausing-resend-and-grace-force.md`
Parent design: `docs/stage10/cooperative-pause-design.md` (D8, D9, D16, §4)
Prerequisites: slice `163` (`PauseGraceDeadline`, `forcePauseMerges`), slice `164` (queued resume).

## 1. Goal

Make a cooperative pause self-healing and bounded:

- While the run is `PAUSING`, every `Reconcile` tick re-sends a **non-forced** `PauseNode`
  (`Reason == "pause_resend"`) to each worker node that is genuinely in flight (`QUEUED_SLOT` or
  `RUNNING` and holding no incomplete `after` chain). The re-send covers a daemon restart, a lost
  packet and a `PauseRun` RPC that failed (the initial call ignores errors), so a run can never be
  stranded in `PAUSING` forever.
- When `PauseGraceDeadline` is set and has expired (`!now.Before(deadline)`), the same tick
  **force-terminates** every straggler: `PauseNode{Force: true, Reason: "pause_grace_expired"}` for
  in-flight workers and `MergeController.CancelByRun` (`Reason: "pause:grace_expired"`) for merge
  hosts, mirroring the slice-163 `Pause Immediate` force path. The run then converges to `PAUSED`
  in the same save and the deadline is cleared (single-shot).
- No new `NodeActor` reminder and no independent `RunActor` timer: the existing reconcile reminder
  (`DefaultReconcileInterval = 5s`) is the only clock (design D9/D16).

## 2. Functional requirements

- **FR-1** `reconcilePlanResult` gains a `pausingTick pausingTickActions` field; the planning pass
  only computes intents and never issues a Node/Merge RPC while `a.mu` is held.
- **FR-2** `pausingTickActions` is `{force bool; resendNodes []string; forceNodes []string;
  forceMerges []cancelMergeAction}` (blueprint §3.2).
- **FR-3** `pausingTickActionsLocked(st)` is a pure, lock-held computation:
  - returns the zero value unless `st.Status == RunStatusPausing`;
  - collects every `Kind == "worker" && isNodeSlotActive(rec.Status) && !hasIncompleteAfterChain(rec)`
    canonical address, sorted;
  - if `PauseGraceDeadline` is non-zero and `!Clock().Before(deadline)` it sets `force = true`,
    fills `forceNodes` with that same set and `forceMerges` with every `merge` record whose
    `RepoURL`/`TargetBranch` are non-empty (`req.Reason = "pause:grace_expired"`), then clears
    `PauseGraceDeadline` and sets `st.Status = RunStatusPaused`;
  - otherwise it only fills `resendNodes` (including `QUEUED_SLOT`, so a queue-parked node whose
    first `PauseNode` failed is retried).
- **FR-4** The computation runs inside the paused branch of `planReconcileActionsLocked`, **after**
  the `allDAGNodesSucceeded` return and the `!hasInFlightExecution && st.Status != PAUSED` settle,
  and only while `st.Status` is still `RunStatusPausing`. The force path also sets
  `res.mutated = true; res.statusChanged = true` so `Reconcile` persists the convergence (otherwise
  the status flip is lost with the local snapshot).
- **FR-5** `executePausingTickActions(ctx, st, tick)` runs **after** `a.mu` is released (next to
  `releaseAfterSlotLeases`): force path → `pauseWorkers(..., force=true, "pause_grace_expired")` +
  `forcePauseMerges(tick.forceMerges)`; resend path → `pauseWorkers(..., force=false, "pause_resend")`.
  Node RPC errors are ignored; every successful response feeds `updateNodeEpochFromRPC`.
- **FR-6** After the force path the executor re-locks, reloads the latest state and calls
  `syncOperatorAndEvents` with it (the planned snapshot still shows the pre-kill `RUNNING` records
  because `updateNodeEpochFromRPC` writes storage only); the reloaded state is returned so the
  pass' own later publish also sees post-kill records.
- **FR-7** The forced convergence cooperates with slice `164`: with `ResumeQueued` set, the existing
  planner wake (`PAUSED && ResumeQueued → a.reconcileWake = true`) replays the pass and the
  loop-top reducer resumes the run. This slice adds no resume code and must not call `ResumeRun`.
- **FR-8** Untouched: `hasInFlightExecution`, running `action`/`after` steps (never terminated, even
  on the force path), `internal/actor/{node,merge,registry}/**`, `contracts/actors/**`,
  `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`, `wontonsched/**`.

## 3. Out of scope

- REST/MCP/CLI/UI `mode` removal and `grace_seconds`/`immediate` surfaces (`166`/`167`).
- Cancelling *queued* merge tickets on a cooperative pause (design D10) and any TLA+ change.

## 4. Acceptance

`go run ./scripts/check-go-quality.go` passes (gofmt + `go vet ./...` + `go test ./... -count=1`),
including the new Tier 1 suite `internal/actor/run/pause_grace_test.go` which pins all 13 blueprint
§3.6 cases, and no pre-existing test is deleted or weakened.
