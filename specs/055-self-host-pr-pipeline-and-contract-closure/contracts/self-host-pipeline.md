# Frozen HCL Contract — `examples/copilot-agy-self-host`

Feature: `055-self-host-pr-pipeline-and-contract-closure`
Status: **FROZEN**. Any change requires a new feature slice.

Every block and attribute name below is `lower_snake_case` per
`.specify/memory/constitution.md` §V. No capability provided by `golden` (HCL block
registration, `variable`/`locals` evaluation, `for_each`, `depends_on`, `precondition`,
`dynamic`, DAG planning) is re-implemented here.

## 1. File layout

| File | Contents |
|------|----------|
| `main.sofa.hcl` | `source`, `sandbox`, `harness`, `model_provider`, `go_tool`, three `trap "human"`, `action "github_pr"`, `trap "github_pr"`, `locals`, `worker "plan_slices"`, `serialized_worker "implement_slices"`, `preserve "integration_branch"` |
| `variables.sofa.hcl` | `repo_url`, `base_branch`, optional `git_token_ref` (default `null`), `writable_paths`, `slice_prompt`, the four bool toggles, model/QC variables |
| `outputs.sofa.hcl` | `final_commit_sha`, `final_branch` |
| `README.md` | Pipeline narrative, toggle matrix, output docs, install/plan/apply commands |

## 2. `go_tool "submit_slice_plan"`

Address: `go_tool.submit_slice_plan`. `description` is required; `source` is the Go
program below (verbatim). The tool is the plan worker's terminate tool, so its accepted
`Output` becomes `worker.plan_slices.result`.

```go
type SlicePlan struct {
  Name   string `json:"name"`
  Prompt string `json:"prompt"`
}

type Input struct {
  Slices []SlicePlan `json:"slices"`
}

type Output struct {
  Slices []SlicePlan `json:"slices"`
}
```

Frozen issue codes (contract, asserted by Tier 1 tests):

| Code | Condition |
|------|-----------|
| `EMPTY_SLICES` | `len(in.Slices) == 0` |
| `EMPTY_SLICE_ENTRY` | any `name` or `prompt` is empty after `strings.TrimSpace` |
| `DUPLICATE_SLICE_NAME` | a trimmed `name` repeats |

Names and prompts are trimmed before being echoed back in `Output.Slices`; input order
is preserved verbatim.

## 3. `worker "plan_slices"`

Address: `worker.plan_slices`.

| Attribute | Value |
|-----------|-------|
| `upstream` | `source.repo` |
| `sandbox` | `sandbox.go_dev` |
| `harness` | `harness.copilot` |
| `model_provider` | `model_provider.work` |
| `model` | `var.work_model` |
| `reasoning_effort` | `var.work_reasoning_effort` |
| `writable_paths` | `[]` |
| `terminate_tool_id` | `go_tool.submit_slice_plan.id` |
| `after` | `var.plan_human_approval ? [trap.human.approve_plan] : []` |
| `prompt` | `var.slice_prompt` |

The worker declares **no** `qc` block. `system_prompt` must instruct the harness to call
`submit_slice_plan` with
`{"slices": [{"name": "<short slice key>", "prompt": "<detailed slice prompt>"}]}`.

## 4. `serialized_worker "implement_slices"`

Address: `serialized_worker.implement_slices`. Exactly two attributes are declarable
(`upstream`, `workers`); `parallelism` and `serial` are rejected by
`internal/worker/spec/serialized.go`.

