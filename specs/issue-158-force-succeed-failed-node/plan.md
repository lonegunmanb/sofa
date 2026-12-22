# Issue #158 — Implementation Plan

## Approach

Mirror Issue #157 (`ResumeFailedNode`) architecture across domain, REST, CLI, MCP, and
WebUI, replacing checkpoint resume with checkpoint promotion.

## Domain Layer (`internal/actor/run`)

1. `types.go`: add `ErrCodeGatekeeperUnverified`, `ForceSucceedNodeReq`,
   `ForceSucceedNodeResp`, `DecodeForceSucceedNodeError`, and wire the method into
   client interfaces/stubs/direct/dapr clients.
2. `force_succeed.go` (to keep `run_actor.go` manageable and satisfy `funlen <= 80` /
   `gocognit <= 30`):
   - `RunActor.ForceSucceedNode` entry point with guards (pause gate, run state,
     idempotent `SUCCEEDED`, `FAILED`-only, worker kind).
   - Reuse checkpoint lookup/validation equivalence from Issue #157.
   - Gatekeeper-verification resolution: inspect the latest checkpoint (and persisted
     checkpoint/node evidence) for gatekeeper pass; missing/absent evidence = unverified.
   - Promote checkpoint commit to shared `sofa/work/<run>/<node>` work branch using the
     `work_promotion.go` ledger so downstream publication barriers are satisfied.
   - Persist `SUCCEEDED`, `ForceAccepted`, `ForceAcceptReason`, `ForceAcceptSource`,
     clear `ErrorMessage`, transition Run `FAILED -> RUNNING`, sync operator/events,
     broadcast node/run status, reconcile/wake downstream, return
     `awakened_downstream`.

## Server / REST (`internal/server`)

- Route `POST /api/v1/runs/{run_id}/nodes/{node_id}/force-succeed`.
- Handler decode body, call `Backend.ForceSucceedNode` (or equivalent), map errors via
  `decodeRunBackendError` (`409` codes), record audit board entry if applicable,
  invalidate run cache in `CachingBackend`, Dapr/MCP port method.

## MCP (`internal/mcpserver`, `internal/server/mcp_write_port.go`)

- Add `ToolForceSucceedNode = "sofa_force_succeed_node"` with high-impact
  `ToolAnnotations`, query/result types, handler, and service interface method.

## CLI (`internal/cli/ops_cmd.go`)

- Add `sofa nodes force-succeed <run_id> <node_addr> --reason ... [--allow-unverified-gatekeeper]`.

## WebUI (`web/src`)

- `api/client.ts` + `api/types.ts`: `forceSucceedNode` method and response type.
- `NodeInlinePanel.vue`: button + confirmation modal (checkpoint SHA, gatekeeper status,
  risk checkbox when unverified, audit reason), emit live node update to `SUCCEEDED`.
- Vitest specs.

## Tests

Red-first TDD per constitution:
- `internal/actor/run` E2E and guard matrix tests.
- `internal/server` REST tests.
- `internal/mcpserver` tool tests.
- `internal/cli` tests.
- `web/src` Vitest tests.
