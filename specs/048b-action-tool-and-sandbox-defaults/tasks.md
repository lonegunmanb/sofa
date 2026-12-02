# Tasks — Slice 048b

**Feature**: `specs/048b-action-tool-and-sandbox-defaults/`
**Discipline**: Red → Green → Refactor. Every test task precedes its implementation task.

## Phase 1 — Spec artifacts

- [x] T001 Author `spec.md` (result typing rule, config validation rules, sandbox matrix, diagnostics D1/D2, non-goals, ownership)
- [x] T002 Author `plan.md` (layout, dependency direction, implementation sketch, test plan, gates)
- [x] T003 Author `data-model.md` (`ActionConfig.ConfigType`, `ToolRegistry`, published value states, sandbox state machine)
- [x] T004 Author `contracts/action-tool-io.md`
- [x] T005 Author `tasks.md`

## Phase 2 — Red: failing tests

### 2.1 `internal/action/spec/schema_test.go`

- [x] T006 Add `actionToolRegistryConfig` harness (embeds `actionTestConfig`, adds `LookupRegisteredTool`); default harness stays registry-free.
- [x] T007 Write `TestToolActionPublishesRegisteredOutputType` → run, expect `result` to still be `cty.DynamicPseudoType`.
- [x] T008 Write `TestToolActionRejectsUnregisteredToolID` → run, expect no error.
- [x] T009 Write `TestToolActionConfigMatchesInputType` (convertible config accepted) → run, expect failure until validation wiring exists (paired with T010 negatives).
- [x] T010 Write `TestToolActionConfigRejectsTypeMismatch`, `TestToolActionConfigRejectsExtraAttribute`, `TestToolActionConfigMissingRequiredInputAttribute` → run, expect no error.
- [x] T010a Write `TestToolActionConfigDetailsAreSortedAndJoined` (details sorted by attribute name) and `TestToolActionConfigAllowsOmittedOptionalInput` (optional `Input` attribute may be omitted).
- [x] T011 Write `TestToolActionDynamicResultWithoutRegistry` and `TestToolActionEmptyConfigValidWhenInputIsEmptyObject`.
- [x] T012 Run `go test ./internal/action/spec/... -count=1` and record red output.

### 2.2 `internal/planner/action_test.go`

- [x] T013 Add `var _ actionspec.ToolRegistry = (*SofaConfig)(nil)` compile-time assertion (fails to compile until the interface exists).
- [x] T014 Write `TestPlanAutoBindsSingleRootSandboxToToolAction` → run, expect `sandbox` to be null (no injection yet).
- [x] T015 Write `TestPlanErrorsWhenToolActionHasNoSandbox` → run, expect no error.
- [x] T016 Write `TestPlanErrorsWhenToolActionSandboxIsAmbiguous` → run, expect no error.
- [x] T017 Write `TestPlanToolActionExplicitSandboxWins`.
- [x] T018 Write `TestPlanDoesNotInjectSandboxIntoGitPushOrGitHubPRAction`.
- [x] T019 Write `TestPlanNestedModuleInheritsParentSandboxForToolAction`.
- [x] T020 Run `go test ./internal/planner/... -run 'Action|Tool' -count=1` and record red output.

## Phase 3 — Green: implementation

- [x] T021 Create `internal/action/spec/tool_action.go`; move `ToolAction` + its methods out of `builtins.go` verbatim.
- [x] T022 Extend `schema.go`: add `ActionConfig.ConfigType`, make `decodeConfigBlock` return the evaluated attribute-type object.
- [x] T023 Add `ToolRegistry` interface + registry lookup in `ToolAction.ExecuteDuringPlan` (US1).
- [x] T024 Add `validateToolActionConfig` with sorted, joined details (US2).
- [x] T025 `internal/planner/defaults.go`: add `case "action"` and `injectToolActionModuleDefaults` reusing `resolveDimensionDefault` (US3).
- [x] T026 Run `go test ./internal/action/spec/... ./internal/planner/... -run 'Action|Tool' -count=1` → green for the new tests.

## Phase 4 — Reconcile existing fixtures (owned files only)

- [x] T027 `TestPlanAcceptsActionBlocks`: add `go_tool` + `sandbox`, count only `Kind == "action"` nodes.
- [x] T028 `TestPlanActionToolSandboxReferenceRoundTrip`: add `go_tool`.
- [x] T029 `TestPlanActionRoundTripLossless`: add a `go_tool` whose `Input` declares a required `path` string plus a `sandbox`.
- [x] T030 `TestPlanActionToolRejectsInvalidSandbox`: confirm E25 decode error still wins (no edit expected; pin ordering in spec.md).
- [x] T031 Run `grep -rn 'action "tool"' internal/planner internal/action` and keep every hit green.
- [x] T032 Update `TestToolActionValueContract` for the registry-free dynamic `result` expectation.

## Phase 5 — Verification gates

- [x] T033 `gofmt -l .` → no output.
- [x] T034 `go vet ./...` → clean.
- [x] T035 `go test ./... -count=1` → green for every package this slice touches. `./examples` fails in this sandbox because `proxy.golang.org` is unreachable (`go: downloading github.com/github/copilot-sdk/go v1.0.19: dial tcp … i/o timeout`); the failure is environmental and unrelated to 048b.
- [x] T036 `go test ./internal/action/... ./internal/planner/... -run 'Action|Tool' -count=1 -v` → green.
- [x] T037 Tick every box in this file; ensure `spec.md` / `contracts/` reflect the final behaviour.
- [x] T038 Write `/.sofa/artifacts/summary.md`.
