# Implementation Plan — Slice 048f

**Spec**: `specs/048f-after-predecessor-validation-and-hcl-contract/spec.md`
**Contract**: `specs/048f-after-predecessor-validation-and-hcl-contract/contracts/after-ordering.md`
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3 item 3, §4
**Testing**: Tier 1 only (pure planner unit tests). No integration tags, containers or network.

## 1. Investigation (read before designing)

- `internal/planner/config.go`: `SofaConfig.Init` runs
  `applyModuleDefaults` → module duplicate/for_each scan → `validateWorkerFallbacks` →
  `scanVariableDeclarations` → `golden.InitConfig`. `applyModuleDefaults` returns
  `preparedBlocks`, cloned only where defaults are injected; `golden.CloneHclSyntaxBlock`
  preserves the raw `hclsyntax` bodies, so reading `block.Attributes()[name].Expr` at this point
  sees the exact source expressions. `internal/planner/module.go` plans child modules through the
  same `childConfig.Init(preparedBlocks)`, so a single hook covers root and child modules.
- `internal/planner/export.go`: `encodeWorkerConfig` / `encodeMergeConfig` persist decoded values
  only; the raw `prompt` / `config` / `target_branch` expressions are not carried into the
  exported plan. Validation therefore MUST run at `Init` time on raw `*golden.HclBlock`s.
- `internal/planner/worker_fallback.go`: already the established home of static,
  `hclsyntax`-level planner validation. Reusable private helpers: `rawBlockAddress`,
  `staticObjectKey`, `walkPositiveBlockTraversals` (traversal walker). `worker_fallback.go` stays
  untouched; the new validator lives in its own file.
- `internal/worker/spec/schema.go`: `AfterActionKind = "action"`, `OptionalAfterList`,
  `validateAfterElement`. 048f must not change these; it only reads the raw before decode.
- `internal/merge/spec/schema.go`: `Config.After`, delegating to the worker helper. No change.
- golden `HclBlock` embeds `*hclsyntax.Block`, so `block.Labels`, `block.Body.Attributes` and
  `block.Attributes()` (map of `*HclAttribute` with `Expr`) give direct access to the raw AST.
  `HclBlock.NestedBlocks()` returns the raw nested blocks. No golden DAG API is needed or
  re-implemented.
- `hcl.AbsTraversalForExpr` gives the static traversal of a block-reference expression without
  evaluating it. `hcl.ExprMap` gives static object pairs; `hcl.ExprList` only unwraps parentheses,
  so the AST is switched explicitly for tuples/conditionals/`for` expressions.

## 2. Hook point

`internal/planner/config.go`, `SofaConfig.Init`:

```go
if err := validateWorkerFallbacks(preparedBlocks); err != nil {
    return err
}
if err := validateActionAfterChains(preparedBlocks); err != nil {
    return err
}
if err := c.scanVariableDeclarations(preparedBlocks); err != nil {
    return err
}
```

Properties:

- Runs once per module (root and every child module, through the shared `Init`).
- Runs **after** module defaults are applied, so `sandbox`/`depends_on` injections are already
  present but `after` and all user expressions are untouched.
- Runs **before** `scanVariableDeclarations` / `golden.InitConfig`, i.e. before any block decode
  or plan evaluation, so raw source expressions are still visible and diagnostics are stable.
- Deterministic: blocks are visited in slice order, attribute names are sorted before scanning,
  chain elements are visited in ascending index order.

## 3. Change set

### 3.1 New file `internal/planner/action_after.go`

