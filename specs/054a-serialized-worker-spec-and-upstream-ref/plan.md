# Implementation Plan — Slice 054a

**Blueprint**: `docs/stage5/054-serialized-worker-schema-and-rolling-runtime.md`
**Scope**: §1.1, §1.2, §2, §3.1 and the schema/planner/export/doc parts of §4 only.

## 1. Constitution Check

| Principle | Check | Notes |
|-----------|-------|-------|
| I — Spec-driven, no spec no code | ✅ | `spec.md`, `plan.md`, `data-model.md`, `contracts/*`, `tasks.md` written before production code. |
| II — `golden` delegation (no re-implementation) | ✅ | Schema validation filters meta attributes with `golden.MetaAttributeNames` and nested blocks with `golden.MetaNestedBlockNames`; `for_each`/`depends_on`/`precondition`/`dynamic` are never re-implemented. Decoding, DAG construction and plan traversal stay in golden. |
| III — Anti-monolith sizing | ✅ | 054 was split into 054a (declarative schema/planner/export) and 054b (rolling runtime + rerun cascades + real-Git tests) because they touch disjoint subsystems. |
| IV — Test-first (Red → Green → Refactor) | ✅ | Every RED test task precedes its GREEN implementation task in `tasks.md`. |
| V — Runtime safety invariants | ✅ | The block is read-only/declarative in this slice; no LLM parsing is involved. Plan-time validation is deterministic Go. |
| VI — Repository conventions | ✅ | `lower_snake_case`, pure `internal/worker/spec` domain code, no `os/exec`/container/Dapr coupling, `gofmt`/`go vet`/`go test ./... -count=1`/`go build ./...` gates. |

## 2. Design

### 2.1 Block & config

- `internal/worker/spec/serialized.go` adds `SerializedWorkerBlock` (root block, 2 labels,
  `CanExecutePrePlan() == false`) and `SerializedConfig`.
- `SerializedConfig.Clone()` deep-copies `Items` exactly like `DynamicConfig.Clone()`.
- Decoding mirrors `DynamicWorkerBlock.Decode`:
  1. label count + `validateSafeLabel`;
  2. schema validation (`upstream`, `workers`, golden meta attributes; golden meta nested blocks);
  3. `upstream` via `corespec.ParseUpstreamExpr`;
  4. `workers` via `EvalSerializedWorkerList`;
  5. inherited singletons via `ResolveInheritedWorkerDefaults` + `d.Config()`.
- `ExecuteDuringPlan` reuses the `dynamic_worker` per-item registry validation
  (`validateModuleToolsAndMCP`, `resolveUpstreamSourceURL`, fallback target validation) and
  publishes the read-only `Value()` object.

### 2.2 Element decoding

- `WorkerObjectOptions` gains `DefaultUpstreamExpr string` and `OwnerBlockType string`
  (`AllowOmitUpstream` retained).
- `buildWorkerObjectSource` gains a `rawExprs map[string]string` override so an omitted
  element `upstream` is rendered as the **verbatim upstream expression text**, preserving
  deferred module/local upstreams. No placeholder cty values are fabricated.
- `decodeWorkerListElements` accepts `WorkerObjectOptions`; the zero value preserves the
  047 `dynamic_worker` behaviour.
- `EvalSerializedWorkerList` reuses the two-pass artifact machinery and the serialized
  decode options; unknown/deferred lists return `nil` items plus the evaluated value and
  keep `WorkersExpr`.

### 2.3 Upstream integration

- `internal/spec/upstream_ref.go`: `serialized_worker` joins `upstreamProducingKinds`;
  `parseProducingObject` already handles `{work_branch, commit_sha}` objects.
- `internal/merge/spec`: traversal root + source element validation.
- `internal/source`: `preserve` `upstream` shorthand accepts `serialized_worker`.
- `internal/worker/spec/schema.go` and `internal/planner/module.go`: source-URL traversal
  root lists include `serialized_worker`.

### 2.4 Plan, planner, export, actor

- `internal/plan`: `validNodeKinds`, `normalizeDynamicWorkerConfig` reuse, display redaction.
- `internal/planner`: register block, singleton defaults, fallback census/traversal/expanded
  validation, export node + `encodeSerializedWorkerConfig`, source URL lookup.
- `internal/tool/spec`: `serialized_worker` reserved as a `for_each` iterator name.
- `internal/actor/config`: two-label root address + known/deferred workers ref collection.

## 3. Complexity Tracking

| Item | Why |
|------|-----|
| 054 split into 054a / 054b | 054 originally bundled a new HCL/planner schema with a whole new `RunActor` serial state machine, rerun cascades and real-Git integration tests. AGENTS.md §2 forbids multi-subsystem monolith slices, so 054a is the declarative surface (this slice) and 054b is the rolling runtime. |
| Explicit `workers` list (no `dynamic "worker"` blocks) | Reuses the slice-047 value-shaped grammar and avoids re-implementing golden's native `dynamic` expansion. |
| Raw-expression splicing for omitted element upstreams | Fabricating a cty placeholder would silently break deferred `module.*`/`local.*` upstreams at apply time. |
| No runtime behavior in 054a | Keeps the hard boundary: `internal/applyeval/**` and `internal/actor/run/**` are untouched, so a serialized plan is plannable but not runnable until 054b. |
