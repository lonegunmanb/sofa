# Contract — `after`-chain evaluation (Slice 050a)

**Package**: `internal/applyeval`
**Status**: FROZEN by this slice (pure core only)

## 1. Signatures

```go
const AfterKindAction = "action"

type AfterStepSpec struct {
	Index   int
	Kind    string
	Address string
}

type AfterHost struct {
	Node      plan.NodeSpec
	Instance  string
	AfterExpr string
}

type CallerState struct {
	Kind       string
	Name       string
	URL        string
	WorkBranch string
	CommitSHA  string
	Result     *string
	Artifacts  map[string]ArtifactRuntimeState
}

type AfterStepOutput struct {
	Step   AfterStepSpec
	Output cty.Value
}

func EvalAfterChain(ctx *hcl.EvalContext, host AfterHost) ([]AfterStepSpec, error)

func CallerValue(c CallerState) cty.Value

func WorkerCaller(node plan.NodeSpec, res WorkerRuntimeResult) CallerState
func DynamicWorkerCaller(node plan.NodeSpec, instance string, res WorkerRuntimeResult) CallerState
func MergeCaller(node plan.NodeSpec, res MergeRuntimeResult) CallerState

func EvalAfterStepConfig(
	ctx *hcl.EvalContext,
	planned *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) (cty.Value, error)
```

## 2. Pre-conditions

- `EvalAfterChain`: `ctx != nil`; `host.Node.Kind ∈ {worker, dynamic_worker, merge}`;
  `dynamic_worker` requires a non-blank `Instance` whose element exists.
- `EvalAfterStepConfig`: `ctx != nil`; `planned != nil`; `step.Kind == "action"`;
  `step.Address` names an `action` plan node.
- Predecessors precede the step: `0 <= Step.Index < step.Index`; addresses parse as
  `action.<type>.<name>([key])`.

## 3. Post-conditions & invariants

1. Chain order is the declared slice order; `Index`/`Kind`/`Address` are preserved
   verbatim (no sort/dedup), so a future `trap` kind reuses the evaluator unchanged.
2. Absent/null/empty `after` → empty result, no error.
3. The parent `ctx.Variables` is never mutated; `EvalAfterStepConfig` builds a child
   context overriding only `caller` and `action`, so `var`/`local`/`source`/`each` and
   functions resolve through the parent.
4. Only predecessors with index `< step.Index` are visible to the step; forward or
   negative indices are rejected.
5. Two hosts evaluating their own chains can never observe each other's outputs (fresh
   maps per call; explicit test).
6. The evaluated step config is a wholly-known object; the `caller` object always has the
   seven attributes in `data-model.md`.
7. `AfterExpr`, when non-blank, is parsed/evaluated and wins over the stored value; its
   trade-off is documented in `spec.md` §5 and `plan.md` §5.
8. Element `kind`/`address` may be read from an object or from the `map(string)` shape
   HCL produces when a conditional mixes action object types.
9. No `golden` capability is re-used incorrectly or re-implemented; plan-time ordering
   (R1/R2) remains owned by `internal/planner`.

## 4. Verbatim diagnostics

| Situation | Message |
|---|---|
| nil ctx | `applyeval: eval context is nil` |
| nil plan (step config) | `applyeval: plan is nil` |
| unsupported host kind | `applyeval: node %q kind %q cannot host an after chain` |
| dynamic_worker without instance | `applyeval: dynamic_worker %q requires a workers instance name` |
| unknown workers element | `applyeval: dynamic_worker %q has no workers element %q` |
| unknown `after` value | `%s after must be wholly known during apply before the chain can run` |
| non-list `after` | `%s after must be a list or tuple of action block references, got %s` |
| element not an object | `%s after element %d must be an action block reference, got %s` |
| element kind != action | `%s after element %d must reference an action block, got kind %q` |
| bad address | `%s after element %d has invalid action address %q` |
| unknown plan node | `applyeval: after step %q is not present in the plan` |
| node not action | `applyeval: after step %q is not an action block` |
| unsupported step kind | `applyeval: after step %q kind %q is not supported` |
| forward/gap predecessor | `applyeval: after step %q received out-of-order predecessor at index %d` |
| unparsable predecessor address | `%s after element %d has invalid action address %q` (scope `after step %q`) |
| non-object config | `applyeval: after step %q config did not evaluate to an object, got %s` |
| unknown config | `applyeval: after step %q config is not wholly known; only caller and earlier after steps of this host are readable` |
| config parse/eval diags | `applyeval: parse config for after step %q: %w` / `applyeval: evaluate config for after step %q: %w` |
| after expression parse/eval diags | `applyeval: parse after expression for %s: %w` / `applyeval: evaluate after expression for %s: %w` |
