# Tasks — Slice 152: `arbitrator "duo_review"` root block, registry and `.sofaplan` export

**Feature directory**: `specs/152-arbitrator-duo-review-root-block-and-schema/`
**Test policy**: Tier 1 unit tests only (no new external process / container / network dependency).
**Order**: Red (failing tests) → Green (minimal implementation) → Refactor.

## Phase 1 — Red: failing tests

- [x] T001 Write `internal/arbitrator/spec/schema_test.go` covering registry bootstrap
      (`Register` idempotent, `Types() == ["duo_review"]`, `Lookup`, `IsRegisteredType`) and the
      minimal valid decode with frozen defaults (`trigger_after_round = 2`,
      `fresh_qc_after_arbitration = true`, `require_human_confirm_on_override = false`).
- [x] T002 Add schema tests for the full optional attribute surface (all 13 expert attributes,
      the nested `retry` block, quota map, tool allow/deny lists) and `Value()` contract
      (`{address, kind, type, name}` only; `Values()` nil before plan;
      not a `golden.SingleValueBlock`).
- [x] T003 Add schema tests asserting all ten frozen diagnostics verbatim (E1–E10), including
      `sandbox`/`enabled` rejection at block and expert level and unknown nested blocks.
- [x] T004 Add schema tests for expert cardinality (missing/duplicate `expert1`/`expert2`,
      labels on expert blocks, missing/blank `model`, invalid `trigger_after_round`).
- [x] T005 Add schema tests for `golden` meta pass-through (`depends_on`, `for_each` on another
      arbitrator, `precondition`), tool-registry validation of `tool_ids`, and anti-self-lock
      validation of `allowed_tools` / `disallowed_tools` against
      `sofa_arbitrator_submit_opinion`.
- [x] T006 Add schema tests for the cty-preserving JSON codec (expert + arbitrator round trip)
      and `ArbitratorConfig.Clone()` independence.
- [x] T007 Write `internal/planner/arbitrator_test.go` for node kind/address, the frozen
      `.sofaplan` config key set, `for_each` instances, `depends_on` edges, `precondition`
      failure, and `.sofaplan` marshal/unmarshal fidelity.
- [x] T008 Add planner tests for Root singleton derivation: 0/1/≥2 `harness`, inherited and
      explicit-`null` `model_provider`, explicit `harness` skipping injection.
- [x] T009 Add planner tests for tool-registry validation and external skill packaging through
      `plan.SaveArchive`/`plan.LoadArchive` (`expert1`/`expert2` → `external_skills/<hash>`).
- [x] T010 Add `internal/actor/run` test asserting `arbitrator` is in `nonExecKinds` and that a
      run containing an `arbitrator` block plus an `after` chain succeeds without ever creating a
      node record for the arbitrator.
- [x] T011 Run `go test ./internal/arbitrator/... ./internal/planner/... ./internal/plan/... ./internal/actor/run/ -count=1`
      and confirm the expected failures (missing package/symbol, unknown node kind, failing
      assertions).

## Phase 2 — Green: implementation

- [x] T012 Implement `internal/arbitrator/spec/registry.go` (ordered single-entry registry).
- [x] T013 Implement `internal/arbitrator/spec/schema.go`: `ExpertConfig`, `DuoReviewConfig`,
      `ArbitratorConfig` (`Value()`, `Clone()`), `ArbitratorBlock`
      (`BlockType`/`Type`/`Name`/`BaseBlock`/`AddressLength`/`Decode`/`ExecuteDuringPlan`/
      `Values`/`Clone`), local decode helpers and `ToolRegistry` interface.
- [x] T014 Implement `internal/arbitrator/spec/json_codec.go` (wire cty values + JSON for both
      config structs).
- [x] T015 Register the block in `internal/planner/config.go` and add `HasRegisteredTool`.
- [x] T016 Implement `injectArbitratorModuleDefaults` in `internal/planner/defaults.go` and wire
      the `case "arbitrator"` branch into `applyModuleDefaults`.
- [x] T017 Add `"arbitrator"` to `plan.validNodeKinds`, extend `plan.stripInternalExprFields`
      and normalize `expert1`/`expert2` `skill_directories` in `plan/skills.go`.
- [x] T018 Export arbitrator nodes from `internal/planner/export.go`
      (`arbitratorPlannedBlock`, `exportPlan`/`exportNode` cases, `encodeArbitratorConfig`,
      `encodeExpertConfig`).
- [x] T019 Whitelist `"arbitrator"` in `internal/actor/run/run_actor.go` (4 spots) and add
      `nonExecKinds` coverage in `run_test.go`.
- [x] T020 Re-run the targeted test packages until green.

## Phase 3 — Refactor and verify

- [x] T021 Refactor for duplication/clarity with tests kept green (`gofmt -w` the touched
      packages).
- [x] T022 Run `go vet ./...` and `go test ./... -count=1`.
- [x] T023 Run `go run ./scripts/check-go-quality.go`.
- [x] T024 Confirm no forbidden file was touched (no `MergeActor`, `ProcessRegistryActor`,
      `NodeActor`, `MCPEventJournalActor`, `ConfigActor`, `wontonsched`, `internal/session`,
      `internal/worker`, `internal/sandbox`, `web/`, and no Stage 7 IM types).
- [x] T025 Write `/.sofa/artifacts/summary.md` with the factual change summary and verification
      evidence.
