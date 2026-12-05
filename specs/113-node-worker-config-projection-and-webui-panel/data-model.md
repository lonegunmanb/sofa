# Data Model: Slice 113

## 1. `WorkerConfigSummary` (`internal/actor/node/config_summary.go`)

| Field | JSON | Type | Source / rule |
|-------|------|------|----------------|
| Source | `source` | string | `"dispatch"` or `"plan"` (always present) |
| Model | `model` | string | `worker.Model` |
| Profile | `profile` | string | `worker.Profile` |
| ReasoningEffort | `reasoning_effort` | string | `worker.ReasoningEffort` |
| Harness | `harness` | `*ResolvedHarnessSummary` | `BlockAddress(worker.Harness)` + map lookup |
| Sandbox | `sandbox` | `*ResolvedSandboxSummary` | `BlockAddress(worker.Sandbox)` + map lookup |
| ModelProvider | `model_provider` | `*ResolvedProviderSummary` | `BlockAddress(worker.ModelProvider)` + map lookup |
| UpstreamRef | `upstream_ref` | string | `worker.UpstreamRef` |
| UpstreamExpr | `upstream_expr` | string | `worker.UpstreamExpr` |
| BaseSHA | `base_sha` | string | `worker.UpstreamSHA` |
| RequiredArch | `required_arch` | string | `DispatchSpec.RequiredArch` (option) |
| Permission | `permission` | string | `worker.Permission` |
| WritablePaths | `writable_paths` | []string | `worker.WritablePaths` |
| Timeout | `timeout` | string | `TimeoutRaw`, else `Timeout.String()` |
| CheckpointRounds | `checkpoint_rounds` | int | `worker.CheckpointRounds` |
| CheckpointToolCalls | `checkpoint_tool_calls` | int | `worker.CheckpointToolCalls` |
| CheckpointInterval | `checkpoint_interval` | string | `CheckpointInterval.String()` when > 0 |
| MaxProtocolAttempts | `max_protocol_attempts` | int | `worker.MaxProtocolAttempts` |
| Retry | `retry` | `*RetrySummary` | `worker.Retry` |
| ToolIDs | `tool_ids` | []string | `worker.ToolIDs` |
| MCPToolIDs | `mcp_tool_ids` | []string | `worker.MCPToolIDs` |
| MCPResourceIDs | `mcp_resource_ids` | []string | `worker.MCPResourceIDs` |
| TerminateToolID | `terminate_tool_id` | string | `worker.TerminateToolID` |
| AllowedTools | `allowed_tools` | []string | `worker.AllowedTools` |
| DisallowedTools | `disallowed_tools` | []string | `worker.DisallowedTools` |
| ToolCallQuota | `tool_call_quota` | map[string]int | `worker.ToolCallQuota` |
| SkillDirectories | `skill_directories` | []string | `worker.SkillDirectories` |
| Skills | `skills` | []string | `worker.Skills` |
| DisabledSkills | `disabled_skills` | []string | `worker.DisabledSkills` |
| Artifacts | `artifacts` | []`ArtifactDeclSummary` | map values sorted by `Name` |
| Imports | `imports` | []`ImportArtifactSummary` | map values sorted by `Name` |
| SystemPrompt | `system_prompt` | string | see §6 |
| SystemPromptMasked | `system_prompt_masked` | bool | sensitive marker |
| SystemPromptDeferred | `system_prompt_deferred` | bool | unknown value |
| Prompt | `prompt` | string | see §6 |
| PromptMasked | `prompt_masked` | bool | sensitive marker |
| PromptDeferred | `prompt_deferred` | bool | unknown value |
| QC | `qc` | `*WorkerQCSummary` | `worker.QC` |
| Fallbacks | `fallbacks` | []`FallbackSummary` | `worker.Fallbacks` order |

## 2. Nested DTOs

- `ResolvedSandboxSummary{address, runtime, image, network, resources, constraints,
  affinities, mounts, container_nesting}` — `Resources`/`ContainerNesting` reuse the existing
  `sandboxspec` structs; `Mounts` maps to `SandboxMountSummary{source, target, read_only}`.
- `ResolvedHarnessSummary{address, name, source, version, signature, env_refs, options}` —
  `options` is `map[string]any` after `sanitizeCtyToAny`.
- `ResolvedProviderSummary{address, type, endpoint, wire_api, transport, api_key_ref,
  bearer_token_ref, has_inline_api_key, has_inline_bearer_token, header_keys, retry}`.
- `RetrySummary{lifecycle_retries, model_call_retries, interval, max_interval,
  error_message_regex}`.
- `ArtifactDeclSummary{name, type}`; `ImportArtifactSummary{name, desc}`.
- `GatekeeperSummary{name, command, working_dir, timeout, expect_exit_code, require_clean_worktree}`.
- `WorkerQCSummary{model, profile, reasoning_effort, model_provider, harness, sandbox, permission,
  max_qc_rounds, max_qc_negotiation_rounds, max_gatekeeper_reworks, criteria, criteria_masked,
  criteria_deferred, gatekeepers, tool_ids, allowed_tools, disallowed_tools, tool_call_quota,
  skill_directories, skills, disabled_skills, retry}`.
- `FallbackSummary{name, on, target, max_reworks, artifacts}`.

## 3. Wire additions

```go
// internal/actor/node/types.go
GetNodeStateResp.WorkerConfig *WorkerConfigSummary `json:"worker_config,omitempty"`

// internal/server/handlers.go
NodeDetailResponse.WorkerConfig *node.WorkerConfigSummary `json:"worker_config,omitempty"`
```

## 4. Redaction invariants

1. `provider.APIKey` / `provider.BearerToken` values are **never written**; only
   `has_inline_*` booleans.
2. `provider.Headers` values are **never read**; only sorted key names.
3. Any cty value with `golden.SensitiveMark` or `marks.Sensitive`, or any object/map key matching
   `(?i)(token|secret|password|api_?key|authorization|private_?key)`, renders `"[REDACTED]"`.
4. Unknown cty values render `"(known after apply)"`; null renders omitted/nil.
5. `SystemPrompt` / `Prompt` / `QC.Criteria` carrying a sensitive mark render `"[REDACTED]"` with
   `*_masked = true`; they are never truncated to a prefix.
6. Known sensitive input-variable string leaves are scrubbed by `redact.Redactor` in the server
   fallback pass.
7. `Artifacts`/`Imports`/`HeaderKeys` are deterministically sorted.

## 5. State transitions

| State | `worker_config` | Sessions |
|-------|-----------------|----------|
| Before dispatch (`PENDING`) | `source="plan"` when the archive loads; else omitted | Backfilled `configured:true`, `runtime` nil |
| After dispatch | `source="dispatch"` from `DispatchSpec` | Actor-owned `worker_session`/`qc_session` (with runtime if log readable) |
| Board projection (`projection=board`) | Never plan-loaded; actor value if already present | Actor-owned only |
| Non-worker kind | Omitted | Omitted |

## 6. Prompt extraction rules

```
hasSensitiveMark(Prompt)                      -> "[REDACTED]", masked=true
!known(Prompt)                                -> "", deferred=true
dispatch fallback string non-empty            -> fallback (only when not masked/deferred)
known string cty.Value                        -> AsString()
otherwise                                     -> ""
```

`QC.Criteria` follows the same precedence per value; a deep sensitive mark on the map masks the
whole map (`criteria_masked=true`).

## 7. Frontend mirror

`web/src/api/types.ts` duplicates every field 1:1 with optional (`?`) properties and adds
`worker_config?: WorkerConfigSummary` to `NodeDetailResponse`. No frontend-only derived fields are
persisted in the type.