```hcl
serialized_worker "implement_slices" {
  upstream = worker.plan_slices

  workers = [
    for slice in jsondecodewithtype(
      worker.plan_slices.result,
      object({ slices = list(object({ name = string, prompt = string })) })
    ).slices : {
      name             = slice.name
      sandbox          = sandbox.go_dev
      harness          = harness.copilot
      model_provider   = model_provider.work
      model            = var.work_model
      reasoning_effort = var.work_reasoning_effort
      writable_paths   = var.writable_paths
      after            = local.slice_after_steps

      system_prompt = <<-EOT
        Follow AGENTS.md and .specify/memory/constitution.md strictly, and write a concise change summary to ${artifact("summary").path}.
      EOT

      prompt = <<-EOT
        Slice Key: ${slice.name}

        ${slice.prompt}
      EOT

      artifacts = {
        summary = {
          type        = "file"
          path        = "summary.md"
          description = "Implementation summary, modified files, and verification results."
          required    = true
          non_empty   = true
        }
      }

      qc = {
        sandbox          = sandbox.qc_audit
        harness          = harness.agy
        model_provider   = null
        model            = var.qc_model
        reasoning_effort = var.qc_reasoning_effort
        max_qc_rounds    = 3
        gatekeepers = [{
          name                   = "go_quality"
          command                = ["go", "run", "./scripts/check-go-quality.go"]
          working_dir            = "."
          timeout                = "10m"
          expect_exit_code       = 0
          require_clean_worktree = true
        }]
        criteria = { /* spec_and_contracts, tdd_and_tests, code_quality_scope */ }
      }
    }
  ]
}
```

`upstream` is declared **once**, on the block. Slice elements must not set `upstream`;
it is inherited from `worker.plan_slices` so slice *N+1* starts from slice *N*'s commit
SHA. There is no compatibility alias for the upstream declaration.

## 5. `locals.slice_after_steps`

Frozen form (single local, exact expression):

```hcl
locals {
  slice_after_steps = concat(
    var.review_before_pr ? [trap.human.review_code] : [],
    var.enable_pr_delivery ? [action.github_pr.upsert_pr] : [],
    var.enable_pr_delivery && var.review_pr ? [trap.human.review_pr] : [],
    var.enable_pr_delivery ? [trap.github_pr.wait_merged] : [],
  )
}
```

The concatenation order is the contract: `review_code` → `upsert_pr` → `review_pr` →
`wait_merged`, each element present only when its toggle is on.

## 6. The four boolean toggles

All declared in `variables.sofa.hcl` as `type = bool` with `default = false` and a
`description`. They are consumed only via `local.slice_after_steps` and
`worker.plan_slices.after`.

| Variable | Type | Default | Semantic |
|----------|------|---------|----------|
| `plan_human_approval` | `bool` | `false` | Mount `trap.human.approve_plan` after planning. |
| `review_before_pr` | `bool` | `false` | Mount `trap.human.review_code` after each slice's QC. |
| `enable_pr_delivery` | `bool` | `false` | Deliver each slice through `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged`. When `false`, slices chain locally and `preserve` retains the final branch. |
| `review_pr` | `bool` | `false` | Mount `trap.human.review_pr` after the PR is opened/updated and before waiting for merge. Only meaningful when `enable_pr_delivery = true`. |

`variable "parallelism"` is **removed**: a `serialized_worker` rejects `parallelism`.

## 6b. Source credentials are opt-in

`source.repo` forwards `token_ref = var.git_token_ref`, and `variable "git_token_ref"`
declares `type = string` with `default = null`. `null` is a schema-legal `token_ref`
(`internal/source/schema.go`), so the default configuration — every toggle `false`,
slices chained locally, `preserve` keeping the final branch — plans **and resolves**
against a local Git directory or an SSH remote with **no** GitHub credential in the
environment. `RunActor.resolvePlanSources` only rejects *unresolved* auth refs, so a
`null` ref is never looked up.

Set `var.git_token_ref` to the secret name holding a GitHub token when
`enable_pr_delivery = true`: `action.github_pr.upsert_pr` and `trap.github_pr.wait_merged`
authenticate the GitHub REST API with this source's token (§8). Configuring it is
harmless when PR delivery is off — an extra managed secret is resolved but unused.

## 7. `after`-chain matrix

