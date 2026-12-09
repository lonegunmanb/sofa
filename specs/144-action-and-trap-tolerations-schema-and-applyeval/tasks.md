# Tasks — Slice 144: Action & Poll-Trap `tolerations`

Blueprint: `docs/stage9/144-action-and-trap-tolerations-schema-and-applyeval.md`.
TDD order: every implementation task is preceded by the failing test that drove it.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `specs/144-action-and-trap-tolerations-schema-and-applyeval/spec.md` (problem, 6 user stories, FR-1..FR-9, forbidden zones, acceptance criteria).
- [x] T002 Author `specs/144-action-and-trap-tolerations-schema-and-applyeval/plan.md` (data flow, contracts, file-level change map, risks, verification).
- [x] T003 Author `tasks.md` with Red → Green → Refactor ordering and record verification evidence.

## Phase 2 — Red (failing tests first)

- [x] T004 `internal/action/spec/schema_test.go`: `TestActionTolerationsStatic` — static `tolerations` accepted by `tool`, `git_push`, `github_pr`; asserts sorted+deduped `Tolerations` and non-empty `TolerationsExpr`.
- [x] T005 `internal/action/spec/schema_test.go`: `TestActionTolerationsWithToolRegistry` — top-level `tolerations` still accepted when a tool registry resolves the tool.
- [x] T006 `internal/action/spec/schema_test.go`: `TestActionTolerationsDefersDynamicValues` — wholly-unknown and partially-unknown sets record only `TolerationsExpr`.
- [x] T007 `internal/action/spec/schema_test.go`: `TestActionTolerationsRejectsInvalidStaticValue` — invalid token, non-list value, over-long token.
- [x] T008 `internal/action/spec/schema_test.go`: `TestActionTolerationsCloneIsDeep` — `Clone()` must not alias `Tolerations`.
- [x] T009 `internal/action/spec/schema_test.go`: `TestToolActionConfigTolerationsHint` — `config { tolerations = ... }` fails with the "move tolerations to the top level of the action block" hint; a tool declaring a `tolerations` input keeps working.
- [x] T010 `internal/trap/spec/schema_test.go`: `TestPollTrapTolerationsStatic` — `probe` and `github_pr` accept static tolerations.
- [x] T011 `internal/trap/spec/schema_test.go`: `TestPollTrapTolerationsDefersDynamicValues` — `caller`-derived values record only `TolerationsExpr`.
- [x] T012 `internal/trap/spec/schema_test.go`: `TestPollTrapTolerationsRejectInvalidStaticValue`.
- [x] T013 `internal/trap/spec/schema_test.go`: `TestControlPlaneTrapsRejectTolerations` — exact `human` / `timer` rejection messages.
- [x] T014 `internal/trap/spec/schema_test.go`: `TestTrapTolerationsCloneIsDeep`.
- [x] T015 `internal/planner/action_test.go`: `TestPlanActionExportsTolerations` — exported `tolerations` + `tolerations_expr` for static and deferred actions.
- [x] T016 `internal/planner/trap_test.go`: `trapConfigKeys()` gains `tolerations` / `tolerations_expr`; `TestPlanTrapExportsTolerations` asserts exported values.
- [x] T017 `internal/applyeval/after_test.go`: `TestEvalAfterActionTolerationsStaticAndPredecessorDerived`, `TestEvalAfterActionTolerationsRejectsInvalidApplyTimeToken`.
- [x] T018 `internal/applyeval/after_test.go`: `TestEvalPollTrapTolerationsStaticAndCallerDerived`, `TestEvalPollTrapTolerationsRejectsNonListValue`.
- [x] T019 `internal/applyeval/after_test.go`: `TestEvalTolerationsAcrossBlueprintChain` — the blueprint's three-step chain (`action.tool.decide_target` → `action.git_push.push_branch` → `trap.probe.smoke`) with predecessor and `caller.result` derived sets plus the invalid-runtime-token case.
- [x] T020 Confirm Red: `go vet`/`go test` report `planned.Tolerations undefined`, `undefined: applyeval.EvalAfterActionTolerations`, and the frozen trap key-set mismatch.

## Phase 3 — Green (minimal implementation)

- [x] T021 `internal/action/spec/schema.go`: add `Tolerations` / `TolerationsExpr` to `ActionConfig`, deep-copy in `Clone()`, add `"tolerations"` to `actionSharedAttributes` (never to `forbiddenToolArguments`).
- [x] T022 `internal/action/spec/schema.go`: `decodeActionTolerations` evaluates in a `caller`-bound child context and calls `corespec.EvalTolerationsValue(val, scope, true)`; deferred sets keep only the expression.
- [x] T023 `internal/action/spec/tool_action.go`: append the top-level hint for the `tolerations` attribute only, leaving all other diagnostics byte-identical.
- [x] T024 `internal/trap/spec/schema.go`: add `Tolerations` / `TolerationsExpr` + `Clone()`, extend `probeAttributes`, `githubPRAttributes`, `knownTrapAttributes`.
- [x] T025 `internal/trap/spec/schema.go`: reject `tolerations` for `human` / `timer` before the generic known-attribute branch with the frozen message.
- [x] T026 `internal/trap/spec/schema.go`: shared `decodePollTrapTolerations` helper (strictly deferred-aware).
- [x] T027 `internal/trap/spec/probe.go` + `github_pr.go`: call the helper after `env_refs`.
- [x] T028 `internal/planner/export.go`: export `tolerations` and `tolerations_expr` from `encodeActionConfig` and `encodeTrapConfig`.
- [x] T029 `internal/applyeval/after.go`: implement `EvalAfterActionTolerations` and `EvalPollTrapTolerations` over a shared resolver (static fallback, strict apply-time evaluation, normalisation).

## Phase 4 — Documentation

- [x] T030 `docs/hcl-contract.md`: document `tolerations` as a shared action attribute and on `probe` / `github_pr` traps; bump the frozen trap plan key count from 29 to 31.
- [x] T031 `docs/hcl-contract.md`: add `#### 9)` — declaration levels, value shape, token grammar, 64-entry cap, dedupe/sort normalisation, `W ⊆ T` admission, static vs deferred (`tolerations_expr`) semantics, exact diagnostics, and a worked example.

## Phase 5 — Refactor & verification

- [x] T032 `gofmt -w` on every touched package (`internal/action/spec`, `internal/trap/spec`, `internal/planner`, `internal/applyeval`) — clean.
- [x] T033 Targeted suites green: `go test ./internal/planner/... ./internal/action/... ./internal/trap/... ./internal/applyeval/... ./internal/spec/... -count=1`.
- [x] T034 `go vet ./...` clean.
- [x] T035 `go run ./scripts/check-go-quality.go` (gofmt check + vet + full `go test ./... -count=1`) passes.
- [x] T036 Confirm no forbidden path changed: no `internal/actor/**`, `internal/server/**`, `internal/cli/**`, `web/**`, `internal/third_party/wontonsched`, `ConfigActor`, `MCPEventJournalActor`, or suspended Stage 7 Track A types.
