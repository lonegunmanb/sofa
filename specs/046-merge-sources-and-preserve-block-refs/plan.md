# Implementation Plan: `merge.sources` block references + `preserve.upstream` shorthand

Blueprint: `docs/stage5/046-merge-sources-and-preserve-block-refs.md` §3/§4.

## Package-by-Package Change Map

| Package / file | Change |
|---|---|
| `internal/merge/spec/schema.go` | Replace branch-string grammar in `decodeMergeSources` / `validateMergeSourceExpr` with block-reference grammar: accept a `worker` / `merge` / `dynamic_worker` object, or a non-empty `list`/`tuple`/`set` of those (plus a single `dynamic_worker` instance object), and Apply-time `cty.DynamicPseudoType`. Reject `null`, `[]`, bare strings, string lists with the exact branch-string message. Split repository-consistency checks inside `resolveUpstreamSourceURL` so `sources` clashes report `merge %q references multiple distinct source repositories`. Keep `Sources` + `SourcesExpr`. |
| `internal/merge/spec/schema_test.go` | Migrate fixtures; add Red tests for the new grammar + every failure-catalog row. |
| `internal/source/schema.go` | `PreserveBlock` accepts `upstream`; `branch`/`upstream` mutual exclusion; validate `upstream` is a `worker`/`merge` block value (reject `source` and `{source, ref}`); derive `Branch = {Value: upstream.work_branch, Expression: "<expr>.work_branch"}`; carry `Upstream`/`UpstreamExpr` on `PreserveConfig`. |
| `internal/source/preserve_test.go` | Red tests for shorthand, mutual exclusion, source-block rejection, unknown `work_branch` deferral. |
| `internal/planner/defaults.go` | When a `preserve` omits `url`: `upstream`-backed blocks inject `url = <upstream-traversal>.url` (no Root-singleton requirement); `branch`-only blocks keep the existing single-root-`source` behaviour and error texts. |
| `internal/planner/config.go` | `PreservedKnownBranches` skips preserves whose branch is unknown (already true when `branch` is absent; assert it). |
| `internal/planner/*_test.go` | Preserve URL derivation tests (single/multi-`source`); migrate `sources` fixtures; `.sofaplan` round-trip in `export_test.go`. |
| `internal/planner/export.go` | `encodeMergeConfig` continues to serialise `sources` (cty) + `sources_expr`; `encodePreserveConfig` keeps the existing object shape (no consumer needs `upstream_expr`). |
| `internal/applyeval/eval.go` | Rewrite `extractMergeSourcesSlice` to flatten block values into ordered branch names (worker/merge `work_branch`, `dynamic_worker` instances in `Keys` order, single instance object); unknown element ⇒ `(nil, false, nil)`. Keep `EvalReadyMerge` error. |
| `internal/applyeval/context.go` | No shape change; verify `buildPreserveValue` still matches plan display. |
| `internal/actor/run/run_actor.go` | `areMergeBaseDepsSucceeded` skips `worker`/`dynamic_worker`/`merge` deps referenced only by `sources`; `collectMergeCandidateSources` also resolves `merge` nodes; per-instance enqueue preserved. |
| `internal/actor/run/run_test.go` | Migrate fixtures; add streaming test with `sources = dynamic_worker.impl` (2 instances). |
| `docs/hcl-contract.md` | Rewrite `merge.sources` to block references, delete the branch-name caveat, document new error texts and `preserve { upstream = ... }`. |
| `examples/copilot-agy-self-host/*.sofa.hcl` | `sources = dynamic_worker.implement_slices.work_branches` → `sources = dynamic_worker.implement_slices`; one `preserve` migrated to shorthand, one `branch = "..."` example retained. |

## Constitution Check

| Principle | Status | Notes |
|---|---|---|
| I — Spec-First | PASS | `specs/046-*/` created before code. |
| II — Anti-Monolith | PASS | One slice: `merge.sources` grammar + `preserve.upstream`. No `dynamic_worker`/`action`/`after`/`trap` work. |
| III — TDD | PASS | Every story lists failing test tasks before implementation tasks. |
| IV — Two-Tier Tests | PASS | All new tests are Tier 1, deterministic, offline; no adapter boundary touched. |
| V — Runtime Safety | PASS | No prompt-based gating introduced; Plan-time repository-consistency checks stay structural. |
| VI — **`golden` not re-implemented** | PASS | HCL decoding still via `golden.Decode`; `validateMergeSchema` / `PreserveBlock.Decode` keep delegating meta handling to `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames`. No custom `for_each` / `depends_on` / `precondition` / `dynamic` checks added. |

## Complexity Tracking

No violations. The change reuses existing `internal/spec` helpers (`ParseUpstreamExpr`,
`ParseUpstreamValue`, `ValidateBlockReference`, `BranchRef`) and the existing
`cloneBlockWithTraversalAttribute` planner helper rather than adding parallel validators.

## Rollout / Migration

Branch-string fixtures across `internal/merge/spec`, `internal/applyeval`, `internal/actor/run`,
`internal/actor/config`, `internal/planner`, plus `examples/copilot-agy-self-host`.
Historical `specs/0xx` archives and frozen `docs/stage*` blueprints are intentionally untouched.
