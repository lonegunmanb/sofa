# Canonical sofa self-hosting & issue-fix workflow template.
# Copy this directory into an untracked local workspace (e.g. examples/copilot-<task>/),
# supply a local *.auto.sofavars file (NEVER commit credentials or *.auto.sofavars),
# customize the worker/merge blocks, and run `sofa init . && sofa plan --out <name>.sofaplan`.
#
# Standards encoded in this template:
# - Shared podman sandbox (`localhost/sofa-dev:go1.27-node22`, pre-warmed GOCACHE/gopls/rg/jq/uv)
#   with read-only `/go/pkg/mod` mount.
# - Relaxed checkpoint cadence (`checkpoint_interval = "30m"`, `checkpoint_every_tool_calls = 600`).
# - Both `golang-refactoring` and `golang-gopls` skills enabled on Go workers.
# - First-pass quality discipline:
#     1. Pre-edit Old-Path Parity Table in `plan.md`
#     2. Three mandatory negative/adversarial test categories in `tasks.md`
#     3. 2-minute pre-submit self-diff audit
#     4. Mandatory `## Production Wiring` and `## Rerun & Compat Tests` slots in `summary.md`
# - Fast test loop: targeted `-run TestXxx` during edits, changed-pkg `go test` + `golangci-lint`
#   before `sofa_complete_work` (leave full `scripts/check-go-quality.go` to the QC Gatekeeper).
# - Restrained QC (`max_qc_rounds = 10`, `duo_review` `max_arbitrations = 5`) forbidden from
#   re-running `scripts/check-go-quality.go` or full-repo `go test ./...`.

source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = var.git_token_ref
}

sandbox "podman_dev" {
  runtime = "podman"
  image   = var.work_sandbox_image

  container_nesting {}

  dynamic "mount" {
    for_each = var.go_mod_cache_dir != null ? [var.go_mod_cache_dir] : []
    content {
      source    = mount.value
      target    = "/go/pkg/mod"
      read_only = true
    }
  }
}

harness "codex" {
  env_refs = merge(
    var.proxy_url_ref != null ? {
      HTTP_PROXY  = var.proxy_url_ref
      HTTPS_PROXY = var.proxy_url_ref
      http_proxy  = var.proxy_url_ref
      https_proxy = var.proxy_url_ref
    } : {},
    var.no_proxy_ref != null ? {
      NO_PROXY = var.no_proxy_ref
      no_proxy = var.no_proxy_ref
    } : {},
  )

  options = {
    auth_mode  = "provider"
    wire_api   = "responses"
    web_search = "disabled"
  }
}

harness "copilot" {
  env_refs = merge(
    var.proxy_url_ref != null ? {
      HTTP_PROXY  = var.proxy_url_ref
      HTTPS_PROXY = var.proxy_url_ref
      http_proxy  = var.proxy_url_ref
      https_proxy = var.proxy_url_ref
    } : {},
    var.no_proxy_ref != null ? {
      NO_PROXY = var.no_proxy_ref
      no_proxy = var.no_proxy_ref
    } : {},
  )
}

model_provider "work" {
  type        = var.work_provider_type
  endpoint    = var.work_api_url
  wire_api    = "responses"
  api_key     = var.work_api_key
  api_key_ref = var.work_api_key_ref
}

model_provider "qc" {
  type             = var.qc_provider_type
  endpoint         = var.qc_api_url
  wire_api         = var.qc_wire_api
  api_key          = var.qc_api_key
  api_key_ref      = var.qc_api_key_ref
  bearer_token     = var.qc_bearer_token
  bearer_token_ref = var.qc_bearer_token_ref
  headers = {
    "x-openai-actor-authorization" = "local-image-extension"
  }
}

# Pairwise distinct (harness, model):
#   qc      = (codex,   gpt-6.3-astra)
#   expert1 = (copilot, gpt-6.3-astra)
#   expert2 = (copilot, gpt-6.2-sol)
arbitrator "duo_review" "review_board" {
  trigger_after_round = 2
  max_arbitrations    = 5

  expert1 {
    harness          = harness.copilot
    model_provider   = model_provider.qc
    model            = "gpt-6.3-astra"
    reasoning_effort = "high"
  }

  expert2 {
    harness          = harness.copilot
    model_provider   = model_provider.qc
    model            = "gpt-6.2-sol"
    reasoning_effort = "high"
  }
}

