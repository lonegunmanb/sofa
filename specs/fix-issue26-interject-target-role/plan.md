# Plan: Interject target role (Issue #26)

## Architecture

One shared vocabulary lives in `internal/session` and every layer reuses it:

- `InterjectionTargetWorker` / `InterjectionTargetQC` / `InterjectionTargetBoth`
- `NormalizeInterjectionTarget(raw) (string, error)` — empty → `worker`, else reject with
  `ErrInvalidInterjectionTarget`
- `InterjectionDeliveryRoles(target)` / `InterjectionTargetIncludesRole(target, role)`
- `FilterConversationForRole(entries, role)` — hides a human message from the role it does not target

The target is persisted twice: on the FIFO payload (`HumanInterjection.Target`) and on the audit
record (`InterjectionRecord.Target` + `DeliveredTo []string`). `DeliveredTo` is the independent
consumption ledger: the node actor keeps a `both` item queued until every target role has drained it,
and recomputes `InterjectionRecord.Status` (`PENDING` → `PARTIALLY_DRAINED` → `DRAINED` /
`AWAITING_CONFIRMATION`).

### Node actor

`drainInterjectionsLocked(state, role, now)` becomes role-aware. `DrainInterjections`,
`BootstrapSessionContext` (Worker role by default) and `HasPendingInterjections` pass the requested
role; bootstrap also filters the replayed conversation. A `qc`-only message on a `WAITING_HUMAN`
node is recorded but never answers the pending card or resumes the node: QC guidance cannot resolve
a human gate.

### Worker runner

- `NodeControlPlane` gains `DrainInterjectionsForRole(ctx, role)`; `DrainInterjections` keeps its
  Worker semantics for existing callers.
- `RemoteNodeControlPlane` forwards the role in `DrainInterjectionsReq.Role`.
- `LocalNodeControlPlane` persists `InterjectionDelivered map[string][]string` so role delivery
  survives a restart, and only counts Worker-visible messages against the reply gate.
- `runQCRound` passes a role-scoped `session.ControlHooks` implementation (embedding
  `session.NoopControlHooks`) to `session.RunQCPhase`, so the existing gate controller drains `qc`
  interjections before the first QC turn and before every QC tool call.

## Files

| Layer | Files |
|-------|-------|
| Domain | `internal/session/diary.go` |
| Actor | `internal/actor/node/{types.go,actor.go,control_plane_client.go}` |
| Worker | `internal/worker/runner/{types.go,worker_runner.go}` |
| Demo | `internal/uidemo/backend.go` |
| REST | `internal/server/{server.go,handlers.go}` |
| MCP | `internal/mcpserver/tools_write.go`, `internal/mcpserver/types.go`, `internal/server/mcp_write_port.go` |
| CLI | `internal/cli/ops_cmd.go` |
| Web | `web/src/api/{types.ts,client.ts}`, `web/src/components/NodeInlinePanel.vue`, `web/src/components/NodeInspectorDrawer.vue` |
| Tests | node actor, runner local control plane, server, CLI, MCP, session, Vitest specs |

## Testing strategy

Red → Green → Refactor per tier:

1. `internal/session` target normalization unit test.
2. `internal/actor/node` role-scoped drain, bootstrap, validation and `WAITING_HUMAN` guard tests.
3. `internal/worker/runner` `LocalNodeControlPlane` role delivery + restart persistence test and a
   QC role-hooks injection test.
4. `internal/server`, `internal/cli`, `internal/mcpserver` request/validation tests.
5. `web/src/components/NodeInlinePanel.spec.ts` selector default, forwarded target, badge rendering.
6. Full gates: `go run ./scripts/check-go-quality.go`, `npm run typecheck`, `npx vitest run`,
   `npm run build`.

## Constraints

- No changes to suspended Stage 7 Track A (`082`–`093`) IM types.
- No proto change: the harness `RunTurn` stream is untouched; targeting happens entirely on the
  node/interjection plane.
