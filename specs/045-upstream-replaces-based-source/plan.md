# Technical Plan: Unified `UpstreamRef` Contract and `upstream` Attribute (`045-upstream-replaces-based-source`)

**Spec**: `specs/045-upstream-replaces-based-source/spec.md`
**Blueprint**: `docs/stage5/045-upstream-replaces-based-source.md`
**Constitution**: `.specify/memory/constitution.md` v1.5.1

## 1. Architecture Summary

`internal/spec` becomes the single home of the upstream contract. It exposes:

```go
type ResolvedUpstream struct{ URL, Ref, CommitSHA, SourceAddr string }
type UpstreamSpec struct{ Value cty.Value; Expression string; URL string }
func ParseUpstreamValue(val cty.Value, scope string) (ResolvedUpstream, error)
func ParseUpstreamExpr(expr hcl.Expression, ctx *hcl.EvalContext, scope string) (UpstreamSpec, ResolvedUpstream, bool, error)
func ValidateBlockReference(value cty.Value, expectedKind, scope string) error
```

`ValidateBlockReference` is **relocated** from `internal/worker/spec` (which keeps a thin delegating wrapper so existing
callers and tests are untouched). The relocation is forced by the import direction: `worker/spec` and `merge/spec` both
import `internal/spec`, so `internal/spec` cannot reuse the worker copy. This is de-duplication, not a new capability.

Plan-time flow:

1. `worker.Decode` / `merge.Decode` read the required `upstream` attribute and call `ParseUpstreamExpr`.
2. Form A/B values are validated and projected into `Config.Upstream*`; the raw expression text is always retained in
   `UpstreamExpr` for Apply-time re-evaluation of typed-unknown producer values (`upstream = worker.plan`).
3. Form C (a genuinely unknown value, e.g. `module.front.out`) is accepted only when every expression root is
   `module` or `local`; workers force the existing whole-worker deferred path, merges persist `upstream_expr`.
4. `ExecuteDuringPlan` resolves `SourceURL` from the parsed `ResolvedUpstream.URL`, then the existing AST traversal,
   then `SingleRootSourceURL()`.

Apply-time flow:

1. `applyeval` re-evaluates `upstream_expr` (when the planned value is not wholly known) or parses the stored value,
   producing `ResolvedUpstream`.
2. `MaterializedMerge.Upstream` replaces the string `BasedSource`; `workerspec.Config` carries the resolved fields.
3. `RunActor` uses `Upstream.CommitSHA` **directly** as `BaseSHA`; only an empty SHA falls back to
   `resolveBranchBaseSHA` → `GitAdapter.ResolveBranchSHA(ctx, url, ref, auth)`.
4. The outbound RPC/daemon `BasedSource` string fields are unchanged and now carry `Upstream.Ref`.

## 2. Package / File Change Matrix

| Package | File | Change |
|---|---|---|
| `internal/spec` | `upstream_ref.go` (new) | `ResolvedUpstream`, `UpstreamSpec`, `ParseUpstreamValue`, `ParseUpstreamExpr`, `ValidateBlockReference` |
| `internal/spec` | `upstream_ref_test.go` (new) | Form A/B/C acceptance & rejection tables |
| `internal/worker/spec` | `schema.go` | allow-list `based_source`→`upstream`; `Config` fields; `decodeCore`; `resolveUpstreamSourceURL`; delegate `ValidateBlockReference` |
| `internal/worker/spec` | `dynamic.go` | `itemAttrs["url"]`; propagate virtual worker `SourceURL` |
| `internal/worker/spec` | `deferred.go` | allow-list rename carries `upstream = <expr>` into the deferred object |
| `internal/worker/spec` | `json_codec.go` | wire field `BasedSource`→`Upstream`; round-trip `Upstream*` |
| `internal/worker/spec` | `worker_test.go`, `dynamic_test.go` | fixture migration + new contract tests |
| `internal/merge/spec` | `schema.go` | allow-list; `Config` fields; required `upstream` decode; `"url"` in emitted value; `resolveUpstreamSourceURL` |
| `internal/merge/spec` | `schema_test.go` | fixture migration + contract tests |
| `internal/planner` | `export.go` | `upstream`, `upstream_expr`, `upstream_url`, `upstream_ref`, `upstream_commit_sha` for worker/merge |
| `internal/planner` | `config.go`, `module.go` | upstream attribute inspection (Form A/B traversal already generic); module pass-through kept |
| `internal/plan` | `display.go` | strip `upstream_expr` for worker, merge, dynamic_worker content |
| `internal/plan` | `codec.go`/`model.go` | no `based_source` constants found — verify only |
| `internal/applyeval` | `eval.go` | `MaterializedMerge.Upstream`; `EvalMergeBase` upstream re-validation; `decodeWorkerConfig*`; `validateMaterializedWorker`; `resolveApplySourceURL` reads `upstream_expr`; `materializeUpstreamForApply` |
| `internal/applyeval` | `context.go` | add `url` to `buildWorkerValue`, `buildDynamicWorkerValue` items, `buildMergeValue`, `dynamicWorkerItemType` |
| `internal/actor/config` | `plan_refs.go` | gate `based_source`→`upstream`; wording of Apply-time fallback comment |
| `internal/actor/run` | `run_actor.go` | direct `Upstream.CommitSHA` pinning; `BasedSource` payload = `Upstream.Ref`; `upstream_expr` dep scan |
| `internal/actor/{node,merge}` | `types.go` | comment only: `BasedSource` carries the upstream ref |
| `internal/worker/{daemon,runner}` | `daemon.go`, `types.go` | comment only; any plan-key reads migrated |
| `internal/git` | `cli.go` (+ adapter helper) | branch-or-tag ref resolution with annotated-tag peel |
| docs/examples | `docs/hcl-contract.md`, `README.md`, `readme-en.md`, `examples/copilot-agy-self-host/main.sofa.hcl` | migrate to `upstream`, document Form B and the read contract |

