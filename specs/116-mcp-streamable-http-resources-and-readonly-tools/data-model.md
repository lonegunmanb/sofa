# Data Model: Slice 116 — MCP read surface

## 1. Port DTOs (`internal/mcpserver`)

```go
type RunListQuery struct {
	Namespace string
	Status    string
	Limit     int // already clamped by the tool: default 50, max 200
}

type RunProjection struct {
	RunID        string
	Namespace    string
	Status       run.RunStatus
	ManualPaused bool
	ErrorMessage string
	Nodes        []run.NodeRunSummary
	Outputs      map[string]RunOutput
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type RunOutput struct {
	Name        string
	Description string
	Sensitive   bool
	Unknown     bool
	Value       any
}

type NodeDetailQuery struct {
	RunID      string
	NodeAddr   string
	IncludeHCL bool
}

type NodeProjection struct {
	RunID                      string
	NodeAddr                   string
	Status                     node.NodeStatus
	CurrentEpoch               uint64
	LastError                  string
	WorkerProcessID            string
	WorkerAppID                string
	Summary                    *run.NodeRunSummary
	WorkerConfig               *node.WorkerConfigSummary
	ActivePhase                string
	Checkpoints                []checkpoint.CheckpointRecord
	Conversation               []session.ConversationEntry
	PendingUnrepliedHumanCount int
	DecisionCards              []node.DecisionCard
	Artifacts                  []artifact.PublishedArtifact
	Outcome                    *runner.NodeOutcome
	HCL                        *run.NodeHCLResponse // nil when include_hcl=false or export failed
	HCLDiagnostics             string               // redacted export error, when HCL is nil
}

type NodeLogsQuery struct {
	RunID     string
	NodeAddr  string
	Epoch     uint64 // 0 => newest cross-epoch window
	TailLines int    // already clamped to [1,200]
}

type NodeLogsPage struct {
	NodeAddr  string
	Epoch     uint64
	Lines     []string
	Truncated bool
}

type DecisionsQuery struct {
	Namespace string
	RunID     string
}

type DecisionProjection struct {
	CardID        string
	Kind          node.DecisionCardKind
	Status        node.DecisionCardStatus
	RunID         string
	NodeAddr      string
	Namespace     string
	Question      string
	Context       string
	Options       []string
	OptionHints   map[string]string
	Recommended   string
	Category      node.DecisionCategory
	Tags          []string
	Priority      string // P0 | P1 | P2
	BlockingCount int
	BlockingNodes []string
	Snapshot      *node.DecisionContextSnapshot
	CreatedAt     time.Time
	UpdatedAt     time.Time
	// WidgetHTML/WidgetBlobKey are intentionally absent: the brief is text only.
}

type DecisionBriefQuery struct {
	RunID    string
	CardID   string
	NodeAddr string
}

type ScopeVarsQuery struct {
	Scope     string // global | namespace | run
	Namespace string
	RunID     string
}

type ArtifactProjection struct {
	RunID    string
	NodeAddr string
	Artifact artifact.PublishedArtifact
}
```

`Service` returns `[]config.VarEntryView` for variables (the existing actor projection) and
`json.RawMessage` for worker capacity (already projected by `buildWorkersResponse`).

## 2. Resource payload models

### `sofa://runs/{run_id}/topology` (`application/json`, ≤ 256 KiB)

```json
{
  "run_id": "run_1",
  "namespace": "default",
  "status": "RUNNING",
  "updated_at": "2026-12-09T10:00:00Z",
  "nodes": [
    {
      "node_addr": "worker.a",
      "kind": "worker",
      "status": "RUNNING",
      "current_epoch": 1,
      "depends_on": ["plan.main"],
      "parent_dynamic_addr": "",
      "work_branch": "sofa/run_1/worker-a",
      "commit_sha": "…",
      "base_sha": "…",
      "error_message": ""
    }
  ],
  "truncated": false
}
```

Truncation: nodes are appended until the serialized payload would exceed `256 KiB`; `truncated` is
set and the remaining nodes are skipped (never a partial node object).

### `sofa://runs/{run_id}/nodes/{node_addr}/timeline` (`text/markdown`, ≤ 256 KiB)

