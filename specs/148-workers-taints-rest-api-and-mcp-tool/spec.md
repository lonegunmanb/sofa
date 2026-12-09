# Feature Specification: Worker Taint REST API and MCP Write Tool

Feature branch: `148-workers-taints-rest-api-and-mcp-tool`
Blueprint: `docs/stage9/148-workers-taints-rest-api-and-mcp-tool.md`
Depends on: `145` (`ProcessRegistryActor.UpdateTaints`, `ProcessRecord.Taints`,
`PlacementRejections.Tainted`)

## Summary

Slice 148 exposes the worker taints that slice 145 taught `ProcessRegistryActor` to store on the
two operator control surfaces: the REST API and the MCP Streamable HTTP endpoint. Both surfaces
share one orchestration function, so validation, error mapping and the response envelope can never
drift apart.

Nothing in the CLI (`150`) or Web UI (`151`) is touched, and the generated registry actor is used
as-is: the write path is a thin protocol-level adapter over `ClientStub.UpdateTaints`.

## User Stories

### US1 — Read the taint view over REST and MCP (P1)

As an operator I can see each worker's taint set and the `tainted` placement-rejection counter, so
I can tell whether a machine is cordoned and why queued tasks are stuck.

- `GET /api/v1/workers` gains `WorkerView.taints` (`[]string`, normalized ascending, never `null`)
  and `PlacementRejectionsView.tainted` (`int`).
- `sofa://workers/capacity` reuses the very same view builder, so the MCP resource exposes the same
  fields with zero extra code.
- The `--ui-demo` in-memory worker lister projects demo taints and supports in-memory updates.

### US2 — Write taints atomically over REST (P1)

As an operator I can replace, add or remove a worker's taints, so that cordoning a machine is one
HTTP call.

- `PUT /api/v1/workers/{process_id}/taints` with `{"taints": [...]}` replaces the set.
  - A missing `taints` field (`{}`) or an explicit `null` is a `400 Bad Request`.
  - `{"taints": []}` clears the set and returns `200 OK`.
  - Unknown JSON fields and bodies over `64 KiB` are rejected.
- `PATCH /api/v1/workers/{process_id}/taints` with `{"add": [...], "remove": [...]}` combines
  atomically; a token may not appear in both operands (`400`).
  - `{}` is an idempotent no-op: `200 OK` with the current snapshot, no write, no event.
- Response envelope `WorkerTaintsResponse`: `process_id`, `status`, `taints`, `previous_taints`,
  `active_slots`, `max_concurrency`, `drained` where
  `drained = status != "DEAD" && active_slots == 0 && len(taints) > 0`.
- Status codes: invalid token / `> 64` entries / missing `taints` / `add ∩ remove != ∅` /
  empty `process_id` → `400`; unknown `process_id` → `404; DEAD` → `409`; no registry or a registry
  that does not implement the write boundary → `503`.
- The write endpoints live under the authenticated `/api/v1` group, so they inherit bearer auth
  (`401`) and the origin anti-CSRF middleware (`403`).

### US3 — Write taints over MCP (P1)

As an authenticated MCP client I can cordon a worker with the twelfth control-plane write tool,
so an automation agent never needs to drop down to raw HTTP.

- `sofa_update_worker_taints` is always advertised with
  `{process_id, mode: "add"|"remove"|"set", taints?: string[]}` and
  `readOnlyHint=false`, `idempotentHint=true`.
- `process_id` blank, `mode` outside the enum, or `add`/`remove` with zero `taints` →
  JSON-RPC `-32602 InvalidParams`.
- `mode="set"` with omitted or empty `taints` clears the set.
- The tool delegates to the same `internal/server` orchestration as REST; business `404`/`409`
  surface as readable `IsError` tool results, not protocol errors.

## Functional Requirements

- FR-1: `WorkerView.Taints` is always non-nil; empty serializes as `[]`.
- FR-2: the server validates the request before calling the actor: token grammar,
  `<= MaxTaintsPerEntity`, mode enum and `add ∩ remove == ∅`.
- FR-3: the REST handlers and `MCPUpdateWorkerTaints` share `updateWorkerTaints`.
- FR-4: the optional write boundary is a separate interface (`WorkerTaintUpdater`) so existing
  read-only `WorkerLister` test doubles keep compiling.
- FR-5: an empty PATCH writes nothing and publishes nothing.
- FR-6: `internal/uidemo` implements both `ListProcesses` and `UpdateTaints`, with a mutex-guarded
  in-memory taint map seeded with a demo taint.

## Out of Scope

- CLI (`sofa workers taint/untaint/wait-idle`, slice 150).
- Web UI (`WorkersView.vue`, slice 151).
- Event fan-out (slice 149) — slice 145 already publishes them.
