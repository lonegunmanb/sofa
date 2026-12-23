# Copilot + Antigravity (`agy`) Self-Hosting Template (`copilot-agy-self-host`)

This template runs a cross-harness self-hosting pipeline on **sofa** (`runtime = "host"` in `sofa server --dev` mode):

1. **Ordered Slice Planning (`worker.plan_slices` + `go_tool.submit_slice_plan`)**: `harness.copilot` + `model_provider.work` inside `sandbox.go_dev` reads `var.slice_prompt` and submits an ordered `Slices []SlicePlan` list (`{ name, prompt }`) through the custom terminate tool `go_tool.submit_slice_plan`, which rejects empty plans, empty entries, and duplicate slice names. The accepted output becomes `worker.plan_slices.result`.
2. **Serialized Slice Implementation (`serialized_worker.implement_slices`)**: The plan is expanded with `jsondecodewithtype(worker.plan_slices.result, object({ slices = list(object({ name = string, prompt = string })) }))`. Slices run strictly in declaration order and each slice starts from the commit published by the previous slice — the ordering *is* the contract, so no re-resolution of branches happens between slices. Each slice is restricted to `var.writable_paths` and must produce `summary.md`.
3. **Deterministic Cross-Platform Gatekeeper (`go_quality`)**: Runs `go run ./scripts/check-go-quality.go` (`gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`) inside `sandbox.go_dev` with `require_clean_worktree = true` before the LLM audit.
4. **Independent Cross-Harness Read-Only QC (`qc`)**: `harness.agy` (`model_provider = null`, `model = "gemini-4-carbon-medium"`) auditing the isolated read-only shallow clone and `summary.md` via local signed-in `agy acp` (or `GEMINI_API_KEY` when `var.agy_gemini_api_key_ref` is set).
5. **Delivery & Preservation (`local.slice_after_steps`, `preserve.integration_branch`)**: Each slice's `after` chain is assembled from four boolean toggles (see below). With delivery disabled the slices chain locally and `preserve.integration_branch` keeps the final branch; with delivery enabled each slice is delivered as its own pull request and merged before the next slice starts.

> **Recommended patterns:** See [`examples/README.md`](../README.md) and [`examples/two-worker-test-first`](../two-worker-test-first) for the **Two-Worker Test-First (`*_tests` → `*_impl`)**, **Contract-First**, and **Incremental Gatekeeper** production patterns.

---

## Delivery Modes & Toggles

`local.slice_after_steps` assembles the ordered `after` chain
`trap.human.review_code` -> `action.github_pr.upsert_pr` -> `trap.human.review_pr` -> `trap.github_pr.wait_merged`,
and four `bool` variables (all defaulting to `false`) decide which steps mount:

| Variable | Effect when `true` |
|---|---|
| planning-approval toggle | Mounts `trap.human.approve_plan` between planning and implementation (`worker.plan_slices.after`) so a human signs off on the ordered plan. |
| `review_before_pr` | Mounts `trap.human.review_code` after each slice's QC pass, before its pull request is opened or updated. |
| `enable_pr_delivery` | Delivers each slice through `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged` instead of chaining locally. No downstream `merge` block is involved. |
| `review_pr` | Mounts `trap.human.review_pr` after the pull request is opened/updated and before waiting for merge (only meaningful with `enable_pr_delivery = true`). |

| Mode | Configuration | Result |
|---|---|---|
| **Local chaining** (default) | all toggles `false` | Slices run back to back on one branch; `preserve.integration_branch` keeps the final branch. |
| **Per-slice GitHub PR delivery** | `enable_pr_delivery = true` (optionally `review_before_pr` / `review_pr` / planning approval) | Every slice opens or updates a PR (`upsert_pr` reuses the same PR for the same head branch, so a QC `checks_failed` rework updates rather than duplicates it), waits for merge, and the next slice branches from the merge commit. |

The pipeline plan therefore contains exactly these nodes: `go_tool.submit_slice_plan`, `worker.plan_slices`, `serialized_worker.implement_slices`, `trap.human.approve_plan`, `trap.human.review_code`, `action.github_pr.upsert_pr`, `trap.human.review_pr`, `trap.github_pr.wait_merged`, and `preserve.integration_branch`.

## Source Credentials (`git_token_ref`)

`source.repo` forwards `token_ref = var.git_token_ref`, and `var.git_token_ref` defaults to
`null`. The default local-chaining mode therefore needs **no** GitHub credential: it plans and
resolves against a local Git directory path or an SSH remote without `GITHUB_TOKEN` in the
environment.

Set `git_token_ref` to the managed secret name holding a GitHub token when
`enable_pr_delivery = true`. `action.github_pr.upsert_pr` declares no `env_refs`; it
authenticates the GitHub REST API through
`into = { url, address = source.repo.address, branch }`, where `into.address` makes the
runtime resolve `source.repo`'s token. Without that binding (or a pre-materialized
`GITHUB_TOKEN` in the action environment) the upsert fails and the slice can never reach
`wait_merged`.

## Outputs

`outputs.sofa.hcl` exports the handoff pair produced by the last implemented slice:

- `final_commit_sha` — `serialized_worker.implement_slices.commit_sha`
- `final_branch` — `serialized_worker.implement_slices.work_branch`

---

## 1. Install Local Host Plugins (`copilot` + `agy`)

From the `sofa` repository root, install both `sofa-harness-copilot` and `sofa-harness-agy` for your host OS/architecture into `~/.sofa/plugins`:

```bash
go run ./scripts/install-local-plugins.go -host
```

Ensure you have signed in once via `agy` (or `agy acp --login`), or set `agy_gemini_api_key_ref = "GEMINI_API_KEY"` for API-key mode.

---

## 2. Configure `copilot.auto.sofavars` & Generate a Plan

Edit `examples/copilot-agy-self-host/copilot.auto.sofavars` (`*.sofavars` is gitignored) with your `work_*` model provider settings, `slice_prompt`, and the four delivery toggles, then initialize and inspect the compiled plan:

```bash
go run ./cmd/sofa init ./examples/copilot-agy-self-host --state-dir ./examples/copilot-agy-self-host/.sofa
go run ./cmd/sofa plan --state-dir ./examples/copilot-agy-self-host/.sofa --out ./examples/copilot-agy-self-host/.sofa/self-host.sofaplan
```

---

## 3. Start `sofa server --dev` & Apply

```bash
go run ./cmd/sofa server --dev
go run ./cmd/sofa apply ./examples/copilot-agy-self-host
```
