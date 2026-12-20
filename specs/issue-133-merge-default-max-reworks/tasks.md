# Tasks — Issue #133 Default `merge.max_reworks` to Upstream Branch Count

- [x] T001 Add `MaxReworksSet` to `mergespec.Config` and detect explicit `max_reworks`
  (including `0`/`1`) in `decodeMergeMaxReworks`.
- [x] T002 Add `StaticSourceBranchCount` and default omitted static source lists to their branch
  count while preserving the omitted marker for dynamic/apply-time sources.
- [x] T003 Export `max_reworks_set` through `internal/planner` merge plan encoding.
- [x] T004 Add `MaxReworksSet` to `applyeval.MaterializedMerge` and implement
  `resolveMergeMaxReworks` with explicit override, apply-time source count, and archived-plan
  fallback semantics.
- [x] T005 Propagate `MaxReworksSet` through `run.MergePolicy` and `sofahooks` config/materialization
  conversions.
- [x] T006 Sync merge rework budget/explicit metadata onto RunActor node state and extract
  `materializeMergeConfig` for omitted-vs-explicit override layering.
- [x] T007 Update RunActor effective budget resolution and backward-compatible
  `lookupMergeMaxReworks` to use planned/resolved branch counts with `2` fallback.
- [x] T008 Audit `node_config_summary.go` and confirm merge nodes have no config summary projection
  requiring changes.
- [x] T009 Add merge schema unit tests for static 2/3/5 branches, dynamic_worker/concat omitted,
  and explicit 0/1 overrides.
- [x] T010 Add applyeval tests for planned static branches, plan export markers, and dynamic
  apply-time resolved branch count.
- [x] T011 Add diverge/HCL override tests preserving omitted vs explicit `max_reworks`.
- [x] T012 Add RunActor integration tests for static 3-branch and dynamic 2-branch defaults and
  explicit 0/1 override enforcement; add backward-compatibility helper unit test.
- [x] T013 Update `docs/hcl-contract.md` with omitted default, dynamic resolution, explicit 0/1,
  and archived-plan fallback behavior.
- [x] T014 Run targeted `go test -race -count=1` and `golangci-lint` verification; write
  `/.sofa/artifacts/summary.md`.
- [x] T015 QC-001: derive streaming merge default cardinality independently of branch-name
  publication (static plan count and expanded `dynamic_worker` fan-out via partial runtime
  projection), honoring it in `resolveMergeMaxReworks`/`effectiveMergeMaxReworks`; fallback `2`
  only when cardinality is genuinely unavailable.
- [x] T016 QC-002: treat legacy archived numeric `max_reworks` without `max_reworks_set` as
  authoritative explicit through materialization and RunActor state; derive count only when both
  fields are absent.
- [x] T017 QC-003: clear `MaxReworksSet` on any omitted/null diverge override regardless of
  source publication and select the omitted branch-count budget from known cardinality.
- [x] T018 Add applyeval streaming static/dynamic/archived/legacy tests, RunActor streaming
  static/dynamic integration tests, diverge null override test, and internal helper regression
  tests; keep docs/contract/summary synchronized.
- [x] T019 QC-001 round 2: count unknown expanded dynamic-worker item objects in
  `SourceBranchCount` so `values(dynamic_worker.workers)` and comprehension source expressions
  resolve streaming cardinality; add schema and RunActor regression tests.
- [x] T020 QC-004: require known cty set length in `sourceBranchCount` before iterating provisional
  entries, dedupe branch names extracted from set collections, and add schema/EvalMergeBase/RunActor
  regression coverage for overlapping `toset(...)` inputs and resolved duplicate coalescing.
- [x] T021 QC-005: count distinct stable identities of canonical singleton block references before
  falling back on an unresolved cty set length, preserve dynamic-item fallback, and add schema,
  EvalMergeBase, and RunActor streaming regressions for distinct/overlapping static sets and legacy
  omitted-budget archives.
