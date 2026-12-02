# Research — Slice 051a

All findings below were verified against `github.com/lonegunmanb/golden@v0.0.0-20261125162047-059cc8cb0d1d`
(the version pinned in `go.mod`) and against the repository's own `internal/action/spec` package.
They are proven by the tests in `internal/trap/spec/schema_test.go`.

## R-1 — `Valuable` vs `SingleValueBlock` (hard pitfall)

`golden` publishes planned values in `blockToCtyValue`:

- `golden.Valuable` (`Values() map[string]cty.Value`) → the returned map is published **as the
  object**, merged with `BaseValues()` (`{"id": <block address>}`).
- `golden.SingleValueBlock` (`Value() cty.Value`) → `Config.EvalContext()` publishes
  `ctx.Variables[blockType][blockName] = value`, i.e. **addressing collapses to one label**.

A trap block has `AddressLength() == 3`, so the published address must be `trap.<type>.<name>`.
Therefore:

- every trap struct implements `Values() map[string]cty.Value` (via the embedded state);
- **no trap struct may declare `Value() cty.Value`**;
- `TrapConfig.Value() cty.Value` builds the per-type object and `Values()` returns
  `plannedValue.AsValueMap()`.

Tests `TestTrapHumanPublishesOutcomeShape`, `TestTrapTimerDecodesDurationAndPublishesCompletedAt`
and `TestTrapGitHubPRPublishesContractShape` look the value up as
`cfg.EvalContext().Variables["trap"].GetAttr(type).GetAttr(name)`; they fail immediately if a
`Value()` method is ever added.

### R-1a — golden injects `id`

`BaseValues()` always adds `id = <address>` before the block's own values. The published object
therefore carries one key (`id`) beyond the frozen contract set. Rather than override
`BaseValues()` (which would add exported API outside the frozen surface), the contract in
`contracts/trap-values.md` states the **contract keys** and the tests assert:

- `TrapConfig.Value()` has *exactly* the contract keys;
- the published eval-context object has the contract keys plus `id`, with `id == address`.

## R-2 — `BaseBlock` embedding is reflective

`RegisterBlock` does `newBlock.FieldByName("BaseBlock").Set(...)`. Each trap struct must embed
exactly `*golden.BaseBlock` as a field literally named `BaseBlock`; any other field name panics at
registration time.

## R-3 — Registry shape

`RegisterBlock(t)` groups factories by `t.BlockType()` and dispatches on `t.Type()`. All four trap
structs return `BlockType() == "trap"` and differ only in `Type()`, which is exactly how the flat
`trap "<type>" "<name>"` surface is achieved with a single HCL block family.

`RegisterBlock` also installs a ref iterator for `BlockType()` at `AddressLength()`, so downstream
blocks can reference `trap.<type>.<name>` in normal golden coverage. Trap registration is
idempotent through `sync.Once`, and only four entries are registered in the order
`human`, `timer`, `probe`, `github_pr` (frozen by `TestTrapRegistryIsOrderedAndIdempotent`).

## R-4 — Nested-block validation must run pre-expansion

`HclBlock.NestedBlocks()` returns the *pre-expansion* nested blocks, where `dynamic` still appears
as a meta nested block. The decode pipeline therefore:

1. validates nested-block **types** on the pre-expansion block, skipping
   `golden.MetaNestedBlockNames` (`precondition`, `dynamic`);
2. expands with `workerspec.HasDynamicBlocks(block)` + `block.ExpandDynamicBlocks(baseCtx)`
   (identical to `internal/action/spec/schema.go`);
3. validates the expanded `option`/`rework` blocks.

Meta attributes (`for_each`, `depends_on`) are filtered by `golden.MetaAttributeNames` and are never
re-implemented; `TestTrapAllowsMetaArgumentsAndBlocks` proves `depends_on`, `precondition` and a
`dynamic` block producing `option`/`rework` all work.

## R-5 — Child eval contexts do not inherit parent variables

An HCL child eval context does **not** inherit the parent's `Variables`. `internal/action/spec`
replaces `Variables` with only `caller`, which is why action `config {}` cannot see `action.*`.

A human `prompt` must see both `caller.*` and previously planned `action.*` outputs, so
`evalContextWithCaller(base)` walks the `Parent` chain root→leaf merging every `Variables` and
`Functions` map, then writes `caller = actionspec.CallerPlaceholder()` last (so a parent cannot
shadow the placeholder). `TestTrapHumanPromptSeesCallerAndActionOutputs` asserts a prompt using
`caller.commit_sha` **and** `action.git_push.push.commit_sha` decodes to an unknown string.

## R-6 — Ordering for cross-block references

The DAG walker adds an edge for every expression traversal whose root is a registered ref keyword
(`action`, `trap`, `source`, …); unknown roots such as `caller` are ignored. A quoted
`"${caller.name}"` template and an unquoted `caller` traversal are therefore both safe, and
`depends_on = [action.git_push.push]` (a tuple of traversals) forces `action` to plan before the
trap so `action.*` outputs are present in the trap's eval context. `caller` is never bound in the
plan eval context.

## R-7 — `internal/plan/codec.go` has no node-kind gate

`internal/plan/codec.go` treats `Kind` as an opaque string: `Marshal`/`Unmarshal` copy it verbatim
and `plan.New`-created plans round-trip any kind. There is **no** node-kind allowlist there (the
kind gate lives only in `internal/plan/model.go`'s `validNodeKinds`, used to reject unknown kinds in
`Decode`). Consequently:

- the only production change needed for the `trap` kind gate is `"trap": {}` in `validNodeKinds`;
- no dead gating is added to `codec.go`;
- round-tripping is proven by `TestPlanAcceptsTrapNodeKindAndRoundTrips`.

## R-8 — Ancestry validation is deferred to 051b

`rework.target` is validated **syntactically** here: the target must be the traversal/string
`caller` or `worker.<name>` (optionally `worker.<name>[<key>]`). Whether the referenced worker is
actually an ancestor of the trap — `workerspec.ValidateWorkerFallbackTargets`'s job — requires DAG
ancestry knowledge that the spec package does not have. It is deliberately **not** validated in
this slice and belongs to planner wiring in `051b`.

## R-9 — Tool registry lookup is deferred

`probe.tool` is validated as a required non-empty string only. Resolving it against the configured
tool registry requires planner configuration, so no `ToolRegistry` interface is introduced here
(covered by `051b`/`052`).

## R-10 — `dynamic` expansion drops nested block labels

`golden`'s `expandDynamicBlocks` iterates `for_each`, clones each `content` block, sets
`expanded.Type = dynamicBlock.Labels[0]`, evaluates the clone's attributes inside the iteration
context, and appends the clone. The clone keeps the `content` block's labels, which HCL always
leaves empty — so an expanded `option` / `rework` block arrives with **no** label and its
`${option.value}` / `${rework.value}` attribute expressions already reduced to literals.

Consequences frozen in `contracts/trap-block.md` §6:

- the labelled syntax `option "<id>"` / `rework "<name>"` stays canonical;
- an `id` / `name` argument is accepted **only** when the block has no label, so the primary surface
  does not gain a redundant alias;
- declaring both a label and the argument is rejected
  (`... must use either a id label or the id argument, not both`);
- the resolved identifier still passes `workerspec.ValidateSafeLabel` and duplicate detection;
- `TestTrapAllowsMetaArgumentsAndBlocks` and `TestTrapNestedBlockIdentifierDiagnostics` prove the
  fallback and its diagnostics.
