# Implementation Plan — Slice 055: Self-Host PR Pipeline & Contract Closure

**Slice key**: `055-self-host-pr-pipeline-and-contract-closure`
**Spec**: [spec.md](./spec.md)
**Blueprint**: `docs/stage5/055-self-host-pr-pipeline-and-contract-closure.md`

## 1. Scope summary

Example-only + test-only + docs-only slice. No production Go logic changes: the `serialized_worker`
schema (`internal/worker/spec/serialized.go`), planner export (`internal/planner/export.go`),
apply/eval (`internal/applyeval`), and RunActor rolling runtime (`internal/actor/run/after_chain.go`)
were frozen and implemented by `054a`/`054b`. This slice:

1. Rewrites `examples/copilot-agy-self-host/{main,variables,outputs}.sofa.hcl` and its `README.md`.
2. Adds `internal/planner/self_host_example_test.go` (Tier 1 plan validation).
3. Adds `internal/actor/run/self_host_pipeline_test.go` (Tier 2 end-to-end PR progression).
4. Updates `examples/examples_test.go` round-trip test to the new shape.
5. Closes the active documentation contracts.

## 2. Technical approach

### 2.1 Ordered slice plan (US1)

`go_tool "submit_slice_plan"` is a **typed** Go tool (`source` heredoc), decoded by the existing
`go_tool` schema. `SlicePlan{Name, Prompt}` with JSON tags; `Input.Slices` / `Output.Slices` are
`[]SlicePlan`. Validation is deterministic Go code inside `Invoke` — not an LLM prompt — satisfying
Constitution IV. No new `internal/` code: `go_tool` typed invocation already exists.

### 2.2 Planning worker → serialized worker (US2)

`worker "plan_slices"` keeps `terminate_tool_id = go_tool.submit_slice_plan.id` (the terminate-tool
mechanism already exists) and gains an optional `after` expression.

`serialized_worker "implement_slices"` uses the frozen `workers` expression contract from `054a`:
a `for` comprehension over `jsondecodewithtype(worker.plan_slices.result, object({...}))`. Per
`internal/worker/spec/serialized.go` the block accepts `upstream`, `workers`, `workers_expr`, and
rejects `parallelism` / `serial`.

Per `internal/applyeval` the `workers` list is evaluated once after the upstream plan worker
completes, producing ordered instances; `internal/actor/run/after_chain.go` chains slice `i` from
slice `i-1`'s published pair.

### 2.3 `after` chain via `concat` (US3)

`local.slice_after_steps` is a single `concat(...)` of four conditional list expressions guarded by
the four `bool` variables. `concat` and the ternary conditional operator are native `golden`/HCL
capabilities — no custom evaluation. `serialized_worker` per-instance `after` is already resolved by
`expandedInstanceAfterExpr` in `after_chain.go`.

Order is contractual: `review_code` → `upsert_pr` → `review_pr` → `wait_merged`.

### 2.4 Outputs (US4)

