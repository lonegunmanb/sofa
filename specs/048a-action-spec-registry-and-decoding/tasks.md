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
