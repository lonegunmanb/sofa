# Slice 045 — Unified `UpstreamRef` contract; `worker`/`merge` switch from `based_source` to `upstream`

**Status**: complete. Blueprint: `docs/stage5/045-upstream-replaces-based-source.md` (followed verbatim; no conflict with the delivery prompt).

## What shipped

1. **New shared contract package** `internal/spec/upstream_ref.go`:
   - `ResolvedUpstream{URL, Ref, CommitSHA, SourceAddr}`, `UpstreamSpec{Value, Expression, URL}`.
   - `ParseUpstreamValue` (Forms A/B), `ParseUpstreamExpr` (Form C deferral), `ValidateBlockReference`
     **relocated** from `internal/worker/spec` (which now delegates — one implementation, no duplicate).
   - Form A accepts `source` objects, `worker` objects, `merge` objects and `dynamic_worker.<n>.workers["k"]`
     element objects (worker-shaped: `work_branch` + `commit_sha`, optionally `url`), rejects every other block
     kind, whole `dynamic_worker` blocks, bare strings, `null`, numbers, bools, lists and non-object values.
   - Form B requires **exactly** `{ source = source.<name>, ref = "<branch_or_tag>" }`; `ref` is validated with
     `ValidateBranchName` so branches and tags both pass and remote tags are supported.
   - Form C (whole value unknown at Plan) is accepted only when every variable root is `module` or `local`;
     the expression text is preserved for Apply-time re-validation.
2. **`worker` block**: allow-list entry `based_source` replaced by `upstream` (deleting the entry is the *only*
   rejection mechanism — `unsupported argument "based_source" in worker block`, no compatibility alias).
   `Config.BasedSource` → `Upstream` / `UpstreamExpr` / `UpstreamURL` / `UpstreamRef` / `UpstreamSHA`
   (`SourceURL` retained as the final resolved repository URL). `upstream` is required (`upstream is required`).
   `Values()` now also exposes `address`, `kind = "worker"`, `name` and `url`, so `upstream = worker.x` reads a
   complete `{kind, url, work_branch, commit_sha}` contract. `dynamic_worker` item type and instances gained `url`.
   JSON codec wire field is now `Upstream` (+`UpstreamExpr/URL/Ref/SHA` round-trip coverage).
3. **`merge` block**: same attribute/field migration, required `upstream`, emitted value gained `url`,
   multi-source ambiguity message now says `merge %q upstream references multiple distinct source repositories`.
   `sources` semantics untouched (`list(string)` of branch names — `046` territory).
4. **Planner / `.sofaplan`**: worker and merge configs persist `upstream`, `upstream_expr`, `upstream_url`,
   `upstream_ref`, `upstream_commit_sha` (`source_url` kept); `internal/plan/display.go` strips `upstream_expr`
   for both kinds so the operator view never shows an internal expression field.
5. **Apply-time evaluation** (`internal/applyeval`): `MaterializedMerge.Upstream corespec.ResolvedUpstream`;
   `evalApplyUpstream` re-evaluates a deferred expression and re-parses it with the same shared validator
   (Form C → A/B), so Plan and Apply share one parser. Workers are validated the same way; value builders
   (`buildWorkerValue`, `buildMergeValue`, dynamic instances) all expose `url`.
6. **`RunActor` SHA pinning**: when the Apply-time upstream carries a `CommitSHA` it is used **directly** as
   `BaseSHA` (no reverse branch lookup); only SHA-less upstreams fall back to
   `resolveBranchBaseSHA` → `GitAdapter.ResolveBranchSHA(ctx, url, ref, auth)` with the upstream source's
   credentials. `collectMergeBaseExprDeps` reads `upstream_expr`. Credential scan
   (`internal/actor/config/plan_refs.go`) gates on `upstream` and attributes credentials to the upstream's
   `source` block for both Form A and Form B.
7. **Docs / examples**: `docs/hcl-contract.md` gained a full `upstream` 引用契约 subsection (Forms A/B/C,
   per-kind read contract, frozen rejection messages, `.sofaplan` key names) and all samples migrated;
   `README.md`, `readme-en.md`, `docs/architecture-contract.md`, `examples/copilot-agy-self-host/main.sofa.hcl`
   migrated with Chinese/English parity.
8. **Internal RPC/daemon DTOs untouched structurally**: `BasedSource string \`json:"based_source"\`` remains in
   `internal/actor/node/types.go`, `internal/actor/merge/types.go`, `internal/worker/daemon/daemon.go`,
   `internal/worker/runner/types.go` and `internal/actor/run/run_actor.go` (`nodeStateRecord`), each annotated as
   carrying `ResolvedUpstream.Ref` for branch-provenance logs.

## Files touched

New: `internal/spec/upstream_ref.go`, `internal/spec/upstream_ref_test.go`,
`specs/045-upstream-replaces-based-source/{spec.md,plan.md,data-model.md,contracts/upstream-ref.md,tasks.md,summary.md}`.

