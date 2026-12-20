# Plan — Issue #133 Default `merge.max_reworks` to Upstream Branch Count

## Design

1. **Plan-time decode (`internal/merge/spec`)**:
   - Add `MaxReworksSet bool` to `mergespec.Config`.
   - Detect explicit `max_reworks` from the HCL block attributes (including `0` and `1`).
   - When omitted and `sources` is statically countable (single worker/merge/serialized_worker
     reference or tuple/list/set of those references), set `MaxReworks = len(sources)` while
     keeping `MaxReworksSet = false`.
   - For `dynamic_worker`, `concat(...)`, or unknown/apply-time source expressions, retain the
     `MaxReworksSet = false` omitted marker so apply-time evaluation can derive the default from
     the resolved branch list. The plan-time fallback value remains `2` for legacy consumers.

2. **Plan export (`internal/planner`)**:
   - Emit `max_reworks_set` alongside `max_reworks` in `encodeMergeConfig` so apply-time and
     actor layers can distinguish omitted from explicit values.

3. **Apply-time materialization (`internal/applyeval`)**:
   - Add `MaxReworksSet` to `MaterializedMerge`.
   - Replace the hard-coded default logic in `EvalMergeBase` with `resolveMergeMaxReworks`:
     - explicit (`max_reworks_set == true`) wins, including `0`/`1`;
     - omitted (`max_reworks_set == false`) derives `len(sources)` when `sourcesKnown`;
     - legacy plans without `max_reworks_set` honor a serialized `max_reworks` if present, else
       derive `len(sources)` when known, falling back to `2` only when no count is available.

4. **Diverge / HCL override (`internal/diverge`)**:
   - Combined HCL overrides keep an omitted `max_reworks` absent (never synthesizing the
     attribute) and keep an explicit override value verbatim. `MergePolicy` propagation carries
     `MaxReworksSet` through derived configurations.

5. **RunActor enforcement (`internal/actor/run`)**:
   - Propagate `MaxReworksSet` through `run.MergePolicy` and `sofahooks` (`EvalMergeBase` and
     `mergePolicyFromConfig`).
   - Persist `MergeMaxReworks`, `MergeMaxReworksSet`, and `MergeMaxReworksExplicit` on
     `nodeStateRecord`, synced during reconcile from the evaluated policy.
   - Extract `materializeMergeConfig` for merge override layering: explicit overrides always win,
     null/omitted overrides always clear the explicit marker and select the known branch-count
     default even while sources are streaming (QC-003), falling back to `2` only when cardinality
     is unavailable.
   - Update `effectiveMergeMaxReworks` / `lookupMergeMaxReworks`:
     - explicit values (including `0`/`1`) always win;
     - omitted values use the resolved `ExpectedSources` count when known;
     - archived plans without `max_reworks_set` honor a serialized numeric `max_reworks`
       as authoritative explicit; only when both fields are absent derive from planned/resolved
       branch count, falling back to `2` only when no count exists.
     - streaming merges derive omitted defaults from static plan cardinality or already-expanded
       `dynamic_worker` fan-out cardinality even while branch names remain unpublished (QC-001).
   - `node_config_summary.go` audited: it projects worker/fallback configuration only and has no
     merge configuration projection to change; fallback `max_reworks` behavior is unchanged.

6. **Docs (`docs/hcl-contract.md`)**:
   - Document omitted default, static vs dynamic resolution, explicit `0`/`1` precedence, and
     archived-plan fallback.

## Old-Path Parity Table

