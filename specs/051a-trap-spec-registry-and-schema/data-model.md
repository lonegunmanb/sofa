# Data Model — Slice 051a

## 1. `TrapConfig` (package `internal/trap/spec`)

One decoded snapshot per `trap` block. Populated by `decodeTrap`, then `Address` is set from
`BaseBlock.Address()`; `TrapConfig()` returns `Clone()` so callers can never mutate the snapshot.

| Field | Type | Applies to | Meaning |
| --- | --- | --- | --- |
| `Address` | `string` | all | `trap.<type>.<name>` (for_each key included by golden) |
| `Type` | `string` | all | `human` \| `timer` \| `probe` \| `github_pr` |
| `Name` | `string` | all | block name label |
| `Timeout` | `*time.Duration` | all | optional positive `timeout`; `nil` when omitted |
| `TimeoutRaw` | `string` | all | trimmed source text of `timeout` |
| `PassOn` | `[]string` | human, probe, github_pr | declared pass outcomes, source order |
| `Reworks` | `[]ReworkConfig` | human, probe, github_pr | declared `rework` blocks, source order |
| `Prompt` | `cty.Value` | human | `prompt` evaluated with `caller` + parent variables |
| `PromptExpr` | `string` | human | raw expression text for runtime re-evaluation |
| `BindSHA` | `cty.Value` | human | optional `bind_sha` (`cty.NullVal(cty.String)` when omitted) |
| `BindSHAExpr` | `string` | human | raw expression text |
| `Artifacts` | `cty.Value` | human | optional `artifacts` list/tuple/set (`cty.NullVal(cty.EmptyObject)` when omitted) |
| `ArtifactsExpr` | `string` | human | raw expression text |
| `Options` | `[]TrapOption` | human | declared `option` blocks, source order |
| `Duration` | `*time.Duration` | timer | required positive `duration` |
| `DurationRaw` | `string` | timer | trimmed source text |
| `Tool` | `string` | probe | required non-empty tool id |
| `Sandbox` | `cty.Value` | probe | optional `sandbox` block value (`cty.NullVal(cty.EmptyObject)` when omitted) |
| `Input` | `cty.Value` | probe | optional `input` object value (`cty.NullVal(cty.EmptyObject)` when omitted) |
| `InputExpr` | `string` | probe | raw expression text |
| `EnvRefs` | `map[string]string` | probe, github_pr | env-var-name → env-var-name |
| `PollInterval` | `*time.Duration` | probe, github_pr | `poll_interval`, defaults to `1m` |
| `PollIntervalRaw` | `string` | probe, github_pr | trimmed source text (`""` when defaulted) |
| `Source` | `cty.Value` | github_pr | required `source` block value |
| `SourceExpr` | `string` | github_pr | raw expression text |
| `PRNumber` | `cty.Value` | github_pr | `pr_number`, number; may be unknown |
| `PRNumberExpr` | `string` | github_pr | raw expression text |
| `ChecksFailFast` | `bool` | github_pr | default `false` |

Defaults: `DefaultMaxReworks = 5`, `DefaultPollInterval = time.Minute`.

The `*Expr` fields are **internal**: they are never surfaced in the published value map and are
stripped by `internal/plan/display.go` for node kind `trap`.

## 2. `ReworkConfig`

| Field | Type | Meaning |
| --- | --- | --- |
| `Name` | `string` | `rework` block label |
| `On` | `[]string` | required decision/outcome ids that schedule a rework |
| `Target` | `string` | `caller` (default) or `worker.<name>` / `worker.<name>[<key>]` |
| `TargetRaw` | `string` | original target source text (`""` when omitted → `caller`) |
| `MaxReworks` | `int` | `5` unless declared |
| `MaxReworksSet` | `bool` | `true` when `max_reworks` was declared explicitly |

## 3. `TrapOption`

| Field | Type | Meaning |
| --- | --- | --- |
| `ID` | `string` | `option` block label, unique per trap |
| `Label` | `string` | required human-readable button label |
| `RequireFeedback` | `bool` | `require_feedback`, default `false` |

## 4. Decoded surface per type

| Attribute | human | timer | probe | github_pr |
| --- | --- | --- | --- | --- |
| `timeout` | optional | optional | optional | optional |
| `prompt` | **required** | forbidden | forbidden | forbidden |
| `bind_sha` | optional | forbidden | forbidden | forbidden |
| `artifacts` | optional | forbidden | forbidden | forbidden |
| `duration` | forbidden | **required** | forbidden | forbidden |
| `tool` | forbidden | forbidden | **required** | forbidden |
| `sandbox` | forbidden | forbidden | optional (`sandbox` ref) | forbidden |
| `input` | forbidden | forbidden | optional object | forbidden |
| `source` | forbidden | forbidden | forbidden | **required** (`source` ref) |
| `pr_number` | forbidden | forbidden | forbidden | **required** |
| `env_refs` | forbidden | forbidden | optional | optional |
| `poll_interval` | forbidden | forbidden | optional (`1m`) | optional (`1m`) |
| `checks_fail_fast` | forbidden | forbidden | forbidden | optional (`false`) |
| `pass_on` | **required** | forbidden | **required** | **required** |
| `enabled` | forbidden | forbidden | forbidden | forbidden |
| `config {}` | forbidden | forbidden | forbidden | forbidden |
| `option` block | optional, ≥1 | forbidden | forbidden | forbidden |
| `rework` block | optional | forbidden | optional | optional |

Golden meta attributes/blocks (`for_each`, `depends_on`, `precondition`, `dynamic`) are always
allowed and never re-implemented. Because `dynamic` expansion drops nested block labels, an expanded
`option` / `rework` block may carry its identifier as an `id` / `name` argument instead of a label;
declaring both is rejected (`contracts/trap-block.md` §6, `research.md` R-10).

## 5. Enums

| Type | `pass_on` | `rework.on` |
| --- | --- | --- |
| `human` | declared option ids | declared option ids, disjoint from `pass_on` |
| `timer` | forbidden | forbidden |
| `probe` | any non-empty strings (no enum) | any non-empty strings (no enum), disjoint from `pass_on` |
| `github_pr` | subset of `merged`, `approved`, `checks_passed` | subset of `changes_requested`, `checks_failed`, disjoint from `pass_on` |

## 6. Published values (`trap.<type>.<name>`)

`kind` is always `"trap"`; `address`, `type`, `name` are always known strings.
Runtime-only attributes are `cty.UnknownVal(cty.String)` unless stated otherwise.

| Type | Contract keys |
| --- | --- |
| `human` | `address`, `kind`, `type`, `name`, `outcome`, `feedback` |
| `timer` | `address`, `kind`, `type`, `name`, `completed_at` |
| `probe` | `address`, `kind`, `type`, `name`, `outcome`, `summary`, `payload` (`cty.DynamicVal`) |
| `github_pr` | `address`, `kind`, `type`, `name`, `pr_number` (decoded), `outcome`, `state`, `merge_commit_sha`, `url`, `branch`, `commit_sha` |

Golden additionally injects `id = <address>` into the published object (`BaseValues`). Tests assert
the contract keys for `TrapConfig.Value()` and *contract keys + `id`* for the eval-context object.
