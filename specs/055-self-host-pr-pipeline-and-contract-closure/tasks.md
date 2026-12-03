# Tasks — 055 Self-Host PR Pipeline & Contract Closure

Legend: `[ ]` pending · `[x]` done. Every test task precedes its implementation task
(TDD: Red → Green → Refactor). Tests are never optional.

## Phase 0 — Spec-first artifacts

- [x] T001 Create `specs/055-self-host-pr-pipeline-and-contract-closure/spec.md` (US1–US5, acceptance criteria, out-of-scope).
- [x] T002 Create `plan.md` (Constitution Check I–VI + Complexity Tracking).
- [x] T003 Create `data-model.md` (`SlicePlan`, `Input`/`Output`, 4 toggles, after-chain matrix, node set).
- [x] T004 Create `contracts/self-host-pipeline.md` (frozen HCL contract) and `contracts/doc-closure.md` (ban list + rewrite rules).
- [x] T005 Create this `tasks.md`.

## Phase 1 — RED: failing tests first

- [x] T006 Write `internal/planner/self_host_example_test.go` — `TestSelfHostExamplePlansWithAllTogglesOff` asserting zero diagnostics and exactly the nine expected top-level nodes with **no** `merge.integrate` / `dynamic_worker.implement_slices`.
- [x] T007 Write `TestSelfHostExamplePlansWithAllTogglesOn` in the same file — `worker.plan_slices.after == [trap.human.approve_plan]` and each serialized slice `after == [trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]`.
- [x] T008 Write `internal/planner/self_host_example_test.go` case-by-case slice variants covering local chaining (`enable_pr_delivery=false`) and `review_pr` gating.
- [x] T009 Run `go test ./internal/planner/ -run TestSelfHostExample -count=1` and capture the RED failure (example still `dynamic_worker` + `merge`).
- [x] T010 Extend `itAfterChainOptions` in `internal/actor/run/run_integration_test.go` with `actionGitHubAPIBase`, `actionHTTPClient`, `newGitAdapter`; wire into `daemon.Options` and the node `GitAdapter`.
- [x] T011 Write `internal/actor/run/self_host_pipeline_test.go` (`//go:build integration`) — `TestIntegration_SelfHostPipeline_TwoSlicePRProgression` with in-memory `httptest` GitHub API, fake harness calling `submit_slice_plan`, approve-both-traps loop, `checks_failed` → rework → `PATCH` same PR, merge SHA → slice-1, PR #2 merge → `RunStatusSucceeded`.
- [x] T012 Run `go test -tags=integration ./internal/actor/run/ -run TestIntegration_SelfHostPipeline -count=1` and capture the RED failure.

## Phase 2 — GREEN: upgrade the example

- [x] T013 `examples/copilot-agy-self-host/variables.sofa.hcl`: add `plan_human_approval`, `review_before_pr`, `enable_pr_delivery`, `review_pr` (`type = bool`, `default = false`, `description`); remove `variable "parallelism"`.
- [x] T014 `examples/copilot-agy-self-host/main.sofa.hcl`: add `go_tool "submit_slice_plan"` with the `Slices []SlicePlan` program.
- [x] T015 `main.sofa.hcl`: add the four flat `trap`/`action` blocks (`approve_plan`, `review_code`, `upsert_pr`, `review_pr`, `wait_merged`).
- [x] T016 `main.sofa.hcl`: add `locals { slice_after_steps = concat(...) }` in the frozen order.
- [x] T017 `main.sofa.hcl`: add `after` to `worker "plan_slices"` and update its `system_prompt` to emit `{"slices": [...]}`.
- [x] T018 `main.sofa.hcl`: replace `dynamic_worker "implement_slices"` + `merge "integrate"` with `serialized_worker "implement_slices"` (for-comprehension over the plan result) and `preserve "integration_branch"`.
- [x] T019 `examples/copilot-agy-self-host/outputs.sofa.hcl`: replace the three legacy outputs with `final_commit_sha` and `final_branch`.
- [x] T020 Rewrite `examples/copilot-agy-self-host/README.md` (ordered slices, serialized execution, 4 toggles, both modes, 2 outputs, keep commands).
- [x] T021 Update `examples/examples_test.go` `TestCopilotAgySelfHostExampleCompilesAndRoundTripsPlan` to the new shape (no weakened round-trip coverage).
- [x] T022 Run `go test ./internal/planner/ ./examples/ -run 'TestSelfHostExample|TestCopilotAgySelfHost' -count=1` — must be GREEN.

## Phase 3 — Documentation contract closure

