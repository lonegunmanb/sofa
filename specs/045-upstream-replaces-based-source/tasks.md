# Tasks: Unified `UpstreamRef` Contract (`045-upstream-replaces-based-source`)

**Input**: `spec.md`, `plan.md`, `data-model.md`, `contracts/upstream-ref.md`
**Blueprint**: `docs/stage5/045-upstream-replaces-based-source.md`

> TDD rule: every story lists failing test tasks **before** implementation tasks. `[P]` marks tasks that are safe to
> run in parallel with siblings.

## Phase 0: Spec-first artifacts

- [x] T000 `[P]` Author `spec.md`, `plan.md`, `data-model.md`, `contracts/upstream-ref.md`, `tasks.md`.

## Phase 1 (S1): `internal/spec` upstream contract

### Tests first (Red)

- [x] T101 `TestParseUpstreamValueSourceBlock` in `internal/spec/upstream_ref_test.go`: Form A `source` object
  extracts `URL`/`Ref`/`CommitSHA`/`SourceAddr`; unknown `commit_sha` yields `CommitSHA == ""`.
- [x] T102 `[P]` `TestParseUpstreamValueProducingBlocks`: worker object without `kind`, `dynamic_worker.x.workers["k"]`
  element, and `merge` object are accepted and projected.
- [x] T103 `[P]` `TestParseUpstreamValueFallbackObject`: `{source,ref}` with branch and tag refs accepted; missing key,
  extra key, non-`source` source, and invalid refs rejected with the frozen messages.
- [x] T104 `[P]` `TestParseUpstreamValueRejectsNonReferences`: bare string, legacy `source.repo.branch`, null, number,
  bool, list, `sandbox`/`harness`/`model_provider`/`preserve` objects, whole `dynamic_worker` object.
- [x] T105 `[P]` `TestParseUpstreamExprDeferredModuleOutput`: unknown `module.front.out` → `deferred=true` and
  `Expression` preserved; unknown `worker.x` attribute → plan-time error naming module/local.
- [x] T106 `[P]` `TestValidateBlockReferenceRelocated`: relocated validator preserves exact semantics and the worker
  wrapper still compiles/behaves.

### Implementation

- [x] T111 Implement `internal/spec/upstream_ref.go` (types + Forms A/B/C + `ValidateBlockReference`).
- [x] T112 Delegate `internal/worker/spec.ValidateBlockReference`/`validateBlockReference` to `corespec`.

## Phase 2 (S2): worker schema

### Tests first (Red)

- [x] T121 `TestWorkerRejectsLegacyBasedSource`, `TestWorkerRequiresUpstream`,
  `TestWorkerRejectsBareStringUpstream` in `internal/worker/spec/worker_test.go`.
- [x] T122 `[P]` `TestWorkerUpstreamSourceBlockResolvesSourceURL`,
  `TestWorkerUpstreamWorkerBlockPropagatesRefAndURL`,
  `TestWorkerUpstreamFallbackObjectAccepted`.
- [x] T123 `[P]` `TestWorkerUpstreamUnknownModuleOutputDefers` (deferred expression contains `upstream =`).
- [x] T124 `[P]` `TestWorkerValuesExposeURL`, `TestWorkerConfigJSONRoundTripUpstream` in
  `internal/worker/spec/json_codec_test.go`.

### Implementation

- [x] T131 `schema.go`: allow-list rename, `Config` fields, `decodeCore`, `resolveUpstreamSourceURL`, `Values()` `url`.
- [x] T132 `json_codec.go`: `Upstream` wire field; `deferred.go` verification.

## Phase 3 (S3): merge schema

### Tests first (Red)

- [x] T141 `TestMergeRejectsLegacyBasedSource`, `TestMergeRequiresUpstream`, `TestMergeUpstreamResolvesSourceURL`,
  `TestMergeUpstreamFallbackAccepted`, `TestMergeEmittedValueExposesURL` in `internal/merge/spec/schema_test.go`.
- [x] T142 `[P]` `TestMergeUpstreamAmbiguityMentionsUpstream`.

### Implementation

- [x] T151 `internal/merge/spec/schema.go`: allow-list, `Config`, `Decode`, `ExecuteDuringPlan` `url`,
  `resolveUpstreamSourceURL`.

## Phase 4 (S4): planner, `.sofaplan`, display, dynamic_worker

### Tests first (Red)

- [x] T161 `internal/planner/export_test.go`: `TestPlanJSONUsesUpstreamKeysAndNoBasedSource`,
  `TestPlanRoundTripPreservesUpstream`.
- [x] T162 `[P]` `internal/plan/plan_test.go`: `TestDisplayStripsUpstreamExpr`.
- [x] T163 `[P]` `internal/planner/dynamic_worker_merge_test.go`: `TestDynamicWorkerItemExposesURL`.
- [x] T164 `[P]` `internal/planner/module_test.go`: `TestModuleOutputUpstreamResolvesSourceURL`.

### Implementation

- [x] T171 `planner/export.go` upstream keys; `plan/display.go` strips `upstream_expr`; `worker/spec/dynamic.go` `url`.

## Phase 5 (S5): Apply-time evaluation, RunActor pinning, git ref peel

### Tests first (Red)

- [x] T181 `internal/applyeval/eval_test.go`: `TestEvalWorkerRevalidatesUpstreamAtApply`,
  `TestEvalMergeRevalidatesUpstreamAtApply`.
- [x] T182 `[P]` `internal/actor/config/config_test.go`: `TestCredentialScanFollowsUpstreamFormAAndB`.
- [x] T183 `[P]` `internal/actor/run/run_actor_test.go`: `TestRunActorPinsUpstreamCommitSHAWithoutBranchLookup`,
  `TestRunActorResolvesExplicitRefWithSourceCredentials`, `TestRunActorDeferredModuleUpstreamPinsAtApply`.
- [x] T184 `[P]` `internal/git/ref_resolution_integration_test.go` (`//go:build integration`):
  `TestResolveBranchSHAFindsBranchesAndPeelsTags`.

### Implementation

- [x] T191 `applyeval/eval.go` + `context.go`.
- [x] T192 `actor/config/plan_refs.go` gate/comment.
- [x] T193 `actor/run/run_actor.go` direct SHA pinning and `upstream_expr` dep scan.
- [x] T194 `internal/git/cli.go` branch/tag resolution with `^{}` peel + `PrepareWorkspace` tag fetch.
- [x] T195 Comment-only updates in the four stable DTO files.

## Phase 6 (S6): repository migration, docs, examples, refactor

- [x] T200 Red: run the gate suite and capture every `based_source` failure as the S6 red state.
- [x] T201 `[P]` Migrate every Go fixture in `internal/**` from `based_source` to `upstream`.
- [x] T202 `[P]` Migrate `docs/hcl-contract.md`, `README.md`, `readme-en.md`, `examples/copilot-agy-self-host/main.sofa.hcl`,
  `examples/examples_test.go` (leave frozen `docs/stage*` and historical `specs/*` untouched).
- [x] T203 Refactor: remove dead `resolveBasedSourceURL` remnants / unused helpers; re-run gates.
- [x] T204 Write `summary.md` and `.sofa/artifacts/summary.md` with gate output and residual allow-list.
- [x] T205 Verification gates: `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, `go build ./...`,
  legacy-attribute scan, `git status --porcelain`.
