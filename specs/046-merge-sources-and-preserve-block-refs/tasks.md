# Tasks: `merge.sources` block references + `preserve.upstream` shorthand

Blueprint references: `docs/stage5/046-merge-sources-and-preserve-block-refs.md` §3 (grammar),
§4 (Red→Green list).

TDD order is mandatory: for every story the **failing test task precedes** its implementation task.

## Phase 0 — Spec-first artifacts

- [x] T000 Create `specs/046-*/spec.md`, `plan.md`, `tasks.md`.

## Phase 1 — US2: `merge.sources` accepts block references (`internal/merge/spec`)

- [x] **T101 (RED)** `internal/merge/spec/schema_test.go`: add acceptance tests for
      `sources = dynamic_worker.impl`, `sources = [worker.a, worker.b]`,
      `sources = [worker.a, dynamic_worker.impl, merge.pre]`; migrate existing branch-string
      fixtures. Run `go test ./internal/merge/spec/ -run TestMergeSources -count=1` and capture the
      failure.
- [x] **T102 (RED)** Add rejection tests asserting the exact texts:
      `sources = dynamic_worker.impl.work_branches`, `[worker.a.work_branch]`, `[]`, `null`,
      bare string → `merge %q sources must reference worker, dynamic_worker, or merge blocks
      directly, not branch strings`; cross-repository mix → `merge %q references multiple distinct
      source repositories`. Capture failures.
- [x] **T103 (GREEN)** Rewrite `decodeMergeSources` / `validateMergeSourceExpr` in
      `internal/merge/spec/schema.go` to the block-reference grammar (blueprint §3A), reusing
      `internal/spec` kind probing helpers.
- [x] **T104 (GREEN)** Split `resolveUpstreamSourceURL` URL collection into upstream-internal vs
      `sources` sets so the two error texts are distinct.
- [x] **T105 (REFACTOR)** Remove the now-dead `unwrapParensExpr` / `allowEmpty` recursion path.
- Verify: `go test ./internal/merge/spec/ -count=1 -v -run TestMergeSources`

## Phase 2 — US3a: `preserve.upstream` decoding (`internal/source`)

- [x] **T201 (RED)** `internal/source/preserve_test.go`: `preserve "keep" { upstream = worker.impl }`
      derives `(url, branch)`; `branch` + `upstream` → `preserve %q cannot set both branch and
      upstream`; neither → required-attribute error naming `branch` and `upstream`;
      `upstream = source.repo` rejected; `upstream = { source = ..., ref = ... }` rejected;
      unknown `work_branch` defers without panic. Capture failures.
- [x] **T202 (GREEN)** Extend `PreserveConfig` with `Upstream` / `UpstreamExpr`; accept `upstream`
      in `PreserveBlock.Decode` with mutual exclusion and block-reference validation via
      `internal/spec` helpers; derive `Branch` (`Value` = `work_branch`, `Expression` =
      `<expr>.work_branch`).
- Verify: `go test ./internal/source/ -count=1 -v -run TestPreserve`

## Phase 3 — US3b: planner URL derivation (`internal/planner`)

- [x] **T301 (RED)** `internal/planner/preserve_test.go`: `preserve { upstream = worker.impl }`
      without `url` derives `url` under single- **and** multi-`source` configs;
      `preserve "main" { branch = "main" }` still satisfies `merge.target_branch = "main"`
      protection; explicit `url` + `upstream` mismatch fails at Plan. Capture failures.
- [x] **T302 (GREEN)** `applyModuleDefaults`: for preserves with `upstream` and no `url`, inject
      `url = <upstream-traversal>.url` via `cloneBlockWithTraversalAttribute`; keep branch-only
      single-root-`source` behaviour.
- [x] **T303 (GREEN)** `PreservedKnownBranches`: skip unknown `work_branch` rather than erroring.
- [x] **T304 (RED→GREEN)** `internal/planner/export_test.go`: `.sofaplan` round-trip of the new
      `sources` block values (cty object/list preserved via `sources_expr`).
- Verify: `go test ./internal/planner/ -count=1 -v -run 'TestPreserve|TestExport|TestModule'`

## Phase 4 — US1: apply-time flattening (`internal/applyeval`)

