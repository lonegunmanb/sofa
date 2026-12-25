source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = var.git_token_ref
}

sandbox "go_dev" {
  runtime = "podman"
  image   = var.sandbox_image

  # Cap per-container CPU & memory so concurrent workers + `-race`/TLC cannot freeze the host VM.
  resources {
    cpus   = var.sandbox_cpus
    memory = var.sandbox_memory
  }

  dynamic "mount" {
    for_each = var.go_mod_cache_dir != null ? [var.go_mod_cache_dir] : []
    content {
      source    = mount.value
      target    = "/go/pkg/mod"
      read_only = true
    }
  }
}

harness "copilot" {}

harness "codex" {
  options = {
    web_search = "disabled"
  }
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

locals {
  # Soft memory bounds inside the 4g cgroup to prevent parallel `-race` / TLC spikes.
  bounded_go_quality = "GOMEMLIMIT=3GiB SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 go run ./scripts/check-go-quality.go"
}

# Stage 0: Contract-First Worker.
# Freezes shared interfaces, DTOs, error codes, and a mock call-chain smoke test before tests/impl start.
worker "feature_contracts" {
  upstream         = source.repo
  sandbox          = sandbox.go_dev
  harness          = harness.copilot
  model_provider   = model_provider.work
  model            = var.work_model
  reasoning_effort = var.work_reasoning_effort
  writable_paths   = var.contract_writable_paths

  system_prompt = <<-EOT
    You are the Contract-First Worker in a Contract-First + Two-Worker Test-First pipeline.
    1. Define and freeze all shared public interfaces, DTOs, query projections, and error codes required by the task so downstream test and implementation workers compose cleanly without cross-layer signature mismatches.
    2. Add minimal compilable stubs ONLY where required for downstream packages to compile.
    3. Author a mock-based end-to-end call-chain smoke test simulating the full cross-layer invocation flow (verifying signatures, JSON wire round-trips, and error/auth contracts compose cleanly).
    4. Write a concise contract inventory and verification summary to ${artifact("summary").path}.
  EOT

  prompt = var.task_prompt

  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "Frozen interfaces, DTOs, error codes, and mock call-chain smoke test summary."
    required    = true
    non_empty   = true
  }

  qc {
    harness          = harness.codex
    model_provider   = model_provider.qc
    model            = var.qc_model
    reasoning_effort = var.qc_reasoning_effort
    max_qc_rounds    = 3

    gatekeeper "go_quality" {
      command                = ["sh", "-c", local.bounded_go_quality]
      working_dir            = "."
      timeout                = "10m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    criteria = {
      contracts_complete = "Verify all shared interfaces, DTOs, error codes, and wire shapes required by the task are frozen accurately and verified by a compiling mock call-chain smoke test. Minimal unimplemented stubs are expected at this stage."
      scope_clean        = "Verify edits stay strictly within contract_writable_paths and summary.md documents the frozen contract inventory."
    }
  }
}