- [x] T023 `docs/hcl-contract.md` L18: remove the `based_source` compatibility-alias sentence.
- [x] T024 `docs/hcl-contract.md` L329: remove the `unsupported argument "based_source" in worker block` fixed-error item.
- [x] T025 `docs/hcl-contract.md` L345: remove `dynamic "worker"` from the removed-syntax list (keep `serial`, `iterator`, `content`, `content_template`, `for_each`).
- [x] T026 `docs/hcl-contract.md` L350: delete the `no longer supports dynamic "worker" blocks` bullet.
- [x] T027 `docs/hcl-contract.md` L415: delete the `serialized_worker no longer supports dynamic "worker" blocks` bullet.
- [x] T028 `docs/hcl-contract.md` L446: drop the `unsupported argument "based_source" in merge block` clause.
- [x] T029 Audit `docs/architecture-contract.md`; fix any legacy token.
- [x] T030 Rewrite the `README.md` and `readme-en.md` self-host sections to the new pipeline + outputs.
- [x] T031 Verify `grep -rn 'based_source\|human_approval\|dynamic "worker"\|serial = bool' docs/hcl-contract.md docs/architecture-contract.md README.md readme-en.md` prints nothing.

## Phase 4 — Refactor & gates

- [x] T032 Confirm `gofmt -l .` prints nothing and HCL stays `lower_snake_case`; no `golden` re-implementation; no custom `for_each`/`depends_on`/`precondition`/`dynamic` checks.
- [x] T033 Run `go vet ./...` — clean.
- [x] T034 Run `go test ./... -count=1` — clean.
- [x] T035 Run `go test -tags=integration ./internal/actor/run/ -run TestIntegration_SelfHostPipeline -count=1` — compiles and passes; the test keeps the real bare Git repo + real GitHub REST httptest server and uses the shared `requireAfterChainITRuntime` skip guard, which skips in this environment because no `daprd` binary is installed (identical to every other after-chain IT in the repo).
- [x] T036 Write `/.sofa/artifacts/summary.md` with modified files and verification results.

## Phase 5 — QC Round 1 rework (accepted blockers)

- [x] T037 (QC-002) `internal/actor/run/self_host_pipeline_test.go`: the fixture's `rework` block is now the named `rework "checks_failed" { on = ["checks_failed"] max_reworks = 3 }`. `internal/trap/spec/schema.go` (`nestedBlockIdentifier`, `decodeTrapReworks`) rejects an unlabeled rework during decoding, so the previous fixture could never have planned.
- [x] T038 (QC-002) Add `TestIntegration_SelfHostPipelineFixturePlans`: plans the frozen fixture HCL with the real loader + `planner.NewSofaConfig` and asserts zero diagnostics plus the decoded `checks_failed` rework rule (`name`, `on`, `target = "caller"`, `max_reworks = 3`, `max_reworks_set`). It deliberately does **not** call `requireAfterChainITRuntime`, so fixture well-formedness is verified on machines without `daprd`. Negative-verified by temporarily unlabeling the block (`trap ... rework block requires exactly one name label`).
- [x] T039 (QC-002) Remove the hand-maintained duplicate of the `submit_slice_plan` program from the fixture: `itSelfHostShippedSliceToolSource` parses `examples/copilot-agy-self-host/main.sofa.hcl` with `hclsyntax`, evaluates the `go_tool` `source` attribute and injects it through `%[3]s`, so the fixture can never drift from the shipped tool.
- [x] T040 (QC-003) Add `internal/planner/self_host_slice_tool_test.go`: `TestSelfHostExampleSliceToolBehavior` plans the example, takes `plan.Tools()` `go_tool.submit_slice_plan`, compiles/stages it with `toolruntime.NewCompiler`/`StageToolsDir` and invokes it through the host-mode `Executor`.
- [x] T041 (QC-003) Assert the real program's behavior: non-lexical submission order preserved (`zeta, mike, alpha`), `name`/`prompt` trimmed, `EMPTY_SLICES` for `[]`, `EMPTY_SLICE_ENTRY` for a blank name and a blank prompt, `DUPLICATE_SLICE_NAME` for exact duplicates and for duplicates created only by trimming (`"alpha"` vs `"  alpha "`). Rejections assert `Accepted = false`, the exact code and an empty `OutputJSON`. Mutation-verified by asserting a sorted expectation (fails with the tool's real order).
- [x] T042 (QC-004a) `internal/planner/self_host_example_test.go`: `selfHostAssertExactNodeSet` replaces the membership check; both toggle configurations assert exact set equality against the frozen 15-node `selfHostExamplePlannedNodes` (no missing and no unexpected node).
- [x] T043 (QC-004b) `TestSelfHostExampleReviewPRRequiresPRDelivery` now exercises `review_pr = true` with `enable_pr_delivery = false` and asserts the chain stays `["trap.human.review_code"]` with no `trap.human.review_pr` / `action.github_pr.upsert_pr` / `trap.github_pr.wait_merged`. The complementary combination moved to `TestSelfHostExamplePRDeliveryDefaultsToNoPRReview`.
- [x] T044 (QC-004c) `itSelfHostGitHubAPI` records `merges[prNumber]` in `mergePullForHead` and exposes `mergedSHAs()`. The progression test no longer uses `first.CommitSHA` as its own expectation: it asserts `merges[1] == first.CommitSHA == second.BaseSHA` and `merges[2] == second.CommitSHA == parent.CommitSHA == final_commit_sha`, that `refs/heads/main` equals `merges[2]`, and that both merge commits resolve via `rev-parse --verify <sha>^{commit}` in the bare remote.
- [x] T045 Re-run `gofmt -l .` (silent), `go vet ./...`, `go test ./... -count=1`, `go test -tags=integration ./internal/actor/run/ -run TestIntegration_SelfHostPipeline -count=1` — all clean; the fixture-plan test passes and the progression test keeps its `daprd` skip.

