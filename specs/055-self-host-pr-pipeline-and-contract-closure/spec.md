# Feature Specification — Slice 055: Self-Host PR Pipeline & Contract Closure

**Slice key**: `055-self-host-pr-pipeline-and-contract-closure`
**Blueprint**: `docs/stage5/055-self-host-pr-pipeline-and-contract-closure.md`
**Upstream contract (frozen, already merged)**: `specs/054a-*` (`serialized_worker` schema) and
`specs/054b-*` (`serialized_worker` apply/eval + RunActor rolling runtime).

This slice upgrades the repository self-hosting workflow
`examples/copilot-agy-self-host/` from the legacy `dynamic_worker` + `map[string]string` slice plan
to the first-class `serialized_worker` + ordered `Slices []SlicePlan` pipeline, wires a configurable
`after` chain behind four boolean switches, adds two tests (plan validation + end-to-end PR
progression), and closes the active documentation contracts so no legacy `based_source`,
`human_approval`, `dynamic "worker"`, or `serial = bool` syntax remains in `docs/hcl-contract.md`,
`docs/architecture-contract.md`, `README.md`, or `readme-en.md`.

## 1. Problem statement

The self-hosting example still models slice planning as an unordered `map[string]string` and
implements slices with `dynamic_worker` (unordered, parallel-capable) plus a downstream
`merge "integrate"`. That shape cannot express the blueprint's ordered, strictly serial delivery
pipeline where slice `i` starts from slice `i-1`'s published merge commit. `054a`/`054b` already
froze and implemented `serialized_worker`; this slice consumes it and upgrades the example, its
tests, and the active documentation.

## 2. User stories

### US1 — Ordered slice plan via `go_tool "submit_slice_plan"` (P1)

As a workflow author I declare a typed tool whose input/output is `Slices []SlicePlan` where
`SlicePlan = { Name, Prompt }`. The tool trims every entry, rejects an empty list
(`EMPTY_SLICES`), rejects any empty name/prompt (`EMPTY_SLICE_ENTRY`), and rejects duplicate
names (`DUPLICATE_SLICE_NAME`). Declaration order is preserved end to end.

**Acceptance criteria**

1. `Input` and `Output` both carry `Slices []SlicePlan` with JSON tags `name` / `prompt`.
2. A non-empty, unique, trimmed list is accepted and returned in the same order.
3. Empty list, empty entry, and duplicate name each return `Accepted: false` with the frozen issue
   code and never panic.

### US2 — `worker "plan_slices"` → `serialized_worker "implement_slices"` (P1)

As a workflow author the planning worker optionally mounts `trap.human.approve_plan` via
`after = var.plan_human_approval ? [trap.human.approve_plan] : []`, and its result feeds a
`serialized_worker` whose `workers` list is built from `jsondecodewithtype(worker.plan_slices.result,
object({ slices = list(object({ name = string, prompt = string })) })).slices`.

**Acceptance criteria**

1. `serialized_worker "implement_slices"` declares `upstream = worker.plan_slices` and one slice per
   planned entry, in declaration order.
2. `worker "plan_slices"` keeps `terminate_tool_id = go_tool.submit_slice_plan.id` and a
   `system_prompt` instructing `submit_slice_plan` with
   `{"slices": [{"name": "<key>", "prompt": "<detailed slice prompt>"}]}`.
3. The example no longer declares `dynamic_worker "implement_slices"` or `merge "integrate"`.

### US3 — Configurable `after` chain via `local.slice_after_steps = concat(...)` (P1)

As a workflow author I control the per-slice delivery chain with four `bool` variables, all
defaulting to `false`:

| Variable | Effect when `true` |
|---|---|
| `plan_human_approval` | mount `trap.human.approve_plan` after planning |
| `review_before_pr` | mount `trap.human.review_code` after each slice's QC |
| `enable_pr_delivery` | deliver each slice through `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged` |
| `review_pr` | mount `trap.human.review_pr` after the PR is opened/updated and before waiting for merge |

`local.slice_after_steps` is built with the frozen HCL `concat(...)` expression:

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

**Acceptance criteria**

1. With all toggles `false`, each slice's `after` resolves to `[]` and `worker.plan_slices`'s
   `after` resolves to `[]`.
