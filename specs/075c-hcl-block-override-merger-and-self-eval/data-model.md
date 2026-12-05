# Data Model: 075c Node HCL Export / Override Merge / `self` Evaluation

All types live in package `internal/diverge`.

## OverrideMode

| Value | Meaning | Default |
|---|---|---|
| `OverrideModeMerge` (`"merge"`) | Terraform-style override merge; absent originals preserved | yes (empty string) |
| `OverrideModeReplace` (`"replace"`) | Submitted body replaces the whole block | no |

`ParseOverrideMode("")` → `OverrideModeMerge`; unknown values → error.

## Diagnostic

| Field | Type | Notes |
|---|---|---|
| `NodeAddr` | `string` | Canonical/short node address the diagnostic belongs to. |
| `Summary` | `string` | Short actionable message (e.g. `upstream is read-only`). |
| `Detail` | `string` | Optional guidance. |
| `Line` | `int` | 1-based line in the **original submitted override text** (wrap offset removed). |
| `Column` | `int` | 1-based column in the original submitted override text. |

`Diagnostic` implements `error` (`Error()` returns `Summary` plus encoded position).

## AvailableSymbols

| Field | Source |
|---|---|
| `Sandboxes` | `sandbox` nodes' `address` (config `address` or `Address`). |
| `Harnesses` | `harness` nodes. |
| `ModelProviders` | `model_provider` nodes. |
| `Tools` | `Plan.Tools()` IDs and `go_tool`/`external_tool` nodes → `<address>.id`. |
| `MCPTools` | `mcp_server` node config `tool_ids` map → `mcp_server.<name>.tool_ids["<tool>"]`. |
| `MCPResources` | `mcp_server` node config `resource_ids` map → `mcp_server.<name>.resource_ids["<resource>"]`. |
| `SelfAttrs` | Documented `self.*` attribute list (`self.prompt`, `self.tool_ids`, `self.qc.criteria`, `self.workers[0].prompt`, ...). |

## ExportNodeHCLRequest

| Field | Type | Notes |
|---|---|---|
| `NodeAddr` | `string` | e.g. `dynamic_worker.implement_slices["071-logs"]`. |
| `Kind` | `string` | `worker` \| `dynamic_worker` \| `merge`. |
| `ShortName` | `string` | Block label used for the exported/reverse-rendered block. |
| `OriginSource` | `string` | Raw `Origin.Source` block text. |
| `EffectiveOverride` | `string` | Persisted override; wins over `OriginSource` when non-blank. |
| `ModulePrefix` | `string` | Reserved for module-qualified symbol rendering. |
| `DynamicItem` | `*workerspec.NamedWorkerItem` | Non-nil → reverse-render a shard. |
| `Symbols` | `AvailableSymbols` | Used for symbol restoration and echoed in the result. |

## ExportNodeHCLResult

| Field | Type | Notes |
|---|---|---|
| `HCL` | `string` | Formatted HCL (`hclwrite.Format`). |
| `Symbols` | `AvailableSymbols` | Echo of the supplied symbols. |
| `Diagnostics` | `[]Diagnostic` | Non-empty → `HCL` must not be used. |

## ApplyHCLOverrideRequest

| Field | Type | Notes |
|---|---|---|
| `NodeAddr` | `string` | Diagnostic address and block-selection key. |
| `Kind` | `string` | `worker` \| `dynamic_worker` \| `merge`. |
| `ShortName` | `string` | Label used when wrapping bare bodies and matching blocks. |
| `ModulePrefix` | `string` | Reserved for module-qualified labels. |
| `OriginalHCL` | `string` | Original block (or bare body); decoded to build `self` and contracts. |
| `Override` | `string` | Bare attribute list or full/multi-node override file. |
| `Mode` | `OverrideMode` | Empty → merge. |
| `EvalCtx` | `*hcl.EvalContext` | Caller module context; cloned, never mutated. |
| `Self` | `cty.Value` | Optional caller-supplied `self` overlay (authoritative for shards). |
| `Inherited` | `workerspec.InheritedWorkerDefaults` | Optional inherited singletons for dynamic decode. |

## ApplyHCLOverrideResult

| Field | Type | Notes |
|---|---|---|
| `MergedHCL` | `string` | Formatted merged block. |
| `Worker` | `*workerspec.Config` | Set for `worker` kind when diagnostics are empty. |
| `DynamicWorkers` | `[]workerspec.NamedWorkerItem` | Set for `dynamic_worker`. |
| `Merge` | `*mergespec.Config` | Set for `merge`. |
| `Diagnostics` | `[]Diagnostic` | Accumulated; non-empty → typed results nil. |

## `self` object shape (worker)

```
self.prompt, self.system_prompt              -> string (marks preserved)
self.writable_paths, self.tool_ids,
self.mcp_tool_ids, self.mcp_resource_ids     -> list(string)
self.model, self.profile,
self.reasoning_effort, self.permission       -> string
self.sandbox, self.harness,
self.model_provider, self.upstream           -> object
self.qc.criteria                             -> map(string)
self.qc.max_qc_rounds, ...                   -> number
self.qc.gatekeepers[i].command               -> list(string)
self.retry.*                                 -> number/list(string)
self.workers[i].prompt (dynamic_worker)      -> string
self.name                                    -> string
```

`self` is read-only: assignments and unknown traversals are diagnosed.
