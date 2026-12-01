# Implementation Plan — Slice 048a

**Feature**: `specs/048a-action-spec-registry-and-decoding/`
**Blueprint authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §1.2, §2, §3.2, §4

## 1. Package / file layout

```
internal/action/spec/
  registry.go        # ordered, idempotent (sync.Once) type registry: Register/Lookup/Types
  schema.go          # ActionConfig + shared decode pipeline and schema validation helpers
  builtins.go        # ToolAction, GitPushAction, GitHubPRAction (Type/BlockType/AddressLength/
                     #   CanExecutePrePlan/Decode/ExecuteDuringPlan/Values/ActionConfig)
  schema_test.go     # Red→Green unit tests (offline, no external processes)
internal/planner/
  config.go          # RegisterBlocks() also calls actionspec.Register()
  export.go          # exportNode case + encodeActionConfig
  action_test.go     # planner-level acceptance / address / for_each / sandbox / round-trip tests
internal/plan/
  model.go           # validNodeKinds += "action"
  display.go         # stripInternalExprFields case "action" (drop config_expr)
  plan_test.go       # action kind accepted, unknown kind still rejected
```

## 2. Registry approach

`registry.go` holds an **ordered** slice of `Entry{Type string, New func() Block}` plus a
`sync.Once` that installs the built-ins exactly once:

```go
func Register()          // idempotent bootstrap of built-ins, then golden.RegisterBlock each
func Lookup(t string) (Entry, bool)
func Types() []string    // registration order, stable for diagnostics
```

`Register()` is the only golden-aware function: it iterates `Types()` order and calls
`golden.RegisterBlock(e.New())`. This keeps `internal/action/spec` free of any planner
dependency while giving `internal/planner` a single call site.

Re-registration is idempotent because `sync.Once` guards the built-in bootstrap and
`golden.RegisterBlock` is itself keyed by `(BlockType(), Type())`.

## 3. Decode pipeline (golden-isomorphic)

Per blueprint §1.2 the concrete block must embed `*golden.BaseBlock` **directly as a field
named `BaseBlock`** — golden's factory does `reflect.FieldByName("BaseBlock")` and panics on
nested embedding.

```go
type ToolAction struct {
    *golden.BaseBlock
    planned      ActionConfig
    plannedValue cty.Value
    plannedSet   bool
}
func (a *ToolAction) Type() string            { return TypeTool }   // "tool"
func (a *ToolAction) BlockType() string       { return BlockName }  // "action"
func (a *ToolAction) AddressLength() int      { return 3 }
func (a *ToolAction) CanExecutePrePlan() bool { return false }
func (a *ToolAction) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error
func (a *ToolAction) ExecuteDuringPlan() error
func (a *ToolAction) Values() map[string]cty.Value   // golden.Valuable, not SingleValueBlock
func (a *ToolAction) ActionConfig() ActionConfig     // defensive Clone() for planner export
```

`Decode` returns an ordinary `error`; golden wraps it as
`action.<type>.<name> Decode error: ...`. `ExecuteDuringPlan` builds the published object via
`newActionValue(address, name, type, extra)` and flips `plannedSet`, so `Values()` returns
`nil` (golden publishes nothing) before planning and `plannedValue.AsValueMap()` afterwards.

`internal/action/spec` also declares `PlannedBlock` (`Address() string`, `ActionConfig()
ActionConfig`), the interface the planner uses to enumerate planned action blocks.

Decode steps, in order, shared by all three types (`schema.go`):

1. **Schema validation** — outer attributes must be in the frozen allowlist
   (`timeout`, `env_refs`, plus per-type `tool`/`sandbox`) or in
   `golden.MetaAttributeNames`; nested blocks must be `retry`, `config`,
   `precondition`/`dynamic` (`golden.MetaNestedBlockNames`). `enabled` therefore falls out as
   `unsupported argument "enabled" in action block` with no special case.
2. **Cardinality** — at most one `retry`, at most one `config`; labels rejected on both.
3. **Type gate** — `tool`/`sandbox` are only accepted by `TypeTool`.
4. **Shared values** — `timeout` (positive duration, raw preserved), `env_refs`
   (regex-validated keys and values).
5. **Per-type** — `tool` id (string, may stay unknown) and the `sandbox` **block reference**
   (`sandbox = sandbox.<name>`), validated with
   `workerspec.ValidateBlockReference(sandbox, "sandbox", "action sandbox")` so a non-object,
   a non-sandbox kind or a missing `address`/`kind` pair is rejected; the raw reference object
   is kept in `ActionConfig.Sandbox` for export. `git_push` / `github_pr` leave the `config {}`
   body to the placeholder evaluation step.
