source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = var.git_token_ref
}

sandbox "go_dev" {
  runtime = "host"
}

sandbox "qc_audit" {
  runtime = "host"
}

harness "copilot" {
  env_refs = merge(
    var.copilot_github_token_ref != null ? {
      GITHUB_TOKEN = var.copilot_github_token_ref
    } : {},
    var.copilot_proxy_ref != null ? {
      HTTP_PROXY  = var.copilot_proxy_ref
      HTTPS_PROXY = var.copilot_proxy_ref
      http_proxy  = var.copilot_proxy_ref
      https_proxy = var.copilot_proxy_ref
    } : {},
  )
}

harness "agy" {
  env_refs = var.agy_gemini_api_key_ref != null ? {
    GEMINI_API_KEY = var.agy_gemini_api_key_ref
  } : {}

  options = var.agy_mode != null ? {
    mode = var.agy_mode
  } : null
}

model_provider "work" {
  type        = var.work_provider_type
  endpoint    = var.work_api_url
  wire_api    = var.work_wire_api
  api_key     = var.work_api_key
  api_key_ref = var.work_api_key_ref
}

go_tool "submit_slice_plan" {
  description = "Submit the ordered list of scoped implementation slices for downstream serialized_worker execution."
  source      = <<-GO
    import (
      "context"
      "strings"
    )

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

    func Invoke(_ context.Context, in Input) (ToolResponse[Output], error) {
      if len(in.Slices) == 0 {
        return ToolResponse[Output]{
          Accepted: false,
          Issues:   []Issue{{Code: "EMPTY_SLICES", Message: "slices must contain at least one non-empty slice entry"}},
        }, nil
      }
      cleaned := make([]SlicePlan, 0, len(in.Slices))
      seen := make(map[string]struct{}, len(in.Slices))
      for _, slice := range in.Slices {
        name := strings.TrimSpace(slice.Name)
        prompt := strings.TrimSpace(slice.Prompt)
        if name == "" || prompt == "" {
          return ToolResponse[Output]{
            Accepted: false,
            Issues:   []Issue{{Code: "EMPTY_SLICE_ENTRY", Message: "every slice name and prompt must be non-empty"}},
          }, nil
        }
        if _, ok := seen[name]; ok {
          return ToolResponse[Output]{
            Accepted: false,
            Issues:   []Issue{{Code: "DUPLICATE_SLICE_NAME", Message: "slice names must be unique: " + name}},
          }, nil
        }
        seen[name] = struct{}{}
        cleaned = append(cleaned, SlicePlan{Name: name, Prompt: prompt})
      }
      return ToolResponse[Output]{
        Accepted: true,
        Output:   &Output{Slices: cleaned},
      }, nil
    }
  GO
}

trap "human" "approve_plan" {
  prompt  = "Approve the slice plan before implementation starts."
  pass_on = ["approve"]

  option "approve" { label = "Approve" }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }
}

trap "human" "review_code" {
  prompt  = "Review the slice implementation before opening or updating its pull request."
  pass_on = ["approve"]

  option "approve" { label = "Approve" }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }
}

action "github_pr" "upsert_pr" {
  config {
    from = {
      commit_sha  = caller.commit_sha
      work_branch = caller.work_branch
    }
    # `address` names the source whose `token_ref` authenticates the GitHub REST API; without
    # it the handler has no credential to resolve and every upsert fails permanently.
    into = {
      url     = source.repo.url
      address = source.repo.address
      branch  = var.base_branch
    }
    title = "sofa slice ${caller.name}"
    body  = "Automated slice delivery for ${caller.name}."
  }
}

trap "human" "review_pr" {
  prompt  = "Review the opened pull request before waiting for merge."
  pass_on = ["approve"]

  option "approve" { label = "Approve" }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }
}

trap "github_pr" "wait_merged" {
  source    = source.repo
  pr_number = action.github_pr.upsert_pr.pr_number
  pass_on   = ["merged"]
}