## Phase 6 — QC Round 2 rework (accepted blockers)

- [x] T046 (QC-007) `examples/copilot-agy-self-host/variables.sofa.hcl`: `variable "git_token_ref"` now declares `default = null` (schema-legal `token_ref`, see `internal/source/schema.go`) so the default local-chaining mode resolves `source.repo` against a local path/SSH remote with no GitHub credential. `RunActor.resolvePlanSources` only rejects *unresolved* auth refs, so no store lookup happens for `null`. Mutation-verified: restoring `default = "GITHUB_TOKEN"` reproduces `missing source credentials for source.repo: GITHUB_TOKEN`.
- [x] T047 (QC-006) `examples/copilot-agy-self-host/main.sofa.hcl`: `action "github_pr" "upsert_pr"` `into` now carries `address = source.repo.address`. The action declares no `env_refs`, so `into.address` is the only binding through which `github_pr_handler.resolveAuth` can reach `ResolveSourceCred`. `source.repo.address` is plan-known, so `into` stays static and the §11 node set is unchanged. Mutation-verified: removing `address` fails the new handler test (`into.address` empty → permanent auth failure).
- [x] T048 (QC-006) Add `internal/action/runtime/self_host_example_action_test.go` (`TestShippedSelfHostPRActionAuthenticatesFromSourceToken`): plans the real example directory, evaluates the shipped action `config` through `applyeval.EvalAfterStepConfig`, asserts `into.address = "source.repo"`, then drives the real `github_pr` handler against the existing REST double (`githubPRTestNewPullServer`) and asserts the `POST /pulls` request carried the source-resolved `Bearer` token.
- [x] T049 (QC-005) `internal/actor/run/run_integration_test.go`: `itAfterChainOptions` gains `runOverrides map[string]string`; the control-plane `RunActor` factory now receives `GitAdapter: decorateGitAdapter(git.NewCLIAdapter(git.CLIAdapterOptions{}))` (same bare-repo URL rewrite the daemon/runner already had) and `StartRunReq` sends `RunOverrides: maps.Clone(opts.runOverrides)`, so `resolvePlanSources` resolves source credentials from the run override instead of the (unseeded) config store.
- [x] T050 (QC-005) `internal/actor/run/self_host_pipeline_test.go`: fixture action `into` binds `address = source.github.address`; the progression test passes `runOverrides: {"GITHUB_TOKEN": "integration-token"}`; `TestIntegration_SelfHostPipelineFixturePlans` additionally asserts the fixture source declares a non-null `token_ref` and that the evaluated action `into.address` is `source.github`.
- [x] T051 (QC-005/QC-007) Add `internal/actor/run/source_resolution_internal_test.go`: `TestRunActorResolvePlanSourcesLocalDefaultNeedsNoCredentials` (shipped example, local bare path, no credential — asserts the config store is never consulted) and `TestRunActorResolvePlanSourcesTokenRefComesFromRunOverrides` (missing credential rejects with `missing source credentials for source.repo: GITHUB_TOKEN`; a run override resolves and the decorated adapter receives both the resolved credential and the rewritten local URL). Both run without `daprd`.
- [x] T052 Update the frozen contracts for the new binding: `contracts/self-host-pipeline.md` §6b (opt-in source credential), §8/§8b (`into.address` is mandatory and is the auth binding); `data-model.md` §4.1 + §6; `spec.md` US3b; `examples/copilot-agy-self-host/README.md` gains a "Source Credentials" section.
- [x] T053 Re-run the gates: `gofmt -l .` (silent), `go vet ./...`, `go vet -tags=integration ./internal/actor/run/`, `go test ./... -count=1`, `go test -tags=integration ./internal/actor/run/ -run TestIntegration_SelfHostPipeline -count=1` (FixturePlans PASS, TwoSlicePRProgression SKIP — no `daprd` in this environment).