# Stage 1: Test-Author Worker on the stronger reasoning / QC model.
# Front-loads blueprint & bug-repro coverage with t.Skip("pending implementation in next worker").
worker "feature_tests" {
  upstream         = worker.feature_contracts
  sandbox          = sandbox.go_dev
  harness          = harness.codex
  model_provider   = model_provider.qc
  model            = var.qc_model
  reasoning_effort = var.qc_reasoning_effort
  writable_paths   = var.test_writable_paths

  import_artifact "contracts_summary" {
    sources = [worker.feature_contracts.artifact.summary]
  }

  system_prompt = <<-EOT
    You are the Test-Author Worker in a Contract-First + Two-Worker Test-First pipeline.
    Read the frozen contract summary at ${import_artifact.contracts_summary.path}.
    Translate the task specification into concrete reproduction, positive, negative, and boundary tests
    using the 4-method checklist (boundary values, equivalence classes, dataflow/state transitions, exploratory edge cases):
    1. NEVER put `t.Skip` on line 1 of a test: run the full fixture setup and production trigger FIRST (proving the fixture is valid and reproduces the pre-fix state), and place `t.Skip("pending implementation in next worker")` ONLY immediately before the post-fix assertions.
    2. Include at least ONE production-seam test exercising the real public entrypoint through production assembly/builders (not just isolated helpers).
    3. Cover the 3 high-yield blind spots where applicable: principal/session switch isolation, in-flight async/cancel/duplicate-retry idempotency, and real cross-boundary wire shapes (RPC error transport, URL encoding, JSON `[]` vs `null`).
    4. Respect `worker.feature_impl`'s `writable_paths` boundary: verify any read-only dependency already supports the asserted hook instead of requiring out-of-scope edits.
    Write a concise test plan and coverage summary to ${artifact("summary").path}.
  EOT

  prompt = var.task_prompt

  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "Test-Author coverage matrix and pending t.Skip markers."
    required    = true
    non_empty   = true
  }

  qc {
    harness          = harness.codex
    model_provider   = model_provider.qc
    model            = var.qc_model
    reasoning_effort = var.qc_reasoning_effort
    max_qc_rounds    = 3

    gatekeeper "go_quality" {
      command                = ["sh", "-c", local.bounded_go_quality]
      working_dir            = "."
      timeout                = "10m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    criteria = {
      test_coverage = "PRAGMATIC TEST-QC CALIBRATION: Verify broad blueprint/bug-repro coverage (positive, negative, and realistic boundary cases) and that pending assertions use t.Skip(\"pending implementation in next worker\") while compiling cleanly. Unless security/privacy-related, downgrade requests for obscure or contrived edge cases to nit so Test-Author converges in 1 round."
      scope_clean   = "Verify edits stay strictly within test_writable_paths and summary.md accurately lists the added test cases."
    }
  }
}

# Stage 2: Implementation Worker on the fast work model.
# Removes every t.Skip from feature_tests and implements the feature/fix without weakening assertions.
worker "feature_impl" {
  upstream         = worker.feature_tests
  sandbox          = sandbox.go_dev
  harness          = harness.copilot
  model_provider   = model_provider.work
  model            = var.work_model
  reasoning_effort = var.work_reasoning_effort
  writable_paths   = var.impl_writable_paths

  import_artifact "contracts_summary" {
    sources = [worker.feature_contracts.artifact.summary]
  }

  import_artifact "test_summary" {
    sources = [worker.feature_tests.artifact.summary]
  }

  system_prompt = <<-EOT
    You are the Implementation Worker in a Contract-First + Two-Worker Test-First pipeline.
    Read the frozen contracts at ${import_artifact.contracts_summary.path} and the Test-Author summary at ${import_artifact.test_summary.path}.
    Remove ALL `t.Skip("pending implementation in next worker")` markers added by `worker.feature_tests`
    and implement the feature/fix until every test and gatekeeper passes.
    NON-NEGOTIABLE: Do NOT delete or weaken Test-Author assertions unless you prove a genuine spec contradiction in ${artifact("summary").path}.
    Write a concise implementation and verification summary to ${artifact("summary").path}.
  EOT

  prompt = var.task_prompt

  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "Implementation summary, modified files, and verification results."
    required    = true
    non_empty   = true
  }

  qc {
    harness          = harness.codex
    model_provider   = model_provider.qc
    model            = var.qc_model
    reasoning_effort = var.qc_reasoning_effort
    max_qc_rounds    = 5

    gatekeeper "go_quality" {
      command                = ["sh", "-c", local.bounded_go_quality]
      working_dir            = "."
      timeout                = "10m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    criteria = {
      no_weakened_tests  = "Verify every `t.Skip(\"pending implementation in next worker\")` from worker.feature_tests was removed and NO Test-Author assertion was deleted or weakened without a proven spec contradiction in summary.md."
      correctness_scoped = "Verify production code satisfies the task goal cleanly with no real engineering/logic/security defects. For every blocker, provide an actionable repair_hint and a concrete regression test case."
    }
  }
}

preserve "feature_branch" {
  upstream = worker.feature_impl
}
