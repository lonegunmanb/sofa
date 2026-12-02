source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = var.git_token_ref
}

sandbox "go_dev" {
  runtime = "podman"
  image   = var.work_sandbox_image

  dynamic "mount" {
    for_each = var.go_mod_cache_dir != null ? [var.go_mod_cache_dir] : []
    content {
      source    = mount.value
      target    = "/go/pkg/mod"
      read_only = true
    }
  }
}

sandbox "qc_audit" {
  runtime = "podman"
  image   = var.qc_sandbox_image

  dynamic "mount" {
    for_each = var.go_mod_cache_dir != null ? [var.go_mod_cache_dir] : []
    content {
      source    = mount.value
      target    = "/go/pkg/mod"
      read_only = true
    }
  }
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

model_provider "work" {
  type        = var.work_provider_type
  endpoint    = var.work_api_url
  wire_api    = var.work_wire_api
  api_key     = var.work_api_key
  api_key_ref = var.work_api_key_ref
}

model_provider "qc" {
  type        = var.qc_provider_type
  endpoint    = var.qc_api_url
  wire_api    = var.qc_wire_api
  api_key     = var.qc_api_key
  api_key_ref = var.qc_api_key_ref
}

go_tool "submit_slice_plan" {
  description = "Submit the ordered map of scoped implementation slices for downstream dynamic_worker execution."
  source      = <<-GO
    import (
      "context"
      "strings"
    )

    type Input struct {
      Slices map[string]string `json:"slices"`
    }

    type Output struct {
      Slices map[string]string `json:"slices"`
    }

    func Invoke(_ context.Context, in Input) (ToolResponse[Output], error) {
      if len(in.Slices) == 0 {
        return ToolResponse[Output]{
          Accepted: false,
          Issues:   []Issue{{Code: "EMPTY_SLICES", Message: "slices must contain at least one non-empty slice entry"}},
        }, nil
      }
      cleaned := make(map[string]string, len(in.Slices))
      for k, v := range in.Slices {
        key := strings.TrimSpace(k)
        val := strings.TrimSpace(v)
        if key == "" || val == "" {
          return ToolResponse[Output]{
            Accepted: false,
            Issues:   []Issue{{Code: "EMPTY_SLICE_ENTRY", Message: "every slice key and prompt must be non-empty"}},
          }, nil
        }
        cleaned[key] = val
      }
      return ToolResponse[Output]{
        Accepted: true,
        Output:   &Output{Slices: cleaned},
      }, nil
    }
  GO
}

worker "plan_slices" {
  upstream          = source.repo
  sandbox           = sandbox.go_dev
  harness           = harness.copilot
  model_provider    = model_provider.work
  model             = var.work_model
  reasoning_effort  = var.work_reasoning_effort
  writable_paths    = []
  human_approval    = var.plan_human_approval
  terminate_tool_id = go_tool.submit_slice_plan.id

  system_prompt = <<-EOT
    You are the architectural slice planner for sofa.
    Read AGENTS.md, .specify/memory/constitution.md, and any referenced blueprints under docs/ (such as docs/stage5/ or docs/stage6/) in the read-only workspace.
    Decompose the user's requirement into minimal, single-purpose, independently verifiable slices following AGENTS.md Section 2 (anti-monolith sizing).
    Use lexicographically sortable keys (e.g. "047-dynamic-worker-list", "071-execution-logs-table") so downstream dynamic_worker executes them in exact order.
    Each slice prompt MUST specify: exact blueprint/spec files to follow, required Spec-First artifacts under specs/<###-feature>/, strict Red -> Green -> Refactor TDD tests, and verification gates (`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`).
    Do NOT edit any workspace files; call `submit_slice_plan` with `{"slices": {"<key>": "<detailed slice prompt>"}}` when ready.
  EOT

  prompt = var.slice_prompt
}

dynamic_worker "implement_slices" {
  parallelism = var.parallelism

  workers = [
    for slice_key, slice_prompt in jsondecodewithtype(
      worker.plan_slices.result,
      object({ slices = map(string) })
    ).slices : {
      name             = slice_key
      upstream         = worker.plan_slices
      sandbox          = sandbox.go_dev
      harness          = harness.copilot
      model_provider   = model_provider.work
      model            = var.work_model
      reasoning_effort = var.work_reasoning_effort
      writable_paths   = var.writable_paths
      human_approval   = var.human_approval

      system_prompt = <<-EOT
        Follow AGENTS.md and .specify/memory/constitution.md strictly, and write a concise change summary to ${artifact("summary").path}.
      EOT

      prompt = <<-EOT
        Slice Key: ${slice_key}

        ${slice_prompt}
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
        harness          = harness.copilot
        model_provider   = model_provider.qc
        model            = var.qc_model
        reasoning_effort = var.qc_reasoning_effort
        max_qc_rounds    = 10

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

merge "integrate" {
  upstream       = worker.plan_slices
  sandbox        = sandbox.qc_audit
  sources        = dynamic_worker.implement_slices
  strategy       = "rebase"
  max_reworks    = 2
  human_approval = var.human_approval

  gatekeeper "go_quality" {
    command                = ["go", "run", "./scripts/check-go-quality.go"]
    working_dir            = "."
    timeout                = "10m"
    expect_exit_code       = 0
    require_clean_worktree = true
  }
}

# `preserve` 保护分支免于清理。推荐直接引用产出该分支的块：`url` 由 upstream 自动推导，
# 多 source 的 Root 模块也无需重复书写 url（与 `branch = "..."` 字符串形态互斥）。
preserve "integration_branch" {
  upstream = merge.integrate
}
