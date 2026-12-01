# Tasks — Slice 048a

**Feature**: `specs/048a-action-spec-registry-and-decoding/`
**Discipline**: Red → Green → Refactor. Every test task precedes its implementation task.

## Phase 1 — Spec artifacts

- [x] T001 Author `spec.md` (grammar, allowlist, `caller` semantics, `Value()` contracts, error catalogue)
- [x] T002 Author `plan.md` (layout, registry, decode pipeline, golden isomorphism, non-goals)
- [x] T003 Author `data-model.md` (`ActionConfig`, registry entry, cty shapes per type)
- [x] T004 Author `contracts/action-block.md` and `contracts/action-values.md`
- [x] T005 Author `tasks.md`

## Phase 2 — Red: failing tests first

- [x] T006 Write `internal/action/spec/schema_test.go::TestActionBlockRequiresTwoLabels`
      and run it → expect failure because the package/registry does not exist yet.
- [x] T007 Write `TestActionUnknownTypeRejected` (exact `unregistered action: nope`)
- [x] T008 Write `TestActionForbidsEnabledAttribute`
- [x] T009 Write `TestActionEnvRefsMustBeValidEnvNames` (key and value cases)
- [x] T010 Write `TestActionAllowsAtMostOneRetryAndOneConfigBlock` (0 / 1 / 2)
- [x] T011 Write `TestActionRejectsUnknownAttribute` (+ unknown nested block, labels on `retry`/`config`)
- [x] T012 Write `TestActionConfigCallerPlaceholderIsUnknown` (`from = caller`,
      `caller.artifact.summary`, `caller.name`, `caller.commit_sha`, `caller.result`; `caller.nope` fails)
- [x] T013 Write `TestToolActionValueContract`, `TestGitPushValueContract`, `TestGitHubPRValueContract`
- [x] T014 Run `go test ./internal/action/spec/... -count=1` → confirm **all** new tests fail for
      the expected reason (`no required module provides package` / undefined registry).
- [x] T015 Write `internal/planner/action_test.go::TestPlanAcceptsActionBlocks`,
      `TestPlanActionNodeKindAndAddress`, `TestPlanActionForEachIndexAddress`,
      `TestPlanActionRoundTripLossless` and run → confirm failure.
- [x] T016 Extend `internal/plan/plan_test.go` so `action` is an accepted node kind and an
      unknown kind is still rejected; run → confirm failure.

## Phase 3 — Green: implementation

- [x] T017 Implement `internal/action/spec/registry.go` (ordered `Entry`, `sync.Once`
      bootstrap, `Register`/`Lookup`/`Types`).
- [x] T018 Implement `internal/action/spec/schema.go` (attribute/nested allowlist validation,
      cardinality checks, `timeout`, `env_refs`, retry decoding, `caller` placeholder child
      EvalContext, `config_expr` capture).
- [x] T019 Implement `internal/action/spec/builtins.go` (`ToolAction`, `GitPushAction`,
      `GitHubPRAction`; `Type`/`BlockType`/`AddressLength`/`CanExecutePrePlan`/`Decode`/
      `ExecuteDuringPlan`/`Values`/`ActionConfig`).
- [x] T020 Wire `actionspec.Register()` into `internal/planner/config.go::RegisterBlocks()`.
- [x] T021 Add `"action"` to `validNodeKinds` in `internal/plan/model.go`.
- [x] T022 Add `action` case + `encodeActionConfig` to `internal/planner/export.go`.
- [x] T023 Add `action` case (drop `config_expr`) to `internal/plan/display.go::stripInternalExprFields`.

## Phase 4 — Verification

- [x] T024 `gofmt -l .` prints nothing
- [x] T025 `go vet ./...` clean
- [x] T026 `go test ./... -count=1` green
- [x] T027 `go test ./internal/action/spec/... ./internal/planner/... ./internal/plan/... -count=1 -run Action -v` green
- [x] T028 Write `.sofa/artifacts/summary.md`

## Phase 5 — QC round 1 remediation

### QC-001 `[spec_and_contracts/SPEC_CONTRACT_DRIFT]`

- [x] T029 `spec.md` §4.1: `sandbox` is a **sandbox block reference**
      (`sandbox.<name>`), decoded as `cty.Value` and validated through
      `workerspec.ValidateBlockReference(value, "sandbox", "action sandbox")`.
