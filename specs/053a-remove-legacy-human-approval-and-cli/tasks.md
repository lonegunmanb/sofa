# Tasks — Slice 053a

TDD order: artifacts → Group A RED → Group A GREEN → Group B RED → Group B GREEN →
Group C RED → Group C GREEN → Group D → gates. Every RED task precedes its GREEN task.

## Phase 1 — Spec-first artifacts

- [x] **T001** Author `spec.md` (problem, US1-US6, invariants, scope, AC1-AC14).
- [x] **T002** Author `plan.md` (Constitution Check, file delta map, TDD order, rollback).
- [x] **T003** Author `data-model.md` (removed symbols + retained decision model).
- [x] **T004** Author `contracts/legacy-removal-and-cli-decisions.md` (exact errors, plan
  shape, REST body, CLI behavior, residue audits).

## Phase 2 — Group A RED (HCL decode / plan)

- [x] **T005** RED `internal/worker/spec/worker_test.go`: remove the `human_approval cannot be
  number` table row and the `human_approval = null` fixture line; add
  `TestWorkerBlockRejectsRemovedHumanApproval`. Acceptance: fails because the block still
  decodes.
- [x] **T006** RED `internal/worker/spec/dynamic_test.go`:
  `TestDecodeWorkerObjectRejectsRemovedHumanApproval`. Acceptance: fails (object decodes).
- [x] **T007** RED `internal/worker/spec/fallback_test.go`:
  `TestFallbackRejectsRemovedHumanReturnedUpstreamTrigger`. Acceptance: fails (trigger allowed).
- [x] **T008** RED `internal/merge/spec/schema_test.go`: drop the `"optional"` default and the
  `human_approval = "required"` positive case; add `TestMergeBlockRejectsRemovedHumanApproval`.
  Acceptance: fails (merge block decodes).
- [x] **T009** RED `internal/planner/export_test.go`: round-trip assertion that exported and
  re-decoded worker/merge configs have no `human_approval` attribute. Acceptance: fails
  (attribute present).
- [x] **T010** Guard `internal/applyeval/legacy_compat_test.go`:
  `TestDecodeWorkerConfigFromPlanValIgnoresLegacyHumanApproval` plus the merge equivalent via
  `EvalMergeBase` — a legacy `.sofaplan` object that still carries the removed attribute must
  decode without error and simply ignore it. This is a preservation (non-RED) test: it passes
  before and after the removal by design, so in-flight archived plans keep loading.

## Phase 3 — Group A GREEN

- [x] **T011** `internal/worker/spec/schema.go`: remove whitelist key, `Config.HumanApproval`,
  decode/default block. Acceptance: T005/T006 pass.
- [x] **T012** `internal/worker/spec/fallback.go`: remove `human_returned_upstream`.
  Acceptance: T007 passes.
- [x] **T013** `internal/merge/spec/schema.go`: remove whitelist key, field, default, decode.
  Acceptance: T008 passes.
- [x] **T014** `internal/planner/export.go`: remove both export keys. Acceptance: T009 passes.
- [x] **T015** `internal/applyeval/eval.go`: remove `MaterializedMerge.HumanApproval` and both
  read sites. Acceptance: T010 passes; legacy archive still loads.

## Phase 4 — Group B RED (runner / node / REST)

- [x] **T016** RED `internal/actor/node/node_test.go`: replace
  `TestNodeActor_HumanApprovalVersionBindingAndAutoInvalidation` with
  `TestNodeActor_TrapHumanBindSHAArtifactsAndInvalidation`. Acceptance: fails (no trap option
  enforcement wired / old symbols still used).
- [x] **T017** RED `internal/actor/node/node_test.go`: strip
  `SavePendingPublication`/`LoadPendingPublication` segments from the epoch-fencing and
  rework tests while keeping every epoch/status/abort/interjection assertion.
- [x] **T018** RED `internal/worker/runner/runner_test.go`: replace
  `TestWorkerRunnerHumanApprovalVersionBindingAndResume` with
  `TestWorkerRunnerPublishesWithoutHumanApprovalGate`. Acceptance: fails (still pauses).
- [x] **T019** RED fixture cleanup: remove `HumanApproval` literals and
  `human_returned_upstream` fixtures from `runner_test.go`, `runner_integration_test.go`,
  `runner_log_metadata_test.go`, `qc_negotiation_test.go`, `qc_settings_parity_test.go`,
  `agy_plugin_integration_test.go`, `copilot_plugin_integration_test.go`,
  `node_integration_test.go`, `session_summary_test.go`.
- [x] **T020** RED `internal/server/server_test.go`: drop `DecisionCards[i].Approved =
  req.Approved`; assert `selected_option`/`answer_text` reach the actor.

## Phase 5 — Group B GREEN

- [x] **T021** `internal/worker/runner/types.go`: remove approval/pending-publication types,
  interface methods, persisted/local fields and clone helpers. Acceptance: T018 compiles.
- [x] **T022** `internal/worker/runner/worker_runner.go`: delete the recovery short-circuit and
  rewrite `handleApprovalAndPublish` → `publishWorkBranch`. Acceptance: T018 passes.
- [x] **T023** `internal/actor/node/types.go`: remove legacy kind, card/submit approval fields,
  state fields and req/resp pairs; keep trap fields. Acceptance: T016 compiles.