| `plan_human_approval` | `review_before_pr` | `enable_pr_delivery` | `review_pr` | `worker.plan_slices.after` | each slice's `after` |
|---|---|---|---|---|---|
| false | false | false | false | `[]` | `[]` |
| false | true | false | false | `[]` | `[trap.human.review_code]` |
| true | false | false | false | `[trap.human.approve_plan]` | `[]` |
| true | true | false | false | `[trap.human.approve_plan]` | `[trap.human.review_code]` |
| false | true | true | false | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.github_pr.wait_merged]` |
| false | true | true | true | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |
| true | true | true | true | `[trap.human.approve_plan]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |

## 8. After-chain resource blocks

Flat syntax only — no `dynamic` blocks, no `for_each`.

```hcl
trap "human" "approve_plan"   { prompt, pass_on = ["approve"], option "approve" {}, option "reject" { require_feedback = true } }
trap "human" "review_code"    { prompt, pass_on = ["approve"], option "approve" {}, option "reject" { require_feedback = true } }
trap "human" "review_pr"      { prompt, pass_on = ["approve"], option "approve" {}, option "reject" { require_feedback = true } }

action "github_pr" "upsert_pr" {
  config {
    from  = { commit_sha = caller.commit_sha, work_branch = caller.work_branch }
    into  = {
      url     = source.repo.url
      address = source.repo.address
      branch  = var.base_branch
    }
    title = "sofa slice ${caller.name}"
    body  = "Automated slice delivery for ${caller.name}."
  }
}

trap "github_pr" "wait_merged" {
  source    = source.repo
  pr_number = action.github_pr.upsert_pr.pr_number
  pass_on   = ["merged"]
}
```

`upsert_pr` reuses an existing open PR for the same head branch and only issues a
`PATCH`; it never opens a second PR for the same slice.

### 8b. `upsert_pr` authentication binding

`into.address = source.repo.address` is **mandatory**, not cosmetic: it is the only
binding through which the action can reach a GitHub credential. The declared
`action` block carries no `env_refs`, and the apply/eval layer returns the evaluated
`into` object unchanged, so the runtime handler
(`internal/action/runtime/github_pr_handler.go`) resolves auth in this order:

1. a `GITHUB_TOKEN` already materialized in the action environment (absent here);
2. `into.address` → `ResolveSourceCred(<canonical source address>)`, which yields the
   value of the matching source's `token_ref` — here `source.repo`'s token.

Without step 2 there is no third rung and every upsert fails permanently
(`pr_delivery` unreachable) even when the source itself is fully authenticated. Because
`source.repo.address` is plan-known, the `into` object stays static: no `from`-style
runtime reference, no extra node, and the plan node set in §11 is unchanged.

`into.branch` remains `var.base_branch`; `into.url` remains `source.repo.url` so the
fixture can point the action at a local bare repository.

## 9. `preserve "integration_branch"`

```hcl
preserve "integration_branch" { upstream = serialized_worker.implement_slices }
```

Keeps the final managed branch alive (anti-GC) so `final_branch` remains resolvable.
The explanatory comment is retained.

## 10. Outputs

| Output | Value | Description |
|--------|-------|-------------|
| `final_commit_sha` | `serialized_worker.implement_slices.commit_sha` | Final Git commit SHA produced by the last implemented slice. |
| `final_branch` | `serialized_worker.implement_slices.work_branch` | Managed Git branch containing the final implemented slice. |

## 11. Planned top-level node set

With every toggle at its default `false`, the exported plan contains exactly these
addresses (and nothing else at top level):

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

`merge.integrate` and `dynamic_worker.implement_slices` MUST NOT exist. Declaring the
after-chain blocks unconditionally keeps the plan shape stable while the toggles only
change the resolved `after` lists.

## 12. Out of scope

- No changes to `examples/copilot-self-host` (it legitimately keeps `dynamic_worker`).
- No new `golden` capability, no custom `for_each`/`depends_on`/`precondition`/`dynamic`
  checks, no re-implementation of DAG traversal.