| Function | Responsibility |
|----------|----------------|
| `validateActionAfterChains(blocks []*golden.HclBlock) error` | Build the action index, collect every static `after` chain (worker / merge / dynamic_worker element), run R1, then run R2 over every non-`action` block. |
| `actionBlocksByAddress(blocks) map[string]*golden.HclBlock` | Key `action.<Labels[0]>.<Labels[1]>` for `block.Type == "action" && len(Labels) == 2`. Single-label blocks use `["", name]`, so `Labels[0]` is never assumed non-empty. |
| `staticAfterChains(block) []afterActionChain` | Dispatch per block type: `worker` / `merge` read the `after` attribute, `dynamic_worker` unwraps `workers` (same shape rules) and locates each element's `after` key with `staticObjectKey`; each chain carries its `scope` (including `workers element <i>`). |
| `staticTupleBranches(expr) [][]hcl.Expression` | AST switch over `*hclsyntax.TupleConsExpr`, `*hclsyntax.ParenthesesExpr` (recurse) and `*hclsyntax.ConditionalExpr` (one element slice per branch, so element indexes stay per-branch). Any other shape (`*hclsyntax.ForExpr`, function call, variable/local/module reference, template) returns `nil` → skipped silently. |
| `actionReferenceAddress(expr) string` | `hcl.AbsTraversalForExpr` + `actionAddressFromTraversal`; returns `action.<type>.<name>` (any `for_each` index ignored) or `""` when the element is not an action block reference. |
| `actionOutputReadAddress(tr) (string, bool)` | Detect `action.<type>.<name>.<attr>` and `action.<type>.<name>[<key>].<attr>`; a bare 3-segment reference is never an output read. Used by R1 and R2. |
| `validateAfterChainOrdering(chain afterActionChain, index map[string]*golden.HclBlock) error` | R1 algorithm from the contract, iterating chain positions ascending and each action block's reads in deterministic (sorted-attribute) order. |
| `actionBlockOutputReads(block) []string` | Sorted recursive scan of an action block's outer attributes and nested blocks for `action.<x>.<y>.<attr>` reads, de-duplicated in insertion order. |
| `rejectActionOutputReadsOutsideAfter(block *golden.HclBlock) error` | R2 recursive walk of a non-`action` block: sorted attributes, skipping `after`, and sorted nested blocks, building a dotted path. `dynamic_worker` handles element members via the specialized walker so the path is `workers element <i> <member>`. |

Reused existing helper: `staticObjectKey` (object key extraction), plus the standard
`sort.Strings` / `hcl.AbsTraversalForExpr` / `hcl.ExprMap` / `hcl.Expression.Variables` utilities.
`worker_fallback.go` is not modified.

### 3.2 `internal/planner/config.go`

Single insertion of the hook described in §2. No other change.

### 3.3 `docs/hcl-contract.md`

Append `#### 6) action "<type>" "<name>"` and `#### 7) worker / dynamic_worker / merge 的
after = [...] 契约` after `#### 5) merge`, plus one-line cross references at the end of sections
3, 4 and 5. No renumbering, no edits to `## 3. 完整示例`.

### 3.4 Untouched

`internal/worker/spec`, `internal/merge/spec`, `internal/plan`, `internal/applyeval`,
`internal/actor`, `internal/action/spec`, `internal/planner/worker_fallback.go`,
`internal/planner/defaults.go`, `internal/planner/export.go`.

## 4. Data flow

```
raw *golden.HclBlock (root or child module, after applyModuleDefaults)
  │
  ├─ block.Type == "action" && len(Labels) == 2
  │      -> actionIndex["action.<type>.<name>"] = block
  │
  ├─ block.Type == "worker" | "merge"
  │      -> staticAfterChains(block) -> []afterActionChain (one per conditional branch)
  │
  └─ block.Type == "dynamic_worker"
         -> static tuple elements -> hcl.ExprMap -> key "after"
         -> []afterActionChain per element index (one per conditional branch)
  │
  ├─ R1 validateAfterChainOrdering(chain, actionIndex)
  │      element i -> actionReferenceAddress -> actionIndex lookup
  │              -> sorted recursive scan for reads
  │              -> earlier position / forward / self / missing diagnostics
  │
  └─ R2 rejectActionOutputReadsOutsideAfter(block) for every non-action block
         sorted attributes (skip "after") + nested blocks recursively
         dynamic_worker element members (skip "after" key)
         -> traversal `action.<t>.<n>.<attr>` or `action.<t>.<n>[i].<attr>`
         -> "<scope> <path> reads <action> output outside after; ..."
```

## 5. Constitution check

- **Spec-first**: this directory is authored before any production code (spec, plan, data-model,
  contract, tasks).
- **TDD**: every rule has a failing planner test recorded before implementation (see `tasks.md`).
- **No golden re-implementation**: only raw `hclsyntax` expressions are inspected; DAG/edge
  construction, `for_each`, `depends_on`, `precondition` and `dynamic` stay untouched. No custom
  meta-attribute filtering is added.
- **No decode/export change**: validation is purely additive at `Init` time; 048a/048b/048e
  decoding and 048e export stay byte-identical.
- **Pure Tier 1**: no containers, Git remotes, network or Dapr.

## 6. TDD ordering

1. Red: add tests 1–16 to `internal/planner/action_test.go`; run
   `go test ./internal/planner/ -run 'After|ActionOutput' -count=1` and capture the failures.
2. Green: add `internal/planner/action_after.go` and the `config.go` hook.
3. Refactor: only if duplication appears; keep the suffix/diagnostic helpers single-source.
4. Docs: append the two `docs/hcl-contract.md` sections and the three cross references.
5. Gates: `gofmt -l .`, `go vet ./...`, targeted planner tests, full planner suite, `go test ./...`.