- [x] **T024** `internal/actor/node/actor.go`: remove persisted fields, clone/clear/get-state
  wiring, approval invalidation, approval branch, three methods, card case, clone helpers.
  Acceptance: T016/T017 pass.
- [x] **T025** `internal/actor/node/control_plane_client.go`: remove the three methods.
- [x] **T026** `internal/server/handlers.go`: remove detail fields/assignments and legacy
  respond body fields. Acceptance: T020 passes.

## Phase 6 — Group C RED (CLI)

- [x] **T027** RED `internal/cli/cli_apply_test.go`: `trap_human` card with `TrapOptions`,
  `CommitSHA`, `ArtifactIDs`; assert the apply hint renders prompt/options/`[feedback required]`.
- [x] **T028** RED respond test: `--choice approve --comment "looks good"` posts only
  `selected_option`/`answer_text`.
- [x] **T029** RED `require_feedback` rejection test: no `--comment` → non-zero exit, no
  request, stderr mentions feedback.
- [x] **T030** RED `trap_pr_closed` tests: both choices listed/submitted; invalid choice
  rejected client-side.
- [x] **T031** RED unknown-flag test: `--approve` / `--commit-sha` rejected.

## Phase 7 — Group C GREEN

- [x] **T032** `internal/cli/apply_cmd.go`: rewrite `printDecisionHint`. Acceptance: T027 passes.
- [x] **T033** `internal/cli/ops_cmd.go`: remove legacy flags, add trap validation, richer
  `decisions list`. Acceptance: T028-T031 pass.

## Phase 8 — Group D (examples + docs)

- [x] **T034** Remove `human_approval` from both self-host examples and their variable files.
- [x] **T035** Update `examples/examples_test.go` (drop the CLI-flag variable and both
  `HumanApproval` assertions). Acceptance: examples still plan/apply.
- [x] **T036** Update `docs/hcl-contract.md` (remove samples, add removal note).
- [x] **T037** Update `docs/architecture-contract.md` (NodeActor row + publication gate).
- [x] **T038** Update `README.md` / `readme-en.md` samples + variable blocks.

## Phase 9 — Gates

- [x] **T039** `gofmt -l .` empty; `go vet ./...` clean; `go test ./... -count=1` green.
- [x] **T040** Both residue greps return zero hits outside historical docs/specs.

## Verification evidence (2026-02)

| Gate | Command | Result |
| :--- | :--- | :--- |
| Format | `gofmt -l .` | empty output |
| Vet | `go vet ./...` | clean |
| Tests (Tier 1) | `go test ./... -count=1` | all packages `ok` (examples 37.2s, `internal/worker/runner` 0.393s, `internal/actor/node` 0.025s, `internal/server` 0.567s, `internal/cli` 0.168s) |
| Go residue | `grep -rn "human_approval\|HumanApproval\|human_returned_upstream\|PendingPublication\|ApprovalRecord\|DecisionKindHumanApproval" --include=*.go .` | zero hits in non-test files; remaining hits are only the new removal-assertion tests (`worker_test.go`, `dynamic_test.go`, `merge/spec/schema_test.go`, `planner/export_test.go`, `applyeval/legacy_compat_test.go`, `runner/runner_test.go` test name) |
| Docs/examples residue | `grep -rn "human_approval\|human_returned_upstream" docs/hcl-contract.md docs/architecture-contract.md README.md readme-en.md examples/` | zero hits |

### Acceptance criteria

- [x] AC1 Stale `human_approval` in a static `worker` block fails at Plan with `unsupported argument "human_approval" in worker block`.
- [x] AC2 Stale `human_approval` inside `workers = list(object({...}))` fails at Plan with the same schema error (no bespoke validation added).
- [x] AC3 Stale `human_approval` in a `merge` block fails at Plan with `unsupported argument "human_approval" in merge block`.
- [x] AC4 `human_returned_upstream` is rejected as a fallback trigger.
- [x] AC5 Exported `.sofaplan` worker/merge configs no longer carry the attribute (round-trip asserted).
- [x] AC6 Archived `.sofaplan` archives that still carry the attribute load without error.
- [x] AC7 `sofa apply` renders `trap_human` cards with prompt, trap type/name, bound commit, artifact count/IDs, option IDs and `[feedback required]`, plus the `sofa decisions respond ... --choice ...` hint.
- [x] AC8 `sofa apply` renders `trap_pr_closed` cards with `continue_rework` / `abort_run`; `request_decision` / `pause_for_human` rendering unchanged.
- [x] AC9 `sofa decisions respond` accepts only `--choice` / `--comment` / `--run` / `--node`; legacy flags are unknown.
- [x] AC10 `trap_human` respond validates option IDs and `require_feedback` client-side before the request is sent.
- [x] AC11 `trap_pr_closed` respond validates `continue_rework` / `abort_run`.
- [x] AC12 Worker runner publishes in a single pass with no human gate and no recovery short-circuit.
- [x] AC13 Trap human cards keep `bind_sha`/`artifacts` propagation and auto-invalidation after a successful outcome.
- [x] AC14 No WebUI, `internal/trap/**`, historical blueprint, or historical spec was modified.