Produced by `session.FormatInterleavedTimeline(checkpoints, conversation, 0)` where `checkpoints`
keeps only `checkpoint.StatusComplete` records with a valid `FinalSHA`. The 256 KiB cap truncates at
a line boundary and appends `\n\n--- [TRUNCATED at 262144 bytes] ---`.

### `sofa://runs/{run_id}/artifacts/{artifact_id}`

| Case | MIME | Body |
| :--- | :--- | :--- |
| `SizeBytes > 16 MiB` | `application/json` | `{artifact, node_addr, size_bytes, deeplink, content_omitted: true, reason: "size_limit"}` |
| `.html` / `text/html` | `application/json` | `{artifact, node_addr, deeplink, content_omitted: true, reason: "html_preview_only"}` |
| `type == "directory"` | `application/json` | `{artifact, node_addr, deeplink, entries: [{path, bytes}], entry_count, truncated}` |
| `type == "file"`, UTF-8 | `text/plain; charset=utf-8` | first `65536` bytes (+ `\n...[TRUNCATED at 65536 bytes]`), redacted |
| `type == "file"`, binary | `application/json` | `{artifact, node_addr, deeplink, content_omitted: true, reason: "binary"}` |

### `sofa://workers/capacity` (`application/json`)

Exactly the `GET /api/v1/workers` projection (`WorkersResponse`). When `Config.Workers` is nil the
server returns:

```json
{"workers": [], "pending_queue_depth": 0, "pending_claims": [], "unavailable": true,
 "reason": "process registry is not configured"}
```

so the resource read never fails on a control plane without a registry.

## 3. Tool input/output models

| Tool | Input (`json`) | Output |
| :--- | :--- | :--- |
| `sofa_list_runs` | `namespace?, status?, limit?` | `{runs[], count, limit}` |
| `sofa_get_run` | `run_id` | `{run_id, namespace, status, manual_paused, error_message, nodes[], outputs[], created_at, updated_at}` |
| `sofa_get_node` | `run_id, node_addr, include_hcl?` | `{run_id, node_addr, status, current_epoch, last_error, worker_config, active_phase, checkpoints[], decision_cards[], artifacts[], worker_session?, qc_session?, conversation[], hcl?, hcl_error?}` |
| `sofa_query_node_logs` | `run_id, node_addr, epoch?, event_kind?, tail_lines?` | `{run_id, node_addr, epoch, event_kind, tail_lines, lines[], truncated}` |
| `sofa_list_decisions` | `namespace?, run_id?` | `{decisions[], count}` |
| `sofa_get_decision_brief` | `run_id, card_id, node_addr?` | `{card_id, run_id, node_addr, question, context, options[], option_hints, recommended, category, tags[], priority, blocking_count, snapshot, deeplink}` |
| `sofa_list_vars` | `scope?, namespace?, run_id?` | `{scope, namespace, run_id, vars[]}` |

### Sensitive variable shape (mandatory)

```json
{"name": "api_key", "scope": "global", "sensitive": true, "is_set": true, "value": null}
```

`value` is always present for `sensitive = true`; it is never a mask, prefix, length or default hint.
Non-sensitive entries keep the raw JSON value.

## 4. Session registry

```go
type sessionBinding struct {
	session   *mcp.ServerSession
	client    string // session.SanitizeClientName(clientInfo.name)
	principal string // token:<sha256Hex[:16]> | dev-loopback | ""
}
```

`Handler.sessions` is `map[string]sessionBinding` guarded by `Handler.mu`, written from
`InitializedHandler`, drained by `Close()`.

## 5. Error surface

| Condition | MCP result |
| :--- | :--- |
| Unknown run/node/artifact/decision | tool error text `… not found`; resource `mcp.ResourceNotFoundError(uri)` |
| Backend transport failure | tool error text (already redacted server-side) |
| `Handler.Close()` already ran | HTTP `503 {"error":"mcp server is shutting down"}` |
| Missing/invalid bearer token | HTTP `401 {"error":"unauthorized"}` |
| `Origin: null` or cross-site | HTTP `403 {"error":"forbidden: …"}` |
