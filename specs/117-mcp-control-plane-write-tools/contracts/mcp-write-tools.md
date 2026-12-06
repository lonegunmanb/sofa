# Contract: MCP Control-Plane Write Tools

Mount: `POST /mcp` (Streamable HTTP, official `go-sdk/mcp`). All tools require the `116` bearer
authentication and per-method `Origin` gate.

## 1. Tool catalog (eleven write tools)

| Tool | Input | Output | Annotations |
| --- | --- | --- | --- |
| `sofa_mint_plan_upload` | `namespace?` | `{upload_url, run_id, expires_at}` | `readOnly=false`, `openWorld=true` |
| `sofa_fork_run` | `run_id`, `vars?` | `{run_id, namespace, status, plan_sha256}` | `readOnly=false` |
| `sofa_pause_run` | `run_id`, `mode?` (`planned`\|`immediate`) | `{run_id, status}` | `readOnly=false`, `idempotent=true` |
| `sofa_resume_run` | `run_id` | `{run_id, status}` | `readOnly=false`, `idempotent=true` |
| `sofa_delete_run` | `run_id` | `{run_id, status}` | `readOnly=false`, `destructive=true` |
| `sofa_rerun_node` | `run_id`, `node_addr` | `{run_id, node_addr, status}` | `readOnly=false` |
| `sofa_diverge_node` | `run_id`, `node_addr`, `override_mode?` (`merge`\|`replace`), `hcl_override?`, `base_mode?` (`base`\|`work_head`) | `{run_id, parent_run_id, diverged_from_node, base_mode, namespace, status}` | `readOnly=false` |
| `sofa_post_board_message` | `run_id`, `node_addr`, `message`, `wait_for_confirmation?` | `{id, status, epoch, auto_resumed}` | `readOnly=false` |
| `sofa_respond_decision` | `run_id`, `card_id`, `node_addr?`, `selected_option?`, `answer_text?`, `answers?` | `{run_id, node_addr, target, payload}` | `readOnly=false` |
| `sofa_upsert_vars` | `scope`, `namespace?`, `entries[]` | `{scope, namespace, names}` | `readOnly=false` |
| `sofa_delete_var` | `scope`, `namespace?`, `name` | `{scope, namespace, names}` | `readOnly=false`, `destructive=true` |

`sofa_diverge_node.base_mode` MUST NOT accept `original_base`.

## 2. JSON-RPC error contract

### `-32024 Forbidden`

```json
{
  "jsonrpc": "2.0",
  "id": 7,
  "error": {
    "code": -32024,
    "message": "sensitive variable \"db_pass\" cannot be written over MCP",
    "data": { "scope": "namespace", "name": "db_pass" }
  }
}
```

Emitted by: `sofa_fork_run` (sensitive override), `sofa_upsert_vars` (`sensitive: true` entry or a
name already sensitive in `global`/`namespace`), `sofa_delete_var` (name sensitive in either tier).

### `-32025 ResourceExhausted`

```json
{
  "jsonrpc": "2.0",
  "id": 9,
  "error": {
    "code": -32025,
    "message": "mcp fuse mcp_lineage_depth exceeded (max 2, current 3)",
    "data": { "error": "...", "limit": "mcp_lineage_depth", "max": 2, "current": 3 }
  }
}
```

Emitted by: `sofa_mint_plan_upload` (`nextDepth=1`), `sofa_fork_run` and `sofa_diverge_node`
(`nextDepth = parent + 1`).

### Guidance error (not a protocol error)

`sofa_post_board_message` against a `WAITING_HUMAN` node holding a pending decision card returns a
tool error naming `sofa_respond_decision`; it is a normal actionable error, not `-32024`.

## 3. Caller provenance

Every write that records provenance uses
`session.CallerSource{Kind: session.CallerKindMCP, ClientName: <handshake clientInfo.name>}.Normalize()`:

- `sofa_post_board_message` → `HumanInterjection.Source` + `ConversationEntry.Source`
- `sofa_respond_decision` → `DecisionCard.Source` + `DecisionResolution entry.Source`
- `sofa_fork_run` / `sofa_diverge_node` → `StartRunReq.CreatedBy` and `MCPLineageDepth = parent+1`

## 4. Import contract

`internal/mcpserver` MUST NOT import `internal/server`. The write port is consumer-owned:

```go
type Service interface {
    // … 10 read methods from slice 116 …
    MCPMintPlanUpload(ctx context.Context, q MintUploadQuery) (*MintUploadResult, error)
    MCPForkRun(ctx context.Context, q ForkRunQuery) (*ForkRunResult, error)
    MCPPauseRun(ctx context.Context, q RunLifecycleQuery) (*RunLifecycleResult, error)
    MCPResumeRun(ctx context.Context, q RunLifecycleQuery) (*RunLifecycleResult, error)
    MCPDeleteRun(ctx context.Context, q RunLifecycleQuery) (*RunLifecycleResult, error)
    MCPRerunNode(ctx context.Context, q RerunNodeQuery) (*RerunNodeResult, error)
    MCPDivergeNode(ctx context.Context, q DivergeNodeQuery) (*DivergeNodeResult, error)
    MCPPostBoardMessage(ctx context.Context, q BoardMessageQuery) (*BoardMessageResult, error)
    MCPRespondDecision(ctx context.Context, q RespondDecisionQuery) (*DecisionResolutionView, error)
    MCPUpsertVars(ctx context.Context, q UpsertVarsQuery) (*VarsWriteResult, error)
    MCPDeleteVar(ctx context.Context, q DeleteVarQuery) (*VarsWriteResult, error)
}
```