`serialized_worker.<name>.commit_sha` / `.work_branch` are published attributes of the serialized
worker aggregate (last slice's pair), asserted in `examples_test.go` and exercised by the Tier 2
test.

### 2.5 Tier 1 planner test (US1–US4)

`internal/planner/self_host_example_test.go` mirrors `examples/examples_test.go` but lives in
`internal/planner` so it can assert the *exported plan* directly:

```go
project.Init(dir)
config.LoadDirectoryContext(...)
planner.NewSofaConfig(..., golden.CliFlagAssignedVariables{...})
cfg.RunPlan()
cfg.ExportPlan()
```

Assertions read `plan.Nodes` (top-level FQKs) and the exported `after`/`upstream_expr` fields.

### 2.6 Tier 2 integration test (PR progression)

Extend `itAfterChainOptions` (in `internal/actor/run/run_integration_test.go`) with
`actionGitHubAPIBase string` and `actionHTTPClient *http.Client`, forwarded into
`daemon.Options.ActionGitHubAPIBase` / `ActionHTTPClient` (already present in
`internal/worker/daemon/daemon.go`).

In-memory `httptest.Server` implements the minimum GitHub surface used by
`internal/action/runtime/github_client.go` and `internal/trap/runtime/github_pr_handler.go`:

| Method + path | Behavior |
|---|---|
| `GET /repos/{o}/{r}/pulls?state=open&head=...` | empty first, then PR #1 |
| `POST /repos/{o}/{r}/pulls` | create PR #1 |
| `PATCH /repos/{o}/{r}/pulls/1` | update PR #1 (same PR reused) |
| `GET /repos/{o}/{r}/pulls/1` | open → merged with `merge_commit_sha` |
| `GET /repos/{o}/{r}/commits/{sha}/check-runs` | first `failure`, after rework `success` |
| reviews / comments endpoints | as required by the handler |

Real dependencies are never mocked away: real bare Git repo (`initBareRepoForRunIT`) and real
`daemon.Options` / RunActor decision API. Container runtime gated by
`requireAfterChainITRuntime`.

The HCL declares a `rework` block on `trap "github_pr" "wait_merged"` with
`on = ["checks_failed"]` targeting slice-0, so the first failed poll reruns slice-0 on the same
branch and `upsert_pr` `PATCH`es PR #1.

### 2.7 Documentation closure (US5)

Six surgical rewrites in `docs/hcl-contract.md` (L18, L329, L345, L350, L415, L446), plus the
self-host sections of `README.md` / `readme-en.md` (~L180, L260–L356). Historical archives are
untouched. Verification is the frozen grep returning no output.

## 3. Files touched

| File | Change |
|---|---|
| `specs/055-*/**` | NEW spec artifacts |
| `examples/copilot-agy-self-host/main.sofa.hcl` | rewrite pipeline |
| `examples/copilot-agy-self-host/variables.sofa.hcl` | +4 bools, −`parallelism` |
| `examples/copilot-agy-self-host/outputs.sofa.hcl` | `final_commit_sha` / `final_branch` |
| `examples/copilot-agy-self-host/README.md` | rewrite narrative |
| `examples/examples_test.go` | update round-trip test |
| `internal/planner/self_host_example_test.go` | NEW Tier 1 |
| `internal/actor/run/self_host_pipeline_test.go` | NEW Tier 2 |
| `internal/actor/run/run_integration_test.go` | extend `itAfterChainOptions` |
| `docs/hcl-contract.md` | 6 legacy-token rewrites |
| `README.md`, `readme-en.md` | self-host section rewrite |

## 4. Constitution Check

| Principle | Status | Evidence |
|---|---|---|
| I. Spec-First Delivery | ✅ PASS | `spec.md`, `plan.md`, `data-model.md`, `contracts/`, `tasks.md` authored before any HCL/test/doc edit. |
| II. Strict TDD | ✅ PASS | `tasks.md` lists Tier 1 + Tier 2 failing test tasks before the example/README implementation tasks; Red output captured. |
| III. Pure Core & Real-Dependency Boundaries | ✅ PASS | Tier 1 test exercises only pure planning; Tier 2 drives the real Dapr RunActor + real bare Git repo + real `daemon.Options`. Only the *external SaaS* (GitHub) is an `httptest.Server`, which is the sanctioned boundary substitution (third party cannot be run locally); no CLI/daemon internals mocked. |
| IV. Runtime Enforcement Over Prompt Trust | ✅ PASS | Slice-plan validation is Go code returning typed `Issue` codes; PR/merge acceptance comes from polled GitHub state and exact commit SHAs, never agent prose. |
| V. Single-Node & Distributed Parity | ✅ PASS | No runtime semantics change; the example and both tests consume the existing parity-preserving contracts. |
| VI. Research-First & Surgical Sizing | ✅ PASS | `serialized_worker`/`after`/`action.github_pr`/`trap.github_pr` all inspected and reused; zero `golden` capability re-implemented (`concat`, conditional lists, `for`, `jsondecodewithtype` used natively); slice is single-purpose (one example + its tests + doc closure). |

## 5. Complexity Tracking

| Item | Justification |
|---|---|
| Tier 2 test declares its own HCL instead of loading `examples/copilot-agy-self-host` | The example defaults all four toggles to `false`; the integration test must exercise the PR delivery path, so it declares an equivalent graph with the toggles resolved to `true` (and a `rework` block for the `checks_failed` path) while still reusing the same block shapes. |
| `httptest.Server` in place of live GitHub | GitHub.com is an external SaaS that cannot be provisioned locally; the runtime already exposes `daemon.Options.ActionGitHubAPIBase` / `ActionHTTPClient` precisely for this injection. Payload shapes are reused from `internal/action/runtime/github_pr_handler_test.go`. |
| `itAfterChainOptions` extended rather than a bespoke env helper | Reuses `startAfterChainITEnvWithOptions` / `requireAfterChainITRuntime` / `initBareRepoForRunIT`, avoiding duplicating the integration harness. |

## 6. Verification commands

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
go test -tags=integration ./internal/actor/run/ -run TestIntegration_SelfHostPipeline -count=1
```

Plus the doc grep, which must print nothing:

```bash
grep -rn 'based_source\|human_approval\|dynamic "worker"\|serial = bool' \
  docs/hcl-contract.md docs/architecture-contract.md README.md readme-en.md
```
