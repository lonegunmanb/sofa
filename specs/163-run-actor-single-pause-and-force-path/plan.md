# Plan — Slice 163: `RunActor.PauseRun` single semantics and Pause Immediate force path

Binding blueprint: `docs/stage10/163-run-actor-single-pause-and-force-path.md`
Design source: `docs/stage10/cooperative-pause-design.md`

## 1. Touch list (blueprint §2)

| Op | Path | Change |
| :-: | :--- | :--- |
| Modify | `internal/actor/run/types.go` | `PauseRunReq{Reason, GraceSeconds, Immediate}` |
| Modify | `internal/actor/run/run_actor.go` | `persistedRunState.{PauseGraceDeadline, PausedAt}`; `PauseRun` rewrite; new `pauseWorkers` / `forcePauseMerges` helpers |
| Modify | `internal/server/handlers.go` | local `mode` decode → `Immediate` mapping (transitional) |
| Modify | `internal/server/mcp_write_port.go` | `Immediate: mode == "immediate"` |
| Modify | `internal/server/server_test.go` | `memBackend.PauseRun` records `runID:planned|immediate` |
| Modify | `internal/actor/run/*_test.go` | migrate every `Mode:` literal (blueprint §3.6) |
| Create | `internal/actor/run/pause_single_test.go` | 14 Tier 1 tests (blueprint §3.8) |

Untouched on purpose: `internal/cli/ops_cmd.go`, `internal/cli/apply_cmd.go`,
`internal/cli/cli_apply_test.go` (they talk HTTP `?mode=`, whose wire shape `166` owns),
`internal/uidemo/backend.go`, `internal/server/state_cache*.go` (pass-through only).

## 2. Design of the rewrite

`PauseRun` keeps the old lock/unlock rhythm (lock → load → validate → mutate → save → unlock → node
RPCs → merge RPCs → re-lock → settle → `syncOperatorAndEvents`):

1. Validate `Immediate`/`GraceSeconds` before touching state.
2. Under the lock: reject missing/deleting/terminal runs, set `ManualPaused`, stamp the pause session
   (`PauseGraceDeadline` per design D14, `PausedAt` for a new session), collect worker hosts where
   `isNodeSlotActive(rec.Status) && !hasIncompleteAfterChain(rec)`, collect merge hosts only when
   forced, decide `PAUSED` vs `PAUSING`, persist, unlock.
3. `pauseWorkers` sends `node.PauseNodeReq{Force: force, Reason: req.Reason}` to each collected host and
   folds the echoed epoch/status back through `updateNodeEpochFromRPC`.
4. `forcePauseMerges` reproduces the old `immediate` `CancelByRun` + non-`MERGED` candidate pruning so
   `165` can reuse it for grace expiry.
5. Re-lock and settle: forced → `PAUSED` + cleared deadline; non-forced → collapse `PAUSING` to
   `PAUSED` when `!hasInFlightExecution`, otherwise leave it to the node `PAUSED` event / reconcile
   convergence the blueprint pins (no behaviour change there).
6. `syncOperatorAndEvents` + response (`Paused` is true for both `PAUSING` and `PAUSED`).

## 3. TDD order

1. **Red** — add `internal/actor/run/pause_single_test.go` covering the 14 blueprint §3.8 cases; run it
   and confirm it fails for the expected reason (`req.Immediate` unknown field, `PauseGraceDeadline`
   absent, no `Force` propagation, `mode` validation still accepting `"bogus"`).
2. **Green** — `types.go` → `run_actor.go` → minimal compile adaptation in `internal/server`.
3. **Green** — migrate the 9 existing pause tests (`Mode:` literals) and `server_test.go`'s
   `memBackend`, then run the full package suites.
4. **Refactor** — `gofmt`, `go vet`, review for dead helpers; no behavioural drift.

## 4. Verification

```
gofmt -l internal        # empty
go vet ./...
go test ./internal/actor/run/... ./internal/server/... ./internal/mcpserver/... ./internal/cli/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

Formal-verification red line: `git diff --name-only HEAD` must not touch `contracts/actors`,
`internal/actor/gen/{merge,registry}`, `verification/tla`, `wontonsched`.

## 5. Risks

- Settling `PAUSING → PAUSED` optimistically: guarded by `hasInFlightExecution`, the same predicate
  every other convergence point uses, so a still-running worker keeps the Run `PAUSING`.
- `PausedAt` double-stamping on repeated pause: guarded by `prev != PAUSING && prev != PAUSED`.
- Transitional REST `mode` shim is deliberately minimal so `166` can delete it in one piece.
