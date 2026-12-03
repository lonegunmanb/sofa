# Data Model — Slice 055

## 1. `SlicePlan` (Go type inside `go_tool "submit_slice_plan"`)

```go
type SlicePlan struct {
  Name   string `json:"name"`
  Prompt string `json:"prompt"`
}
```

| Field | Type | Constraint |
|---|---|---|
| `Name` | `string` | trimmed; non-empty; unique within one plan |
| `Prompt` | `string` | trimmed; non-empty |

`SlicePlan` is the **ordered** replacement for the legacy `map[string]string`. Order is the
declaration order of the `slices` array and is preserved through
`Output.Slices` → `worker.plan_slices.result` → the `serialized_worker` `for` comprehension.

## 2. `Input` / `Output` (tool wire contract)

```go
type Input struct {
  Slices []SlicePlan `json:"slices"`
}

type Output struct {
  Slices []SlicePlan `json:"slices"`
}
```

`ToolResponse[Output]` fields reused as-is: `Accepted bool`, `Output *Output`, `Issues []Issue`.

### 2.1 Frozen issue codes

| Condition | `Accepted` | `Issues[0].Code` | `Issues[0].Message` |
|---|---|---|---|
| `len(in.Slices) == 0` | `false` | `EMPTY_SLICES` | `slices must contain at least one non-empty slice entry` |
| any trimmed `Name`/`Prompt` empty | `false` | `EMPTY_SLICE_ENTRY` | `every slice name and prompt must be non-empty` |
| duplicate trimmed `Name` | `false` | `DUPLICATE_SLICE_NAME` | `slice names must be unique: <name>` |
| all entries valid | `true` | — | — |

Validation is deterministic Go code (Constitution IV), never prompt text.

## 3. `serialized_worker "implement_slices"` shape

| Attribute | Value |
|---|---|
| `upstream` | `worker.plan_slices` |
| `workers` | `[for slice in jsondecodewithtype(worker.plan_slices.result, object({ slices = list(object({ name = string, prompt = string })) })).slices : { ... }]` |

Per-slice worker object attributes (all `lower_snake_case`):

| Attribute | Value |
|---|---|
| `name` | `slice.name` |
| `sandbox` | `sandbox.go_dev` |
| `harness` | `harness.copilot` |
| `model_provider` | `model_provider.work` |
| `model` | `var.work_model` |
| `reasoning_effort` | `var.work_reasoning_effort` |
| `writable_paths` | `var.writable_paths` |
| `after` | `local.slice_after_steps` |
| `system_prompt` | unchanged from the legacy worker body |
| `prompt` | `"Slice Key: ${slice.name}\n\n${slice.prompt}"` |
| `artifacts` | `{ summary = { type = "file", path = "summary.md", required = true, non_empty = true } }` |
| `qc` | unchanged from the legacy worker body (host runtime, `harness.agy`, `model_provider = null`, `max_qc_rounds = 3`) |

The block **rejects** `parallelism` and `serial` (`internal/worker/spec/serialized.go`); it accepts
only `upstream` + `workers` plus golden meta attributes.

## 4. Four boolean toggles

| Variable | Type | Default | Effect when `true` |
|---|---|---|---|
| `plan_human_approval` | `bool` | `false` | `worker.plan_slices.after = [trap.human.approve_plan]` |
| `review_before_pr` | `bool` | `false` | slice `after` gains `trap.human.review_code` |
| `enable_pr_delivery` | `bool` | `false` | slice `after` gains `action.github_pr.upsert_pr` and `trap.github_pr.wait_merged` |
| `review_pr` | `bool` | `false` | slice `after` gains `trap.human.review_pr` (only when `enable_pr_delivery` is also `true`) |

`variable "parallelism"` is **removed**.

### 4.1 `git_token_ref` — opt-in source credential

| Variable | Type | Default | Meaning |
|---|---|---|---|
| `git_token_ref` | `string` | `null` | Secret name holding the GitHub token for `source.repo`, forwarded as `token_ref`. |

`null` means "no Git credential": the default local-Git mode plans and starts against a local
bare repo/SSH remote with no GitHub token present (`resolvePlanSources` only rejects
*unresolved* auth refs). It must be set when `enable_pr_delivery = true`, because
`action.github_pr.upsert_pr` authenticates the REST API through this source's token.

## 5. `after`-chain matrix

`local.slice_after_steps` order is contractual:
`review_code` → `upsert_pr` → `review_pr` → `wait_merged`.

| `plan_human_approval` | `review_before_pr` | `enable_pr_delivery` | `review_pr` | `worker.plan_slices.after` | each slice `after` |
|---|---|---|---|---|---|
| `false` | `false` | `false` | `false` | `[]` | `[]` |
| `true` | `false` | `false` | `false` | `[trap.human.approve_plan]` | `[]` |
| `false` | `true` | `false` | `false` | `[]` | `[trap.human.review_code]` |
| `false` | `true` | `false` | `true` | `[]` | `[trap.human.review_code]` |
| `false` | `false` | `true` | `false` | `[]` | `[action.github_pr.upsert_pr, trap.github_pr.wait_merged]` |
| `false` | `true` | `true` | `false` | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.github_pr.wait_merged]` |
| `false` | `true` | `true` | `true` | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |
| `true` | `true` | `true` | `true` | `[trap.human.approve_plan]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |

Note `review_pr` is gated by `enable_pr_delivery` — with no PR there is nothing to review, so
`review_pr` alone contributes nothing.

## 6. Resource blocks

| Block | Required attributes |
|---|---|
| `trap "human" "approve_plan"` | `prompt`, `pass_on = ["approve"]`, `option "approve"`, `option "reject"` (`require_feedback = true`) |
| `trap "human" "review_code"` | same shape as `approve_plan` |
| `action "github_pr" "upsert_pr"` | `config { from = { commit_sha = caller.commit_sha, work_branch = caller.work_branch }, into = { url = source.repo.url, address = source.repo.address, branch = var.base_branch }, title, body }` |
| `trap "human" "review_pr"` | same shape as `approve_plan` |
| `trap "github_pr" "wait_merged"` | `source = source.repo`, `pr_number = action.github_pr.upsert_pr.pr_number`, `pass_on = ["merged"]` |
| `preserve "integration_branch"` | `upstream = serialized_worker.implement_slices` |

## 7. Outputs

| Output | Expression | Type |
|---|---|---|
| `final_commit_sha` | `serialized_worker.implement_slices.commit_sha` | `string` |
| `final_branch` | `serialized_worker.implement_slices.work_branch` | `string` |

Both resolve to the **last** slice's published pair (the aggregate value of the serialized chain).

## 8. Top-level plan node set (all toggles off)

```
go_tool.submit_slice_plan
worker.plan_slices
serialized_worker.implement_slices
trap.human.approve_plan
trap.human.review_code
action.github_pr.upsert_pr
trap.human.review_pr
trap.github_pr.wait_merged
preserve.integration_branch
```

Forbidden: `merge.integrate`, `dynamic_worker.implement_slices`.
