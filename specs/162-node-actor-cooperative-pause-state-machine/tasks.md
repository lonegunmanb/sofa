# Tasks — Slice 162: NodeActor Cooperative Pause State Machine

Binding blueprint: `docs/stage10/162-node-actor-cooperative-pause-state-machine.md`
Parent design: `docs/stage10/cooperative-pause-design.md` (D6–D9, D16)

Legend: `[x]` done. Every **Red** task preceded its implementation (strict Red → Green → Refactor).

## Phase 1 — Red: failing tests first

- [x] T001 Create `internal/actor/node/pause_cooperative_test.go` (`package node_test`) with the 17
      blueprint §3.7 tests before touching production code.
- [x] T002 Add controllable test doubles in `internal/actor/node/node_test.go`:
      `fakeWorkerDispatcher.startEntered`/`startRelease` (park `StartNode` mid-dispatch) and
      `fakeSlotManager.claimHook` (injected after the claim is recorded, outside the fake mutex).
- [x] T003 Confirm Red: `go vet ./internal/actor/node/` fails with
      `resp.PausePending undefined (type *node.PauseNodeResp has no field or method PausePending)`.

## Phase 2 — Green: types and persisted state

- [x] T004 `PauseNodeReq` → `{Reason string; Force bool}`; add `PauseNodeResp.PausePending bool`
      (verbatim blueprint §3.1 JSON tags).
- [x] T005 Add `persistedNodeState.PausePending` immediately after `ManualPaused` (§3.1) and verify
      value-copy semantics through `clone()`.
- [x] T006 Do **not** extend `GetNodeStateResp` (§3.5) — `PausePending` stays internal.

## Phase 3 — Green: state machine

- [x] T007 Rewrite `NodeActor.PauseNode` per §3.2 priority order: terminal → `Force` (old immediate
      branch preserved verbatim, epoch bump + abort + lease release, `PausePending=false`) →
      non-forced `RUNNING` (`ManualPaused=false`, `PausePending=true`, keep `RUNNING` and lease, then
      best-effort `dispatcher.PauseNode` after unlock with the epoch read under the lock, respond
      `Paused:false, PausePending:true`) → `QUEUED_SLOT`/`PENDING` (old planned branch) → default
      (flag only). Side effects keep the old order: `UnregisterSlotRetryReminder` → `AbortNode` →
      `releaseSlotClaim` → `deliverPendingNodeEvents` → new `PauseNode` RPC.
- [x] T008 Add `case runner.StatusPaused` to `ReportNodeOutcome` plus the pre-switch guard
      (`StatusPaused` while not `RUNNING` → persist, release lease, `Accepted:false`, no event, never
      the `default` FAILED branch) and `PausePending=false` in every other outcome branch (§3.3).
- [x] T009 Extend the `PendingArbitrationDirective` cleanup condition with `StatusPaused` (§3.3b);
      the `Force` path deliberately does not clear it.
- [x] T010 Handle `PausePending` in `OnWorkerDead`: no requeue, epoch bump, release, `PAUSED` event,
      `Handled:true` (§3.4).
- [x] T011 Clear `PausePending` next to every `ManualPaused=false` site — `StartOrResume`,
      `AdvanceForRework`, `ResetForRerun`, `SubmitDecision`, `prepareHumanWakeLocked` — auditing all
      8 occurrences (§3.4).
- [x] T012 Add `pauseNodeFromPendingLocked` and the dispatch race guards (§3.4b): entry + re-lock
      guards in `dispatchCurrentEpoch` and the guard in `enterQueuedSlot`, all converting a pending
      pause into `PAUSED` with a `PAUSED` event and no `AbortNode` (no daemon task exists yet).

## Phase 4 — Green: two-line `RunActor` compilation adaptation

- [x] T013 `internal/actor/run/run_actor.go` `PauseRun` → `&node.PauseNodeReq{Force: mode == "immediate", Reason: req.Reason}`.
- [x] T014 `internal/actor/run/run_actor.go` `DeleteRun` → `&node.PauseNodeReq{Force: true, Reason: "delete_run"}`.
- [x] T015 Leave `PauseRunReq.Mode` untouched (slice 163 owns the API change) — no other
      `internal/actor/run/**` production change.

## Phase 5 — Green: existing test migration (§2, §3.6)

- [x] T016 `node_test.go`: 3 × `Mode:"immediate"` → `Force:true`; 2 × `Mode:"planned"` → field
      removed, source comments updated to the cooperative contract.
- [x] T017 `branch_local_fence_test.go`: `Mode:"immediate"` → `Force:true`.
- [x] T018 `run/real_node_wakeup_test.go`: both `PauseNodeReq` literals migrated.
- [x] T019 `run/run_test.go` `fakeNodeController.PauseNode`: read `req.Force`; non-forced `RUNNING`
      returns `Paused:false, PausePending:true` with the status unchanged; `QUEUED_SLOT`/`PENDING`
      still go `PAUSED`; `AbortedWorker: req.Force`.
- [x] T020 No `PauseRunReq{Mode: ...}` literal was altered — observed behaviour adjustments stayed
      inside the node fake.

## Phase 6 — Refactor & verification

- [x] T021 `gofmt -w internal/actor`.
- [x] T022 `go vet ./internal/actor/node/ ./internal/actor/run/` clean.
- [x] T023 `go test ./internal/actor/node/ -count=1` green (all 17 new tests included).
- [x] T024 `go test ./internal/actor/run/ -count=1` green.
- [x] T025 `go test ./... -count=1` green.
- [x] T026 `go run ./scripts/check-go-quality.go` passes.
- [x] T027 Forbidden-area diff check empty: `contracts/actors`, `internal/actor/gen/(merge|registry)`,
      `verification/tla`, `wontonsched` untouched; no reminder added to `NodeActor` (D9); no
      `RUNNING` node sets `ManualPaused` while `PausePending` (D7); slot-manager usage unchanged.
