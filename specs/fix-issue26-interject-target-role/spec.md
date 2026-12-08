# Spec: Interject target role (`worker` | `qc` | `both`, default `worker`)

Issue: #26 — `feat(node,cli,webui): support interject target role`.

## Problem

Every human interjection currently reaches only the Worker session. An operator cannot issue a
binding waiver or ruling straight to QC (for example to waive an environment-constrained QC
blocker) or hand the same instruction to both roles, because QC never drains the node
interjection queue.

## Requirements

### R1 — Target field across the stack

- `session.HumanInterjection` and `session.ConversationEntry` carry an optional `Target`.
- `node.EnqueueInterjectionReq`, `node.InterjectionRecord`, `node.DrainInterjectionsReq`,
  `node.BootstrapSessionContextReq` and `node.HasPendingInterjectionsReq` carry the target/role.
- Accepted values are exactly `worker`, `qc`, and `both`. Omitted/empty defaults to `worker`.
  Any other value is rejected:
  - node actor returns `session.ErrInvalidInterjectionTarget`;
  - REST returns HTTP `400`;
  - CLI exits with `2`;
  - MCP returns an invalid-params error.
- The REST surface exposes `POST /api/v1/runs/{run_id}/nodes/{node_id}/interject` in addition to the
  existing `/messages` and legacy `/diary-messages` routes.
- The WebUI board input on `NodeInlinePanel.vue` and `NodeInspectorDrawer.vue` has a compact
  `Worker` / `QC` / `Both` selector (default `Worker`) and renders a target badge on human board
  messages whose target is not `worker`.

### R2 — Independent delivery and consumption

- `worker`: delivered only to the Worker session (existing behaviour).
- `qc`: delivered only into the QC session prompt/context (pre-turn prompt merge and per-tool
  context). The Worker bootstrap, worker drain and worker reply gate never consume it.
- `both`: Worker and QC are tracked independently. A Worker drain must not remove the QC delivery
  obligation, and a QC drain must not remove the Worker one.
- Delivery is recorded on the persisted `InterjectionRecord` (`target`, `delivered_to`, derived
  status `PENDING` / `PARTIALLY_DRAINED` / `DRAINED` / `AWAITING_CONFIRMATION`).
- `CallerSource` is preserved unchanged for every target, so MCP-authored guidance keeps its
  `<mcp_agent_*>` fence in the Worker and QC prompts.

## Acceptance criteria

1. `NormalizeInterjectionTarget` accepts empty/`worker`/`qc`/`both` and rejects everything else with
   `session.ErrInvalidInterjectionTarget`.
2. Node actor: worker drain returns `worker` + `both` items; QC drain returns `qc` + `both` items;
   draining twice for one role is a no-op; the other role still receives a `both` item.
3. Node bootstrap (Worker role) never returns `qc`-only interjections and never counts them against
   the unreplied-human gate.
4. `LocalNodeControlPlane` mirrors the same role-scoped semantics, including restart persistence.
5. QC rounds drain with role `qc`; a `qc`/`both` interjection is injected into the QC prompt or tool
   context and a worker-only one never is.
6. REST, MCP and CLI validate/default the target; the WebUI posts the selected target and badges
   non-worker messages.
7. Unit tests cover all of the above; `go run ./scripts/check-go-quality.go`, `npm run typecheck`,
   `npx vitest run` and `npm run build` pass.