# The slice after-chain is assembled from four independent toggles so the same example
# covers both delivery modes: local slice chaining (default) and per-slice GitHub PR
# delivery. Concatenation order is the contract: review_code -> upsert_pr -> review_pr ->
# wait_merged.
#
# Each element uses `[for step in [ref] : step if <toggle>]` instead of
# `<toggle> ? [ref] : []`: a conditional over `[]` unifies both branches to a
# `list(map(string))`, which strips the block-reference identity `after` elements must
# keep, while a `for` expression yields a tuple that preserves every element's own
# object type — so `concat` keeps the ordered tuple intact.
locals {
  slice_after_steps = concat(
    [for step in [trap.human.review_code] : step if var.review_before_pr],
    [for step in [action.github_pr.upsert_pr] : step if var.enable_pr_delivery],
    [for step in [trap.human.review_pr] : step if var.enable_pr_delivery && var.review_pr],
    [for step in [trap.github_pr.wait_merged] : step if var.enable_pr_delivery],
  )
}

worker "plan_slices" {
  upstream          = source.repo
  sandbox           = sandbox.go_dev
  harness           = harness.copilot
  model_provider    = model_provider.work
  model             = var.work_model
  reasoning_effort  = var.work_reasoning_effort
  writable_paths    = []
  terminate_tool_id = go_tool.submit_slice_plan.id
  after             = var.plan_human_approval ? [trap.human.approve_plan] : []

  system_prompt = <<-EOT
    You are the architectural slice planner for sofa.
    Read AGENTS.md, .specify/memory/constitution.md, and any referenced blueprints under docs/ (such as docs/stage5/ or docs/stage6/) in the read-only workspace.
    Decompose the user's requirement into minimal, single-purpose, independently verifiable slices following AGENTS.md Section 2 (anti-monolith sizing).
    Emit the slices as an ORDERED list: later slices build directly on the previous slice's committed work, so ordering is the contract.
    Each slice prompt MUST specify: exact blueprint/spec files to follow, required Spec-First artifacts under specs/<###-feature>/, strict Red -> Green -> Refactor TDD tests, and verification gates (`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`).
    Slice names MUST be unique and non-empty.
    Do NOT edit any workspace files; call `submit_slice_plan` with `{"slices": [{"name": "<short slice key>", "prompt": "<detailed slice prompt>"}]}` when ready.
  EOT

  prompt = var.slice_prompt
}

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

        criteria = {
          spec_and_contracts = "Inspect ${artifact("summary").path} and git status/diff first; verify production code satisfies AGENTS.md, the active feature spec under specs/, and frozen contracts. Raise blockers ONLY for real engineering defects: production logic/contract bugs, security/isolation invariant violations, or failing quality gates. Explicit non-blockers: do NOT reject over minor prose wording, section/line cross-references, checkpoint sequence numbers, or cosmetic phrasing in worker-authored ${artifact("summary").path}, research.md, or specs/ docs when code and tests satisfy the blueprint and pass all gates. Also note: the sofa host owns git commits, checkpoint squashing, and remote pushes — do NOT require in-sandbox git commit/push or single-commit history as a QC blocker."
          tdd_and_tests      = "Verify tests cover every required behavior, edge case, and failure path without skipped assertions or mocked-away invariants. Raise blockers ONLY for missing or mocked-away tests for required behavior or failing test/quality gates; do NOT reject over cosmetic test naming or doc-table wording."
          code_quality_scope = "Verify clean, minimal, idiomatic code with no out-of-scope file edits, clean formatting, and a factually accurate ${artifact("summary").path} (non-empty and free of false claims about unrun checks). Raise blockers ONLY for out-of-scope file edits, duplicated/broken production code, or failing quality gates; do NOT reject over cosmetic prose style or cross-reference nitpicks in ${artifact("summary").path} or specs/ docs."
        }
      }
    }
  ]
}

# `preserve` 保护分支免于清理。推荐直接引用产出该分支的块：`url` 由 upstream 自动推导，
# 多 source 的 Root 模块也无需重复书写 url（与 `branch = "..."` 字符串形态互斥）。
preserve "integration_branch" {
  upstream = serialized_worker.implement_slices
}