- [x] T030 `spec.md` §5 rewritten as "`Values()` contracts": `golden.Valuable`
      (not `SingleValueBlock`), published tree `action.<type>.<name>` →
      `Values() ∪ {id}`; per-type shapes aligned with
      `docs/stage5/048-*.md` §3.2 and `contracts/action-values.md`
      (`tool` → `address, kind, type, name, result`; `git_push` → `…, url, ref, commit_sha`;
      `github_pr` → `…, pr_number, pr_url, head_branch, base_branch, head_sha`).
- [x] T031 `spec.md` §6 error catalogue renumbered to match `contracts/action-block.md`
      (E1–E17 unchanged, E18 unknown-at-plan, E19–E29 retry internals + sandbox reference).
- [x] T032 `plan.md` §1 file list corrected (no non-existent `doc.go`; `builtins.go` method
      set documented; `action_test.go` sandbox coverage noted).
- [x] T033 `plan.md` §3 struct/method signatures aligned with the implementation
      (`planned`/`plannedValue`/`plannedSet`, `Decode(...) error`,
      `ExecuteDuringPlan() error`, `Values() map[string]cty.Value`,
      `ActionConfig() ActionConfig`, `PlannedBlock`), plus the sandbox
      block-reference validation step.
- [x] T034 `plan.md` §4 retitled "`Values()` and `.sofaplan`".
- [x] T035 `data-model.md` §2 invariant corrected (null sandbox is
      `cty.NullVal(cty.EmptyObject)`; `tool` publishes a sandbox object) and §5 gained the
      missing `name` key row.
- [x] T036 `contracts/action-block.md` gained E19–E29 plus a §3.1 provenance note
      (E25–E29 originate in `workerspec.ValidateBlockReference`).

### QC-002 `[tdd_and_tests/MISSING_BEHAVIOR_TESTS]`

- [x] T037 Write `internal/action/spec/schema_test.go::TestActionRetryRejectsUnknownArgumentAndNestedBlocks`
      (`retry { backoff = 2 }`, `retry { nested { } }`, labelled `retry "x" { }`,
      `retry { } { }`) → assert exact diagnostics.
- [x] T038 Write `TestActionRetryRejectsInvalidOverrides` (9 subtests: negative lifecycle
      retries, negative model-call retries, zero `interval_seconds`, negative
      `interval_seconds` → out of range, `max_interval_seconds` below `interval_seconds`,
      fractional `lifecycle_retries`, non-numeric `model_call_retries`, invalid
      `error_message_regex`, blank `error_message_regex` entry).
- [x] T039 Write `TestActionToolSandboxMustBeSandboxBlockReference` (5 subtests: plain
      string, object without `address`/`kind`, wrong `kind`, empty `address`, non-string
      `kind`) → assert the `ValidateBlockReference` ladder.
- [x] T040 Write `internal/planner/action_test.go::TestPlanActionToolSandboxReferenceRoundTrip`
      (`sandbox = sandbox.go_env` survives plan → export → `.sofaplan` round-trip).
- [x] T041 Write `TestPlanActionToolRejectsInvalidSandbox` (`sandbox = "go_env"` fails planning).
- [x] T041b Extend `internal/plan/plan_test.go::TestPlanInvariantsAndDefensiveCloning` with a
      positive `plan.New` case for `Kind: "action"` (address `action.git_push.push`), asserting
      `validNodeKinds` accepts it while the existing `unsupported node kind` rejection for
      `bogus` stays intact.
- [x] T042 Run `go test ./internal/action/spec/... ./internal/planner/... -count=1 -run 'Retry|Sandbox' -v`.
      All 13 new subtests passed on the first run: the sandbox block-reference and `retry {}`
      validation paths already existed in `schema.go`, so these tests are **contract-locking**
      (they would have failed had the diagnostics drifted) rather than driving new production code.

### Re-verification

- [x] T043 `gofmt -l .` prints nothing
- [x] T044 `go vet ./...` clean
- [x] T045 `go test ./... -count=1` green
- [x] T046 `go test ./internal/action/spec/... ./internal/planner/... ./internal/plan/... -count=1 -run Action -v` green
      (plus `-run 'TestGitPushValueContract|TestGitHubPRValueContract|TestToolActionValueContract'`)
- [x] T047 Refresh `.sofa/artifacts/summary.md` with the QC-001/QC-002 resolution and gate output