## 3. Constitution Check (v1.5.1)

| Principle | Verdict | Justification |
|---|---|---|
| I — Spec-First / Blueprint Fidelity | ✔ | `spec.md`, this plan, `data-model.md`, `contracts/upstream-ref.md`, `tasks.md` precede all code; semantics copied from the 045 blueprint §3. |
| II — Never Re-Implement `golden` | ✔ | Only one allow-list entry is renamed/added. `for_each`/`depends_on`/`precondition`/`dynamic` remain filtered through `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames`; no custom meta handling is introduced. |
| III — TDD (Red → Green → Refactor) | ✔ | Six stories each list failing tests first; implementation follows only after the expected failure is observed. |
| IV — Layering & Injected Interfaces | ✔ | Pure domain parsing lives in `internal/spec` (no `os/exec`, no Dapr); Git behaviour stays behind `git.Adapter`; `git.Adapter` gains no new method. |
| V — Runtime Safety Invariants | ✔ | SHA pinning never relies on prompts; `Upstream.CommitSHA` is used directly; no branch-protection or QC gate changes. |
| VI — Quality Gates & Documentation | ✔ | `gofmt`, `go vet`, `go test ./...`, `go build`; contracts, docs, and examples migrate in the same slice. |

## 4. TDD Sequencing

1. **S1** — `internal/spec` parser + `ValidateBlockReference` relocation (tests first).
2. **S2** — worker schema (tests first) — depends on S1.
3. **S3** — merge schema (tests first) — depends on S1.
4. **S4** — planner/`.sofaplan`/display/dynamic_worker — depends on S2+S3.
5. **S5** — applyeval + RunActor + git ref peel — depends on S2+S3+S4.
6. **S6** — repository-wide fixture/doc/example migration and dead-helper refactor — depends on all.

## 5. Risk Register

| Risk | Impact | Mitigation |
|---|---|---|
| Import cycle (`internal/spec` ↔ `worker/spec`) | Build failure | Relocate `ValidateBlockReference`; worker keeps a delegating wrapper. |
| Typed-unknown Form A (`worker.plan` at plan has unknown `work_branch`/`commit_sha`) misclassified as Form C | SHA chain breaks | Treat known object types as Form A even when attributes are unknown; retain `UpstreamExpr` and re-evaluate at Apply. |
| Form B tag refs unsupported by `git ls-remote refs/heads/<ref>` | Apply failure | Resolve `refs/heads/<ref>` then `refs/tags/<ref>`, preferring the peeled `^{}` line; extend `PrepareWorkspace` to fetch tags. |
| `.sofaplan` unknown values lost | Form C broken | `internal/plan` codec uses cty msgpack, which preserves unknowns; covered by round-trip test. |
| Historical docs/specs still contain `based_source` | Gate 5 literal mismatch | Frozen records are not rewritten; `summary.md` documents the deviation and lists active-file residue only. |
| Display view leaks expression text | UX/regression | Strip `upstream_expr` explicitly and test it. |

## 6. Complexity Tracking

No unjustified complexity is introduced.

- No `golden` capability is re-implemented.
- The `ValidateBlockReference` relocation is a de-duplication required by the existing import direction, not a new
  validation mechanism; semantics are byte-for-byte identical.
- The only new Apply-time logic is one shared `ParseUpstreamValue` re-parse, replacing two duplicated branch-name
  checks.