6. **`config {}` evaluation** — child `hcl.EvalContext` derived from `ctx` via
   `ctx.NewChild()`, variables `{"caller": <unknown placeholder>}`; every attribute of the
   block body is evaluated (forcing static type-checking) and the rendered raw source is
   persisted as `config_expr`.

### 3.1 `caller` placeholder

```go
callerType := cty.Object(map[string]cty.Type{
    "kind":        cty.String,
    "name":        cty.String,
    "url":         cty.String,
    "work_branch": cty.String,
    "commit_sha":  cty.String,
    "result":      cty.DynamicPseudoType,
    "artifact":    cty.Map(cty.DynamicPseudoType),
})
caller := cty.UnknownVal(callerType)
```

The whole object is unknown, so `caller.result` / `caller.artifact.summary` are unknown but
type-check, while `caller.nope` fails with HCL's `Unsupported attribute` diagnostic — exactly
what `TestActionConfigCallerPlaceholderIsUnknown` asserts.

### 3.2 `config_expr`

`config {}` is a `*golden.HclBlock`; the raw body source is rendered from the underlying
`*hclsyntax.Block` body rather than re-serialising the evaluated values, so that 049 can
re-evaluate against a concrete `caller`. Attributes render through
`HclAttribute.ExprString()`; nested attributes/blocks inside `config {}` keep their original
tokens.

## 4. `Values()` and `.sofaplan`

`Values()` returns the address attributes plus the per-type run-time attributes described in
`spec.md` §5 / `contracts/action-values.md`; golden keys the map by `Type()` then `Name()` and
merges `BaseValues()` (`id`), so `action.<type>.<name>` (and `action.<type>.<name>[<key>]` under
`for_each`) resolves at plan time. Run-time-only attributes are `cty.UnknownVal(<type>)` or
`cty.DynamicVal`, so downstream references type-check but stay unknown.

`internal/plan/codec.go` is fully generic over `cty.Value`, so `.sofaplan` round-trip needs
only:
- `validNodeKinds["action"] = true` in `internal/plan/model.go`
- `exportNode` producing `Kind: "action"` with `encodeActionConfig(...)` (type, timeout,
  env_refs, tool id, sandbox reference object, retry, `config_expr`, preconditions, `each`)
- `stripInternalExprFields` dropping `config_expr` from the display view

`encodeActionConfig` emits every planned field, including `config_expr` and the `sandbox`
reference object, so `decode(encode(x)) == x` deep-equals
(`TestPlanActionRoundTripLossless`, `TestPlanActionToolSandboxReferenceRoundTrip`).

## 5. Golden-isomorphism notes

| Concern | Owner | Never re-implemented here |
|---------|-------|---------------------------|
| Block registration / factory | `golden.RegisterBlock` | ✔ |
| Label count validation (`Missing action block name`) | `golden.validateBlockLabels` | ✔ |
| Unregistered type (`unregistered action: <type>`) | `golden.wrapBlock` | ✔ |
| Address rendering incl. `[key]` | `golden.blockAddress` | ✔ |
| `for_each` / `depends_on` / `precondition` / `dynamic` | `golden.Meta*Names`, `golden.dagPlan` | ✔ |
| Struct validation, `PreConditionCheck`, `ExecuteDuringPlan` sequencing | `golden.dagPlan` | ✔ |
| EvalContext assembly | `golden.BaseConfig.EvalContext` (`Type()` keyed) | ✔ |

## 6. Non-goals (explicit)

Sandbox `0/1/>=2` auto-defaulting and tool IO static validation (048b); three-segment
addressing in `internal/applyeval` (048c); actor ref extraction / `sofa server` preflight
(048d); `after` on `worker`/`merge` (048e/048f); runtime execution (049);
`docs/hcl-contract.md` (048g).

## 7. Test strategy

Tier 1 only in this slice — all tests are pure, offline, deterministic:

- `internal/action/spec/schema_test.go` — block-level decode/Value contracts, driven through
  `golden` with a minimal in-test config (no planner, no filesystem).
- `internal/planner/action_test.go` — end-to-end plan acceptance, address/kind assertions,
  `for_each` index addressing and `.sofaplan` round-trip using the existing
  `newTestPlanner` / `writePlannerFile` helpers.
- `internal/plan/plan_test.go` — kind allowlist regression.

No Tier 2 integration tests are added: this slice touches no adapter boundary (no git, no
container runtime, no Dapr).

## 8. Verification gates

```
gofmt -l .
go vet ./...
go test ./... -count=1
go test ./internal/action/spec/... ./internal/planner/... ./internal/plan/... -count=1 -run Action -v
```