locals {
  proxy_prefix   = "HTTP_PROXY=${var.http_proxy_url} HTTPS_PROXY=${var.http_proxy_url} http_proxy=${var.http_proxy_url} https_proxy=${var.http_proxy_url} NO_PROXY=127.0.0.1,localhost no_proxy=127.0.0.1,localhost"
  go_quality_cmd = "${local.proxy_prefix} go run ./scripts/check-go-quality.go"

  go_worker_system_prompt = <<-EOT
    Follow AGENTS.md, .specify/memory/constitution.md, golang-refactoring, golang-gopls, golang-safety, and sofa-adversarial-testing strictly.

    HARD ENGINEERING & SPEED RULES:
    1. **Lint & Boundaries**: Respect root `.golangci.yml` on ALL production Go code (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`). For `nib/` packages, strictly obey `[NIB001]`/`[NIB002]`, `hookspurity`, and `git_free_guard_test.go`.
    2. **Pre-Edit Old-Path Parity Table (plan.md)**: Whenever refactoring or replacing existing wiring/flags/handlers, FIRST run `rg` / `gopls references` on every replaced component and write an explicit `## Old-Path Parity Table` (`Old flag / caller / field -> New destination`) in `plan.md` BEFORE editing production code so zero flags, callers, or response fields are silently dropped.
    3. **Mandatory Negative / Adversarial Tests (tasks.md)**: Every slice MUST include focused unit/integration tests covering all applicable categories:
       - (a) Isolation / boundary negative cases (e.g. external mode zero local actors, cross-namespace isolation, unauthorized/forbidden paths);
       - (b) Rerun / epoch / idempotency / duplicate-registration / stale-replay cases;
       - (c) Existing CLI flag / JSON response field backward-compatibility cases.
    4. **Fast Edit & Test Loop**:
       - Use small focused `apply_patch` hunks for normal code/test edits, and `gopls` (`rename`, `references`, `implementation`, `imports`) for cross-package refactors. Do NOT embed large Go source blocks inside inline `python3 -c` scripts (short `python3` scripts are allowed ONLY for mechanical multi-file search/replace with explicit hit-count assertions).
       - During edit/debug iterations, run ONLY fast targeted `go test ./<changed_pkg> -run TestXxx -count=1`.
       - Before `sofa_complete_work`, verify ONLY `go test -race -count=1 ./<changed_pkg>` + `golangci-lint run ./<changed_pkg>/...` (and `go run ./cmd/nibboundary ./nib/...` if `nib/` was touched). Do NOT repeatedly run full-repo `scripts/check-go-quality.go` inside the worker — the QC Gatekeeper runs it automatically on submission.
    5. **2-Minute Pre-Submit Self-Diff Audit & Mandatory `summary.md` Slots**:
       - Before calling `sofa_complete_work`, inspect `git diff --stat` and verify: (a) every row in `Old-Path Parity Table` is wired; (b) `rg` finds zero leftover direct calls to replaced legacy components in modified files; (c) all caches/keys are scoped by `(namespace, epoch/generation)`.
       - `summary.md` (written to `/.sofa/artifacts/summary.md`) MUST contain:
         - `## Production Wiring`: each new/modified type or function with its exact production caller `file:line`;
         - `## Rerun & Compat Tests`: exact `TestXxx` names and pass results covering isolation, rerun/idempotency, and backward compatibility.
    6. **Checkpoints**: Only call `sofa_checkpoint` after meaningful milestones or when prompted by the checkpoint gate (~every 30m). Never run `git commit` or `git push`.
  EOT

  go_qc_criteria = {
    spec_and_boundary  = "RESTRAINED & EXHAUSTIVE FIRST-PASS QC (NON-NEGOTIABLE): Inspect summary.md (including `## Production Wiring` and `## Rerun & Compat Tests`) and git diff against the assigned slice's ORIGINAL requirements ONLY. Verify `.golangci.yml` compliance (`funlen <= 80`, `gocognit <= 30`), `nib` boundary / git-free rules where applicable, and sibling isolation. STRICTLY FORBIDDEN: scope creep, unrequested requirements, or drip-feeding defects across rounds. On Round 1, DO NOT stop after finding the first 1-2 blockers — complete the FULL audit across all requirements, modified files, and edge cases in one pass and report ALL defects together. On Round >= 2, STRICTLY CONVERGE: verify ONLY that previously reported blockers are fixed; you MAY reject for a new issue ONLY if it is a regression or new defect directly introduced by the worker's fix diff itself (do NOT raise pre-existing issues missed in Round 1). Do NOT require in-sandbox git commit/push."
    behavior_and_tests = "EXHAUSTIVE BATCH REPRODUCTION (NO DRIP-FEEDING): Gatekeepers (`scripts/check-go-quality.go`) have ALREADY run and passed ALL existing unit/integration tests for every affected package (with `-race`, `golangci-lint`, `CGO_ENABLED=0 go build ./...`, and `nibboundary`) on this exact frozen commit — DO NOT re-run `scripts/check-go-quality.go` or ANY existing `go test` suites! ZERO-CGO POLICY: We do NOT use CGo (`import \"C\"` is forbidden by `.golangci.yml` and `CGO_ENABLED=0 go build ./...`) — NEVER construct CGo test fixtures or require CGo handling. REALISTIC CALLER CONTRACT & BLOCKER-ONLY: Counterexamples MUST respect realistic caller/protocol contracts — NEVER reject based on synthetic mocks that violate fundamental upstream guarantees (e.g. artificially hanging an active gRPC `Send` forever while concurrently queuing multiple RPCs and calling `Close`) or out-of-scope minor shutdown/latency jitter (e.g. a few-second non-hanging pipe drain). Only reject for real spec violations, crashes/permanent deadlocks, data corruption, or security flaws; log non-blocking nits as notes without issuing `revise`. When auditing behavior, design ONE consolidated table-driven overlay test covering ALL suspected gaps at once (positive, isolation/boundary, rerun/idempotency, redaction/security, backward-compat) and run it ONCE so every real blocker and its required regression test matrix are reported together in a single round. Because temporary overlay tests are invisible to the worker, for EVERY failing test case that triggers a rejection you MUST include a concrete, self-contained test case specification inside the issue's `evidence` / `repair_hint` (test name, exact input/fixture setup, edge-case values, and expected vs actual assertions) so the worker can reproduce and lock in the exact regression test on the first try."
  }
}

# Example worker block — duplicate and customize per slice (for high-complexity SWU >= 10
# core-wiring slices, consider setting `model = var.heavy_work_model` with `model_provider.qc`).
worker "example_slice" {
  upstream                    = source.repo
  sandbox                     = sandbox.podman_dev
  harness                     = harness.codex
  model_provider              = model_provider.work
  model                       = var.work_model
  reasoning_effort            = var.work_reasoning_effort
  writable_paths              = ["**"]
  skill_directories           = ["/workspace/.agents/skills"]
  skills                      = ["golang-refactoring", "golang-gopls", "golang-safety", "sofa-adversarial-testing"]
  checkpoint_interval         = "30m"
  checkpoint_every_tool_calls = 600
  system_prompt               = local.go_worker_system_prompt

  prompt = <<-EOT
    Implement <SLICE_OR_ISSUE_ID> strictly following <BLUEPRINT_OR_ISSUE_SPEC>.

    Requirements:
    - Create Spec-First artifacts under `specs/<slice-dir>/` (`spec.md`, `plan.md` with `## Old-Path Parity Table`, `tasks.md` with negative tests and all tasks ticked `[x]`).
    - Write `summary.md` to `${artifact("summary").path}` including `## Production Wiring` and `## Rerun & Compat Tests`.
  EOT

  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "Concise change summary containing mandatory `## Production Wiring` (exact production caller file:line) and `## Rerun & Compat Tests` (exact TestXxx names) sections."
    required    = true
    non_empty   = true
  }

  qc {
    harness          = harness.codex
    model_provider   = model_provider.qc
    model            = var.qc_model
    reasoning_effort = var.qc_reasoning_effort
    max_qc_rounds    = 10
    arbitrator       = arbitrator.duo_review.review_board

    gatekeeper "go_quality" {
      command                = ["sh", "-c", local.go_quality_cmd]
      working_dir            = "."
      timeout                = "1h"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    criteria = local.go_qc_criteria
  }
}

preserve "result_branch" {
  upstream = worker.example_slice
}