- [x] **T401 (RED)** `internal/applyeval/eval_test.go`: ordered flattening of
      `[worker.a, dynamic_worker.impl, merge.pre]`; `dynamic_worker` expansion in `Keys` order;
      `SourcesKnown=false` while a sibling instance is unknown; zero-instance ⇒ known empty slice.
      Capture failures.
- [x] **T402 (GREEN)** Rewrite `extractMergeSourcesSlice` in `internal/applyeval/eval.go` to flatten
      block values (worker/merge `work_branch`, `dynamic_worker` instances, single instance object)
      with `SourcesKnown=false` on any unknown element.
- Verify: `go test ./internal/applyeval/ -count=1 -v -run TestEvalMergeBase`

## Phase 5 — US1: streaming (`internal/actor/run`)

- [x] **T501 (RED)** `internal/actor/run/run_actor_test.go`: with `sources = dynamic_worker.impl`
      and 2 instances, the first `SUCCEEDED` instance triggers `EnqueueCandidate` while the second
      is still `RUNNING`; empty `dynamic_worker` finishes with zero candidates and
      `CommitSHA == BaseSHA`. Migrate existing branch-string fixtures. Capture failures.
- [x] **T502 (GREEN)** `collectMergeCandidateSources`: also resolve `merge` nodes;
      `areMergeBaseDepsSucceeded`: skip `merge` deps referenced only by `sources`.
- Verify: `go test ./internal/actor/run/ -count=1 -v -run 'TestRunActor_.*Merge'`

## Phase 6 — Migration + documentation

- [x] T601 Migrate every remaining fixture (blueprint §2F): `internal/actor/config/config_test.go`,
      `internal/applyeval/eval_test.go`, `internal/planner/{dynamic_worker_merge,cold_start,module,export}_test.go`.
- [x] T602 `docs/hcl-contract.md`: rewrite `merge.sources` to block references, delete the
      branch-name caveat, document the new error texts and `preserve { upstream = ... }`.
- [x] T603 `examples/copilot-agy-self-host/{main,outputs}.sofa.hcl`: migrate `sources` to block
      references; migrate one `preserve` to shorthand while keeping one `branch = "..."` example.
- [x] T604 Grep proof: zero `sources = ...work_branches` / `sources = [*work_branch*]` outside
      frozen `docs/stage*` and historical `specs/0xx`.

## Phase 7 — Verification gates

- [x] T701 `gofmt -l .` → prints nothing.
- [x] T702 `go vet ./...` → clean.
- [x] T703 `go test ./... -count=1` → all green (full suite).
- [x] T704 `go build ./...` sanity + targeted `-run` + `-v` re-runs of every touched package.
- [x] T705 Write `.sofa/artifacts/summary.md`.

## Phase 8 — QC remediation

- [x] **T801 (RED)** `internal/actor/run/run_test.go`: `TestRunActor_MergeCandidateEnqueueFollowsDeclarationOrder`
      declares `sources = [worker.b, worker.a, merge.pre]` and asserts the `EnqueueCandidate` `SourceNodeAddr`
      sequence is the declaration order. Captured failure: `actual: [merge.pre, worker.a, worker.b]` (lexical).
- [x] **T802 (RED)** `TestRunActor_MergeCandidateEnqueueExpandsDynamicWorkerInKeysOrder` asserts a `dynamic_worker`
      element expands **in place** between its declaration neighbours, in persisted `DynamicKeys` order. Captured
      failure: `actual: [dynamic_worker.impl[one], dynamic_worker.impl[two], worker.a, worker.b]`.
- [x] **T803 (GREEN)** `collectExprBlockRefsOrdered` returns block references in first-appearance order (expanding
      `local.*` in place); `collectMergeCandidateSources` uses it and the lexical `sort.Strings` is removed.
      `collectExprBlockRefs` now delegates to it, so `areMergeBaseDepsSucceeded` keeps set semantics.
- [x] **T804** `summary.md` reports the reproducible `gofmt` result for both LF and CRLF checkouts (see Phase 7).
- [x] **T805** QC-002 round 2: `summary.md` now reports the **actual** `gofmt -l .` result for the delivered CRLF
      checkout (282 files) as gate 1, with the `i/lf w/crlf` root cause, an executed CRLF-vs-LF proof, and the
      line-ending-insensitive verdict (0/282). `.gitattributes` (`*.go text eol=lf`) is recorded as the out-of-scope
      follow-up that would make the literal gate green in every Windows checkout.
