# Data Model: QC Sandbox Removal

## `QCConfig` (before → after)

| Field | Before | After |
| --- | --- | --- |
| `Criteria` | `cty.Value` | unchanged |
| `Sandbox` | `cty.Value` | **removed** |
| `Harness` | `cty.Value` | unchanged |
| `ModelProvider` | `cty.Value` | unchanged |
| `ModelProviderSet` | `bool` | unchanged |
| `Model` | `string` | unchanged |
| `Profile` | `string` | unchanged |
| `ReasoningEffort` | `string` | unchanged |
| `Permission` | `string` | unchanged |
| `MaxQCRounds` | `int` | unchanged |
| `MaxQCNegotiationRounds` | `int` | unchanged |
| `MaxGatekeeperReworks` | `int` | unchanged |
| `MaxGatekeeperReworksSet` | `bool` | unchanged |
| `Gatekeepers` | `[]GatekeeperConfig` | unchanged |
| `ToolIDs` / `ToolCallQuota` | tool fields | unchanged |
| `AllowedTools` / `DisallowedTools` | tool fields | unchanged |
| `SkillDirectories` / `Skills` / `DisabledSkills` | skill fields | unchanged |
| `Retry` | `provider.RetryOverride` | unchanged |

## `EffectiveSessionSettings` (before → after)

| Field | Before | After |
| --- | --- | --- |
| `Model` | string | unchanged |
| `Profile` | string | unchanged |
| `ReasoningEffort` | string | unchanged |
| `ModelProvider` | string | unchanged |
| `ModelProviderScoped` | bool | unchanged |
| `Harness` | string | unchanged |
| `HarnessOverridden` | bool | unchanged |
| `Sandbox` | string (QC override or worker) | **always** `BlockAddress(worker.Sandbox)` |
| `SandboxOverridden` | bool | **removed** |

## Exported `.sofaplan` `qc` cty object (before → after)

| Attribute | Before | After |
| --- | --- | --- |
| `sandbox` | `cty.Value` | **removed** |
| `criteria` | value | unchanged |
| `harness` | value | unchanged |
| `model_provider` | value | unchanged |
| `model_provider_set` | bool | unchanged |
| `model` | string | unchanged |
| `profile` | string | unchanged |
| `reasoning_effort` | string | unchanged |
| `permission` | string | unchanged |
| `max_qc_rounds` | number | unchanged |
| `max_qc_negotiation_rounds` | number | unchanged |
| `max_gatekeeper_reworks` | number | unchanged |
| `max_gatekeeper_reworks_set` | bool | unchanged |
| `gatekeepers` | tuple | unchanged |
| `tool_ids` | list | unchanged |
| `tool_call_quota` | map | unchanged |
| `allowed_tools` / `disallowed_tools` | list | unchanged |
| `skill_directories` / `skills` / `disabled_skills` | list | unchanged |
| `retry` | object | unchanged |

## JSON wire (`QCConfig.MarshalJSON` / `UnmarshalJSON`)

| Wire field | Before | After |
| --- | --- | --- |
| `Sandbox` | `*wireCtyValue` | **removed** |
| `Criteria` / `Harness` / `ModelProvider` | `*wireCtyValue` | unchanged |

## Runner binding

| Value | Before | After |
| --- | --- | --- |
| `qcSandbox` | resolved from `QC.Sandbox` when set | `workSandbox` |
| `qcIsHost` | `qcSandbox.Runtime == host` | `workIsHost` |
| `resolvePhasePlatforms` | independent Work/QC platforms | one shared platform |
| `QCSession.Sandbox` summary | effective QC override | worker sandbox address |
