# Spec: Slice 143 — Taint/Toleration Primitives and `tolerations` HCL Schema, Apply-Time Evaluation, and `diverge` Contract

**Feature**: `specs/143-worker-and-merge-tolerations-schema-and-applyeval/`
**Blueprint**: `docs/stage9/143-worker-and-merge-tolerations-schema-and-applyeval.md`
**Design**: `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §1, §2.1, §2.2
**Track**: Stage 9 Track E (worker taints & dynamic task tolerations)
**Depends on**: none (pure schema / plan-export / `applyeval` / `diverge` layer). **Enables**: `144`.

## 1. Problem statement

Stage 9 Track E lets operators taint workers (`gpu`, `maintenance`, `node.sofa.io/upgrading:v2`)
and lets workflow authors declare, per task, which taints a task tolerates. Slice `143` delivers the
*authoring and evaluation* half only: the single shared taint/toleration primitive library, the
`tolerations` HCL attribute on `worker`, on `dynamic_worker` / `serialized_worker` worker elements,
and on `merge`, plus apply-time dynamic evaluation (so a downstream node can tolerate whatever taints
an upstream node reported) and full `diverge` export/override support.

No scheduling decision is made in this slice: no Actor, runtime, HTTP, or Web UI changes. Placement
(`ProcessRegistryActor` taints, `ToleratesAll` gating) is slice `145`+.

## 2. User stories

- **US1 — Operator vocabulary is validated once**: as an operator, a taint/toleration token I write is
  validated by exactly one implementation (`internal/spec`), accepting `gpu`,
  `node.sofa.io/upgrading:v2`, `canary_01` and rejecting `""`, `"has space"`, `"a,b"`,
  `"-starts-with-dash"`, `".dot"`, or a 129-character token.
- **US2 — Bounded sets**: as a reviewer, a toleration set is deduplicated, sorted ascending, and
  capped at 64 distinct entries so it can never blow up scheduler payloads.
- **US3 — Task-side tolerations only**: as a workflow author I declare `tolerations` on a `worker`,
  inside a `dynamic_worker` / `serialized_worker` worker element, or on a `merge`; a top-level
  `tolerations` on the outer `dynamic_worker` / `serialized_worker` block is rejected at Plan time
  with `unsupported argument "tolerations"`.
- **US4 — Plan-time fast failure**: as a workflow author, an illegal token that is already known at
  Plan time fails the plan immediately instead of at apply.
- **US5 — Upstream-driven tolerations**: as a workflow author I may write
  `tolerations = jsondecode(worker.upstream.result).tolerations` (or `[worker.upstream.result]`);
  Plan succeeds without panicking, defers evaluation, and Apply resolves it against the upstream
  node's runtime result — still enforcing token validity on the resolved strings.
- **US6 — Merge parity**: as a workflow author, `merge` accepts static and apply-time tolerations, and
  `applyeval.EvalMergeBase` (used by the streaming dispatch path) yields
  `MaterializedMerge.Tolerations`.
- **US7 — Diverge parity**: as an operator, `sofa diverge` exports `tolerations`, exposes
  `self.tolerations`, renders it for dynamic shards, and accepts overrides such as
  `tolerations = concat(self.tolerations, ["canary"])` in both `merge` and `replace` modes.

## 3. Functional requirements

- **FR-001** `internal/spec/taints.go` defines `MaxTaintsPerEntity = 64` and
  `TaintTokenPattern = ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`.
- **FR-002** `ValidateTaintToken(raw string) error` rejects empty strings, tokens longer than 128
  characters, and any token that does not match `TaintTokenPattern`.
- **FR-003** `NormalizeTaintSet(tokens []string) ([]string, error)` validates every token, dedupes,
  sorts ascending, returns `nil` for an empty input, and rejects more than `MaxTaintsPerEntity`
  *distinct* entries with
  `taint/toleration set size %d exceeds maximum of %d entries`.
- **FR-004** `ToleratesAll(taskTolerations, workerTaints []string) bool` returns `true` for an
  untainted worker, otherwise reports whether `taskTolerations` is a superset of `workerTaints`.
  (Used by later slices; delivered here so the primitive has one home.)
- **FR-005** `EvalTolerationsValue(val cty.Value, scope string, allowUnknown bool) (tokens []string,
  known bool, err error)` implements the frozen decode contract:
  - unmark deep; `cty.NilVal` / `null` ⇒ `(nil, true, nil)`;
  - wholly unknown value ⇒ `allowUnknown ? (nil, false, nil) : error "%s tolerations must be wholly known"`;
  - require a `list` / `set` / `tuple`;
  - per element: unmark, null check first (`%s tolerations elements must not be null`), then the
    unknown check *before* `AsString()` (so `cty.UnknownVal(cty.String)` cannot panic), then the
    string type check, `AsString()`, and `ValidateTaintToken` early rejection;
  - if any element is unknown ⇒ `(nil, false, nil)` when `allowUnknown`, else an error;
  - otherwise `NormalizeTaintSet` ⇒ `(sorted, true, nil)`.
- **FR-006** `internal/worker/spec`: `workerAttributes` contains `"tolerations"`; `Config` gains
  `Tolerations []string` (cloned with `slices.Clone`, JSON codec unchanged because the codec uses
  alias structs); `decodeCore` calls `EvalTolerationsValue(..., allowUnknown=true)` and sets
  `*deferred = true` when the value is not known, so `DeferredExpression` is always emitted when only
  `tolerations` is unknown.
- **FR-007** `dynamicWorkerAttributes` and `serializedWorkerAttributes` do **not** gain
  `"tolerations"`; element objects (`DecodeWorkerObjectWithOptions`) do accept it.
- **FR-008** `internal/merge/spec`: `mergeAttributes` contains `"tolerations"`; `Config` gains
  `Tolerations []string`, `TolerationsVal cty.Value`, and `TolerationsExpr string` (captured from
  `attr.ExprString()`), decoded through `EvalTolerationsValue(..., allowUnknown=true)`.
- **FR-009** `internal/planner/export.go` exports `tolerations` from `encodeWorkerConfig` and
  `tolerations` + `tolerations_expr` from `encodeMergeConfig`.
- **FR-010** `internal/applyeval`: `MaterializedMerge.Tolerations []string`;
  `decodeWorkerConfigFromPlanVal` / `decodeWorkerConfigFromDeferredObject` decode `tolerations`
  strictly (`allowUnknown=false`); `validateMaterializedWorker` normalizes and validates
  `cfg.Tolerations`; `EvalMergeBase` evaluates a non-empty `TolerationsExpr` through
  `EvalTolerationsValue(..., allowUnknown=false)` and `EvalReadyMerge` inherits it.
- **FR-011** `internal/diverge`: `selfAttributeNames` includes `"tolerations"`; `fillWorkerSelf` and
  the `mergeCfg` branch of `buildSelfValue` populate it; `exportAttributeOrder` includes it next to
  `writable_paths`; dynamic-shard rendering emits the list expression; overrides via
  `self.tolerations` (including `concat`) work in both override modes.

## 4. Out of scope / forbidden

- No changes to `internal/action/*`, `internal/trap/*`, `internal/sandbox/*`, `internal/actor/*`,
  `internal/server/*`, `web/*`, `internal/third_party/wontonsched`, `ConfigActor`, or
  `MCPEventJournalActor`.
- No `tolerations` on `sandbox`, on the outer `dynamic_worker` / `serialized_worker` blocks, or on
  `worker` element keys outside the frozen worker attribute surface.
- No `golden` capability is re-implemented: `for_each`, `depends_on`, `variable`, and `locals`
  evaluation still come from `golden` directly.

## 5. Acceptance criteria

1. `go test ./internal/spec/... ./internal/worker/spec/... ./internal/merge/spec/...
   ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1` is green.
2. `gofmt -s -l` is clean, `go vet ./...` is clean, and `go test ./... -count=1` is green.
3. `go run ./scripts/check-go-quality.go` passes.
4. No file outside the blueprint's file list is modified (`git status` shows only Slice 143 paths).
