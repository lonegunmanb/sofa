# Issue #158 — Force-Succeed FAILED Worker Node from Checkpoint

## Summary

Allow an operator (human via REST/WebUI or MCP agent via MCP/CLI) to force-accept a
`FAILED` worker node's latest valid checkpoint commit as `SUCCEEDED`, promoting that
checkpoint commit to the node's authoritative shared `work_branch` so downstream
`worker`, `merge`, and `preserve` nodes execute transparently.

## Eligibility & Safety Guards

1. Only a `FAILED` worker node with a valid persisted checkpoint can be force-accepted.
2. Active / non-failed statuses (`RUNNING`, `PAUSING`, `PENDING`, `QUEUED_SLOT`,
   `PAUSED`, etc.) are refused with HTTP `409` (`ErrCodeConflict`).
3. Already-`SUCCEEDED` nodes return an idempotent success response without re-promoting.
4. Missing or corrupt checkpoints are refused with `409` `NO_CHECKPOINT`.
5. Gatekeeper verification guard: when the latest checkpoint has not passed gatekeeper
   verification and `allow_unverified_gatekeeper` is not `true`, refuse with `409`
   `GATEKEEPER_UNVERIFIED`, explaining the risk and the opt-in flag.
6. Global system pause (`#149`): refuse with `409` `SYSTEM_PAUSED` consistently with
   `ResumeFailedNode` / `ResumeRun`.
7. Non-worker node kinds are refused with `409`.
8. Audit fields recorded on node state: `force_accepted: true`,
   `force_accept_reason`, `force_accept_source` (`human` / `mcp`; REST callers, including the CLI, record `human`),
   plus an auditable event in the node/run event stream.

## Atomic Promotion → SUCCEEDED → Downstream Handoff

1. Resolve the node's latest valid `COMPLETE` checkpoint record from the blob store.
2. Promote the checkpoint commit (`FinalSHA`/`CommitSHA`) to the node's authoritative
   shared `work_branch` matching the exact output branch / artifact index shape of a
   normal QC `pass`.
3. Transition node to `SUCCEEDED` with `force_accepted: true`, clear the failure error.
4. Transition the owning `Run` from `FAILED` to `RUNNING` without disturbing sibling
   `SUCCEEDED` nodes.
5. Sync `OperatorActor` index, invalidate the server run state cache, broadcast
   WebSocket `node_status` + `run_status` events.
6. Trigger `RunActor` reconcile so downstream `PENDING` nodes immediately wake and
   execute on the promoted `work_branch`.

## Surfaces

- **REST**: `POST /api/v1/runs/{run_id}/nodes/{node_addr}/force-succeed`
  body `{ "reason": "...", "allow_unverified_gatekeeper": false }`
  response `{ "succeeded": true, "force_accepted": true, "run_id", "node_addr",
  "status": "SUCCEEDED", "work_branch", "commit_sha", "awakened_downstream": [...] }`.
- **CLI**: `sofa nodes force-succeed <run_id> <node_addr> --reason "..." [--allow-unverified-gatekeeper]`.
- **MCP**: `sofa_force_succeed_node` with high-impact `ToolAnnotations`.
- **WebUI**: `NodeInlinePanel` shows **Approve & Mark Succeeded** for `FAILED` worker
  nodes with a valid checkpoint, opens a confirmation modal showing checkpoint SHA,
  gatekeeper status, risk checkbox when unverified, and audit reason input; on confirm
  updates the node/DAG live to `SUCCEEDED`.

## Tests

- Real E2E DAG: `worker_a` fails with valid checkpoint → downstream `worker_b`/`preserve`
  `PENDING` → `ForceSucceedNode` → checkpoint promoted to `work_branch`, node
  `SUCCEEDED` + `force_accepted: true` + audit trail, Run `RUNNING`, downstream receives
  promoted branch and completes Run to `SUCCEEDED`.
- Guard matrix: active node `409`, `NO_CHECKPOINT` `409`, `GATEKEEPER_UNVERIFIED` `409`
  vs `allow_unverified_gatekeeper: true`, already-`SUCCEEDED` idempotency,
  `SYSTEM_PAUSED` `409`.
- REST, MCP, CLI, and Vue 3 Vitest tests.