2. With all toggles `true`, `worker.plan_slices`'s `after` resolves to
   `[trap.human.approve_plan]` and each slice's `after` resolves, in order, to
   `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]`.
3. The `parallelism` variable is removed (a `serialized_worker` rejects `parallelism`).

### US3b — Credential wiring: token-free default, authenticated PR delivery (P1)

As a workflow author I run the example offline with **no** GitHub token in the environment, and
only supply a credential when PR delivery is actually exercised.

**Acceptance criteria**

1. `variable "git_token_ref"` is `type = string` with `default = null`, forwarded to
   `source.repo.token_ref`; a `null` `token_ref` is schema-legal, so the default (all toggles
   `false`, local slice chaining, `preserve` keeping the final branch) resolves `source.repo`
   without consulting any credential store.
2. Setting `git_token_ref` makes the token available to the run (e.g. via a run-scoped override)
   and the resolved value reaches the decorated Git adapter.
3. `action "github_pr" "upsert_pr"` declares
   `into = { url = source.repo.url, address = source.repo.address, branch = var.base_branch }`.
   `into.address` is the binding through which the handler resolves `source.repo`'s token; the
   action declares no `env_refs`, so without it PR delivery cannot authenticate at all.
4. A Tier-1 test exercises the real `github_pr` handler with the evaluated shipped action config
   and asserts the REST request carries the source-resolved token, and a second Tier-1 test proves
   `resolvePlanSources` succeeds for a local path with no credential and rejects a *declared but
   unresolved* `token_ref` that a run override then satisfies.

### US4 — Outputs `final_commit_sha` / `final_branch` (P2)

As a workflow author I read the pipeline result from two outputs:

```hcl
output "final_commit_sha" {
  description = "Final Git commit SHA produced by the last implemented slice."
  value       = serialized_worker.implement_slices.commit_sha
}

output "final_branch" {
  description = "Managed Git branch containing the final implemented slice."
  value       = serialized_worker.implement_slices.work_branch
}
```

**Acceptance criteria**

1. Both outputs exist and resolve to the last slice's published pair.
2. `preserve "integration_branch" { upstream = serialized_worker.implement_slices }` protects the
   final branch.

### US5 — Active-document contract closure (P2)

As a maintainer I require that the active documentation contracts contain no legacy syntax.

**Acceptance criteria**

1. `grep -rn 'based_source\|human_approval\|dynamic "worker"\|serial = bool' docs/hcl-contract.md
   docs/architecture-contract.md README.md readme-en.md` returns no output.
2. `README.md` / `readme-en.md` self-host sections show the `serialized_worker` pipeline and the
   `final_commit_sha` / `final_branch` outputs instead of `worker.implement_slice` /
   `dynamic_worker` / `merge.integrate`.
3. Historical archives (`docs/stage1`–`docs/stage5`, `specs/001`–`specs/044`) are untouched.

## 3. End-to-end PR progression (Tier 2 integration)

`TestIntegration_SelfHostPipeline_TwoSlicePRProgression` drives the real Dapr Actor boundary against
a real bare Git remote and an in-memory `httptest.Server` GitHub API:

1. Plan worker invokes `submit_slice_plan` with two slices; slice-0 writes `pkg/foo/foo.go`.
2. Slice-0's `after` chain opens PR #1; the first `wait_merged` poll returns `checks_failed` and
   routes `rework` back to slice-0.
3. The rerun of the same branch `PATCH`es the **same** PR #1; the merge publishes `merge_commit_sha`.
4. Slice-1 starts from that exact SHA, reads `pkg/foo/foo.go`, writes `pkg/foo/bar.go`, and PR #2
   merges.
5. `RunStatusSucceeded`; the bare repo tree at the final commit contains both files; outputs equal
   the last slice's pair; exactly one `POST /pulls` and at least one `PATCH /pulls/1`.

## 4. Out of scope

- No change to `internal/worker/spec/serialized.go`, `internal/applyeval`, or
  `internal/actor/run` production logic (frozen by `054a`/`054b`).
- No change to `examples/copilot-self-host` (it legitimately keeps `dynamic_worker`).
- No re-implementation of any `golden` capability (`for_each`, `depends_on`, `precondition`,
  `dynamic`, `concat`, `jsondecodewithtype`).
