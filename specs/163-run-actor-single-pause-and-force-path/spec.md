# Spec — Slice 163: `RunActor.PauseRun` 单一语义与 Pause Immediate 强制路径

Binding blueprint: `docs/stage10/163-run-actor-single-pause-and-force-path.md`
Parent design: `docs/stage10/cooperative-pause-design.md` (D1, D8, D9, D10, D13, D14, §4)
Prerequisite: slice `162` (`node.PauseNodeReq{Force}`, cooperative `NodeActor` pause).

## 1. Goal

Replace the `planned` / `immediate` pair of `RunActor.PauseRun` with a single cooperative pause
semantics plus an explicit `Immediate` force path:

- `run.PauseRunReq` loses `Mode`, gains `GraceSeconds *int` and `Immediate bool`.
- `PauseRun` always marks the Run `ManualPaused`, asks every in-flight worker host to hand in its
  work cooperatively (`node.PauseNodeReq{Force:false}`), and settles `PAUSING` → `PAUSED` as soon as
  nothing is in flight — without waiting for the next reconcile tick.
- `Immediate == true` reproduces the old `immediate` behaviour byte for byte: forced `PauseNode`
  (epoch bump, abort, lease release) plus `MergeController.CancelByRun` for merge hosts.
- `persistedRunState` records the pause session: `PauseGraceDeadline` (consumed by `165`) and
  `PausedAt` (consumed by `164`).

## 2. Functional requirements

- **FR-1** `PauseRunReq{Reason string; GraceSeconds *int; Immediate bool}` with JSON tags
  `reason`, `grace_seconds`, `immediate` (blueprint §3.1, verbatim).
- **FR-2** Input validation before any state access (verbatim messages):
  - `Immediate && GraceSeconds != nil` → `ErrCodeInvalidInput`,
    `immediate and grace_seconds are mutually exclusive`.
  - `GraceSeconds != nil && *GraceSeconds <= 0` → `ErrCodeInvalidInput`,
    `invalid grace_seconds %d (must be > 0)`.
- **FR-3** Rejection rules preserved: `!exists` → `ErrCodeNotFound`; `DELETING` and terminal statuses
  → `ErrCodeConflict` with the existing messages.
- **FR-4** Cooperative pause requests only reach worker hosts whose slot is active
  (`QUEUED_SLOT` / `RUNNING`) **and** whose own `after` chain is complete, so a host that is RUNNING
  in the Run projection only because its chain is unfinished is never asked to pause.
- **FR-5** Non-forced pause never cancels merge tickets (design D10); in-flight/enqueued tickets keep
  the Run in `PAUSING` until they settle.
- **FR-6** `Force` pauses merge hosts with `Reason == "pause:force"` and drops their non-`MERGED`
  `EnqueuedSources`/`MergeCandidates` entries, exactly as the old `immediate` path did.
- **FR-7** Status decision: `force || !hasInFlightExecution(&st)` → `PAUSED`, else `PAUSING`.
- **FR-8** After the RPC round-trip the Run re-locks and settles: forced → `PAUSED` with a cleared
  deadline; non-forced → `PAUSING` collapses to `PAUSED` (with a cleared deadline) when nothing is in
  flight any more, so a pause that only had `QUEUED_SLOT`/`PENDING` hosts does not wait a reconcile
  tick.
- **FR-9** Pause-session bookkeeping (design D14): `PauseGraceDeadline` is set from
  `opts.Clock()+grace_seconds`, overwritten by the newest call, cleared by a fresh non-grace pause and
  by the force path, and preserved when re-entering `PAUSING` without grace. `PausedAt` is recorded
  only when the Run was not already `PAUSING`/`PAUSED`.
- **FR-10** `PauseRun` stays idempotent: repeated calls on `PAUSING`/`PAUSED` neither error nor
  change the status, and `Pause Immediate` upgrades an in-progress cooperative pause.
- **FR-11** Compile-only adaptation outside `internal/actor/run`: `internal/server` keeps accepting
  the legacy `mode` wire text (query + body) and maps `mode == "immediate"` to `Immediate: true`;
  `internal/cli` keeps sending `?mode=`; REST/MCP/CLI rewrites belong to `166`.
- **FR-12** No other `RunActor` behaviour changes: `hasInFlightExecution`, `isNodeSlotActive`, the
  paused reconcile branch, the `node.StatusPaused` event branch and the after-chain
  `PAUSING → PAUSED` convergence stay untouched.

## 3. Out of scope

- `ResumeQueued` / queued resume (`164`), reconcile resend + grace expiry (`165`), REST/MCP/CLI/UI
  contract changes (`166`/`167`).
- `MergeController` / merge package changes, `contracts/actors/**`,
  `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`.

## 4. Acceptance

`go run ./scripts/check-go-quality.go` passes (gofmt + `go vet ./...` + `go test ./... -count=1`),
including the 14 new Tier 1 tests in `internal/actor/run/pause_single_test.go` and the migrated
existing pause tests (no test removed).

## 5. Deviation note (test migration only)

`TestRunActor_PauseAndPauseImmediateResumeAndDeferredDeleteCleanup` keeps its serial plan
(`w2` upstream `worker.w1`), so after a `PauseRun{}` only `w1` is in flight and its `node.StatusPaused`
hand-in settles the Run to `PAUSED` with `w2` still `PENDING`. The blueprint's interleaved variant
("`w1` handed in → still `PAUSING` because `w2` is in flight → `w2` handed in → `PAUSED`") is pinned
by `TestPauseRun_WaitsForEveryInFlightWorkerToHandIn`, which uses a parallel two-worker plan.
`internal/cli` is intentionally untouched: it only speaks HTTP `?mode=`, whose wire contract slice
`166` owns.
