# Tasks: Interject target role (Issue #26)

Every task below is complete (`[x]`). Red tasks (failing test first) always precede the Green task
that makes them pass, per the workspace TDD rules.

## Phase 1 — Session vocabulary (Red → Green)

- [x] T001 Red: `internal/session/interjection_target_test.go` — normalize empty/`worker`/`qc`/`both`,
      reject `team` with `ErrInvalidInterjectionTarget`, assert `InterjectionDeliveryRoles` and
      `InterjectionTargetIncludesRole`, and assert `FilterConversationForRole` hides a Worker-only
      message from the QC role.
- [x] T002 Green: `internal/session/diary.go` — `HumanInterjection.Target`,
      `ConversationEntry.Target`, the target constants, `NormalizeInterjectionTarget`,
      `InterjectionDeliveryRoles`, `InterjectionTargetIncludesRole`,
      `InterjectionTargetsFullyDelivered` and `FilterConversationForRole`.

## Phase 2 — Node actor (Red → Green)

- [x] T003 Red: `internal/actor/node/interjection_target_test.go` — role-scoped drain
      (`worker` vs `qc`), `both` staying queued until both roles drain it, idempotent re-drain,
      `BootstrapSessionContext` role filtering, `HasPendingInterjections` role scoping, invalid
      target rejection and the `WAITING_HUMAN` QC-only guard.
- [x] T004 Green: `internal/actor/node/types.go` — `EnqueueInterjectionReq.Target`,
      `InterjectionRecord.Target/DeliveredTo`, `InterjectionStatusPartiallyDrained`,
      `DrainInterjectionsReq.Role`, `HasPendingInterjectionsReq.Role`,
      `BootstrapSessionContextReq.Role`, `EnqueueInterjectionResp.Target`.
- [x] T005 Green: `internal/actor/node/actor.go` — target-aware enqueue, role-aware
      `drainInterjectionsLocked` with the `DeliveredTo` ledger, QC-only guard on reply-gate
      arming / card answering / auto-resume, and role plumbing through
      `DrainInterjections`, `HasPendingInterjections` and `BootstrapSessionContext`.
- [x] T006 Green: `internal/actor/node/control_plane_client.go` — `DrainInterjectionsForRole`
      forwarding the role; `DrainInterjections` keeps Worker semantics.

## Phase 3 — Worker runner (Red → Green)

- [x] T007 Red: `internal/worker/runner/runner_test.go` — QC prompts carry `qc`/`both`
      interjections but never a worker-only one (updated
      `TestWorkerRunnerQCExhaustionRecoveryRestoresLedgerAndFreshQuota`,
      `TestWorkerRunnerBoardDecisionsReachNegotiationAndQCPromptsReadOnly`,
      `TestWorkerRunnerQCPromptIncludesBoardMessagesPostedAfterBootstrap`); new
      `TestLocalNodeControlPlaneInterjectionTargetsAreDeliveredPerRole` covers per-role delivery,
      re-drain idempotence, restart persistence via `StatePath` and invalid-role rejection.
- [x] T008 Green: `internal/worker/runner/types.go` — `NodeControlPlane.DrainInterjectionsForRole`,
      `LocalNodeControlPlane` per-role `interjectionDelivered` ledger (persisted), role-scoped
      `appendTimelineEntryWithTargetLocked` / bootstrap / `HasPendingInterjections`,
      `PostHumanBoardMessageWithTarget`, uuid assignment on enqueue and ledger reset when a reused
      id is re-enqueued.
- [x] T009 Green: `internal/worker/runner/worker_runner.go` — `qcControlHooks` wired into
      `session.RunQCPhase`, and the QC board conversation filtered by role.
- [x] T010 Green: `internal/session/runner.go` + `internal/session/gates.go` — QC-aware
      pre-turn prompt merge wording and `SuppressHumanBoardGate` so QC guidance can never arm the
      unreplied-board gate or the human-pause gate.
- [x] T011 Green: `internal/worker/daemon/daemon_test.go` — test stub implements the new interface
      method.

## Phase 4 — REST / MCP / CLI / uidemo

- [x] T012 Green: `internal/server/server.go` — `POST /api/v1/runs/{run_id}/nodes/{node_id}/interject`
      alias.
- [x] T013 Green: `internal/server/handlers.go` — normalize the target, map
      `ErrInvalidInterjectionTarget` to HTTP `400`, echo the canonical target.
- [x] T014 Green: `internal/server/mcp_write_port.go`, `internal/mcpserver/types.go`,
      `internal/mcpserver/tools_write.go` — `target` on the MCP post-message input/result with
      invalid-params rejection.
- [x] T015 Green: `internal/cli/ops_cmd.go` — `sofa interject --target` with usage-error exit `2` on
      an unknown role.
- [x] T016 Green: `internal/uidemo/backend.go` — normalize and propagate the target in the demo
      backend.

## Phase 5 — WebUI (Red → Green)

- [x] T017 Red: `web/src/components/NodeInlinePanel.spec.ts` — selector defaults to `worker`,
      an explicit `qc` target is forwarded to `postBoardMessage`, and a non-worker human message
      renders the target badge.
- [x] T018 Red: `web/src/__tests__/interject-target.spec.ts` — the drawer selector defaults to
      `worker`, posts the selected `both` target (wire body + action-status echo) and badges only
      the non-worker human message.
- [x] T019 Green: `web/src/api/types.ts` — `InterjectTarget`, `BoardMessagePayload.target`,
      `BoardMessageResponse.target`, `ConversationEntry.target`.
- [x] T020 Green: `web/src/api/client.ts` — `postBoardMessage(..., target)`; the default `worker`
      target is omitted from the wire body so the pre-target request shape is preserved.
- [x] T021 Green: `web/src/components/NodeInlinePanel.vue` — `Worker`/`QC`/`Both` selector
      (`inline-interject-target`) and a `qc only` / `both only` badge on non-worker human bubbles.
- [x] T022 Green: `web/src/components/NodeInspectorDrawer.vue` — `Worker`/`QC`/`Both` selector
      (`interject-target`), `target=` in the queued action status, and the `qc only` / `both only`
      board badge.

## Phase 6 — Verification

- [x] T023 `go build ./...` and `go test ./... -count=1` pass.
- [x] T024 `go run ./scripts/check-go-quality.go` passes.
- [x] T025 `npm run typecheck`, `npx vitest run` (549 tests) and `npm run build` pass in `web/`.
- [x] T026 No suspended Stage 7 Track A (`082`–`093`) IM type or proto touched.