| Existing Invariant | Production Caller / Location | Regression Coverage |
| --- | --- | --- |
| Explicit `max_reworks = 0` still honored during decode/apply | `decodeMergeMaxReworks` (`internal/merge/spec/schema.go:246`), `resolveMergeMaxReworks` (`internal/applyeval/eval.go:483`) | `TestMergeMaxReworksDefaultsToStaticSourceBranchCount`, `TestEvalMergeBaseDefaultMaxReworksFromPlannedBranches`, `TestRunActor_EmptyDynamicZeroCandidateMergeMaxReworksAndDecisions`, `TestRunActor_MergeExplicitMaxReworksOverridesBranchCount` |
| Explicit `max_reworks = 1` still wins over branch count | `resolveMergeMaxReworks` (`internal/applyeval/eval.go:483`), `effectiveMergeMaxReworks` (`internal/actor/run/run_actor.go:11673`) | `TestMergeMaxReworksDefaultsToStaticSourceBranchCount`, `TestEvalMergeBaseDefaultMaxReworksFromPlannedBranches`, `TestLookupMergeMaxReworksBackwardCompatibilityAndResolvedCount`, `TestRunActor_MergeExplicitMaxReworksOverridesBranchCount` |
| Static 2/3/5-branch merges without `max_reworks` use branch count | `decodeMergeMaxReworks` -> `StaticSourceBranchCount` (`internal/merge/spec/schema.go:246,281`); `EvalMergeBase` (`internal/applyeval/eval.go:433`) | `TestMergeMaxReworksDefaultsToStaticSourceBranchCount`, `TestEvalMergeBaseDefaultMaxReworksFromPlannedBranches`, `TestRunActor_MergeReworkLimitDefaultsToResolvedBranchCount` |
| Dynamic `dynamic_worker` sources resolve branch count at apply time | `StaticSourceBranchCount` omitted marker (`internal/merge/spec/schema.go`), `resolveMergeMaxReworks` (`internal/applyeval/eval.go:483`), `syncMergeMaxReworks` (`internal/actor/run/run_actor.go:4711`) | `TestEndToEndPlanArchiveRoundTripDeletedSourceAndSensitivity`, `TestRunActor_MergeReworkLimitDefaultsToDynamicResolvedBranchCount` |
| Plan export carries omitted vs explicit marker | `encodeMergeConfig` (`internal/planner/export.go:1191`) | `TestEvalMergeBaseDefaultMaxReworksFromPlannedBranches` |
| Diverge/HCL override preserves omitted vs explicit `max_reworks` | `ApplyHCLOverride` merge derivation; `mergePolicyFromConfig` (`internal/actor/run/sofahooks/hooks.go:355`) | `TestApplyMergeMaxReworksOmittedAndExplicitPreservation` |
| Archived plans omitting both budget fields still derive planned/resolved count; legacy numeric values stay authoritative | `lookupMergeMaxReworks` (`internal/actor/run/run_actor.go:11630`), `resolveMergeMaxReworks` (`internal/applyeval/eval.go:490`), `effectiveMergeMaxReworks` (`internal/actor/run/run_actor.go:11673`) | `TestLookupMergeMaxReworksBackwardCompatibilityAndResolvedCount`, `TestEvalMergeBaseStreamingCardinalityAndLegacyBudgets` |
| Streaming merges honor known static/expanded-dynamic cardinality before all sources publish | `SourceBranchCount` (`internal/merge/spec/schema.go:289`), partial dynamic projection (`internal/applyeval/context.go:794`), `addDynamicRuntimeResult` (`internal/actor/run/run_actor.go:10396`) | `TestEvalMergeBaseStreamingCardinalityAndLegacyBudgets`, `TestRunActor_MergeReworkLimitDefaultsStreamingStaticCardinality`, `TestRunActor_MergeReworkLimitDefaultsStreamingDynamicCardinality` |
| Merge override layering preserves explicit vs omitted semantics and null clear while streaming | `materializeMergeConfig` (`internal/actor/run/run_actor.go:4779`), `applyMergeNodeOverride` (`internal/actor/run/run_actor.go:4749`) | `TestApplyMergeMaxReworksOmittedAndExplicitPreservation`, `TestMaterializeMergeConfigOmittedOverrideClearsExplicitLimitWhileStreaming` |

## Test Strategy

- Unit: merge schema static/dynamic/explicit matrix; applyeval static plan export and dynamic
  end-to-end resolution; diverge override preservation; RunActor lookup/effective helpers.
- Integration: RunActor static 3-branch default rework budget, dynamic 2-branch resolved budget,
  and explicit `0`/`1` override enforcement.
- Verification: targeted `go test -race -count=1` across changed packages and
  `golangci-lint run` on changed packages.

## Files Touched

- `internal/merge/spec/schema.go`, `internal/merge/spec/schema_test.go`
- `internal/planner/export.go`
- `internal/applyeval/eval.go`, `internal/applyeval/eval_test.go`
- `internal/diverge/merge_eval_test.go`
- `internal/actor/run/eval_hooks.go`, `internal/actor/run/sofahooks/hooks.go`
- `internal/actor/run/run_actor.go`, `internal/actor/run/run_test.go`,
  `internal/actor/run/merge_max_reworks_internal_test.go`
- `docs/hcl-contract.md`
- `specs/issue-133-merge-default-max-reworks/{spec,plan,tasks}.md`