Production: `internal/worker/spec/{schema.go,dynamic.go,deferred.go,json_codec.go}`,
`internal/merge/spec/schema.go`, `internal/planner/export.go`, `internal/plan/display.go`,
`internal/applyeval/{eval.go,context.go}`, `internal/actor/config/plan_refs.go`,
`internal/actor/run/run_actor.go`, `internal/worker/runner/{merge_primitive.go,worker_runner.go}`,
plus DTO comments in `internal/actor/{node,merge}/types.go`, `internal/worker/daemon/daemon.go`,
`internal/worker/runner/types.go`.

Tests/fixtures: `internal/worker/spec/{worker_test.go,dynamic_test.go}`,
`internal/merge/spec/schema_test.go`, `internal/planner/{worker_test.go,module_test.go,dynamic_worker_merge_test.go,export_test.go,writable_paths_boundary_test.go,cold_start_test.go}`,
`internal/plan/plan_test.go`, `internal/applyeval/eval_test.go`,
`internal/actor/run/{run_test.go,run_actor_test.go,run_integration_test.go}`,
`internal/actor/config/config_test.go`, `internal/cli/{command_test.go,cli_apply_test.go,cli_integration_test.go}`,
`internal/server/{server_test.go,server_integration_test.go}`, `examples/examples_test.go`.

Docs: `docs/hcl-contract.md`, `docs/architecture-contract.md`, `README.md`, `readme-en.md`,
`examples/copilot-agy-self-host/main.sofa.hcl`.

## Verification gates (real output)

1. `gofmt -l .` → **no output**.
2. `go vet ./...` → **no output**.
3. `go test ./... -count=1` → **45/45 packages `ok`, zero `FAIL`**; verbose run reports **648 top-level PASS,
   13 SKIP (environment-gated), 0 FAIL**.
4. `go build ./...` → **no output**.
5. `Select-String -Pattern 'based_source'` over `*.go,*.md,*.hcl`:
   - code hits **only** in the RPC/daemon/persisted-state DTO field + JSON tags listed above
     (`internal/actor/node/types.go` ×4, `internal/actor/merge/types.go` ×2, `internal/worker/daemon/daemon.go` ×2,
     `internal/worker/runner/types.go` ×2, `internal/actor/run/run_actor.go` ×1) plus the deliberate negative
     contract tests (`internal/worker/spec/worker_test.go` ×3, `internal/merge/spec/schema_test.go` ×2) which assert
     the hard rejection — removing them would remove the contract proof;
   - remaining hits are frozen historical documents (`docs/stage1..5/*`, `specs/005..045`) which the blueprint
     (§8) does not require rewriting, plus the new removal documentation in `docs/hcl-contract.md`.
6. `based_source_expr` → **zero** occurrences in production code, tests, plan output or examples; only historical
   `specs/027-apply-deferred-evaluator/research.md` and this slice's own artifacts mention it.
7. `git status --porcelain` → only the slice's own files (no scratch/untracked junk).

## Deviations / notes

1. **Gate-5 allow-list extended** to the negative contract tests and to `internal/actor/run/run_actor.go`
   (`nodeStateRecord`, persisted actor state JSON) plus the removal documentation in `docs/hcl-contract.md`.
   The frozen historical docs/specs keep their historical wording by design.
2. **`ValidateBlockReference` relocation**: semantics preserved (`address`/`kind` must be known; a wholly-unknown
   value is still rejected there) except that it no longer requires the whole object to be known — a `source`
   block value carries `commit_sha = unknown` at Plan time, so an `IsWhollyKnown` gate would reject every Form A
   source reference. `internal/worker/spec` now delegates to the shared implementation.
3. **Explicit Form B is never ambiguous**: `{ source = source.X, ref = ... }` always resolves to `source.X`'s URL, so
   the multi-source ambiguity error now only fires for URL-less upstreams resolved through the AST walk. Two prior
   planner tests that asserted ambiguity for explicit refs were rewritten to reflect the new contract.
4. **Child modules must declare their own `source`**: an explicit `upstream` reference no longer silently inherits a
   root module's single source, so several child-module fixtures gained explicit `source` blocks with the same URL
   and `token_ref` (env-ref assertions unchanged).
5. **Workers defer when the upstream exposes neither ref nor SHA** (e.g. a plan-time `worker` whose own SHA is still
   unknown); the existing Apply-time deferred path is reused rather than inventing a new mechanism.
6. **Worker values gained `address`/`kind`/`name`** in addition to the required `url`, matching the Apply-time
   builder; `dynamic_worker` instances stay `kind`-less and are recognised by the `work_branch` + `commit_sha` shape.
7. **Annotated tag peeling** was not needed: `git ls-remote <url> <ref>` already returns the peeled `^{}` commit for
   annotated tags and no adapter test exposed a gap, so `GitAdapter` was left unchanged (extending it blindly would
   have violated "no unrelated changes"). Remote tags via `ref = "v1.2.0"` are covered by unit tests.
8. **CRLF regression fixed**: an earlier PowerShell `Set-Content` pass converted four planner test files to CRLF and
   dropped trailing newlines; all were normalized back to LF with final newlines so `gofmt -l .` is empty.

No `golden` capability was re-implemented: the only allow-list edit is removing `based_source` and adding
`upstream`, and all meta-attribute/nested-block handling still defers to `golden.MetaAttributeNames` /
`golden.MetaNestedBlockNames`.
