# Research: `internal/planner.ScanVariableSchemas`

## R-1 Loader reuse (`internal/config/loader.go`)

`config.LoadDirectoryContext(ctx, dir) (Loaded, hcl.Diagnostics, error)` reads every direct
`*.sofa.hcl` file, sorts entries by filename, parses each file with `hclsyntax` + `hclwrite`, rejects
top-level attributes, and returns `Loaded.Blocks []*golden.HclBlock` in stable file order. It also
rejects directories containing no `*.sofa.hcl` file (returns an `error`, not diagnostics).

**Decision**: call it directly; propagate `err` unchanged and return `diags` when
`diags.HasErrors()`. No custom file walker.

## R-2 Variable block shape

`golden.AsHclBlocks` produces `*golden.HclBlock`, which embeds `*hclsyntax.Block`. A declaration
`variable "repo_url" {}` therefore has `Type == "variable"` and `len(Labels) == 2`, with the variable
name at `Labels[1]` (label 0 is the literal block type). This matches
`internal/planner/config.go:185-224` and `internal/planner/module.go:286-303`.

**Decision**: select `block.Type == "variable" && len(block.Labels) == 2`; ignore anything else.

## R-3 Unknown attribute detection without touching nested blocks

`golden.HclBlock.Attributes()` returns only the block body's attribute map, while
`NestedBlocks()` returns nested blocks. `examples/copilot-agy-self-host/variables.sofa.hcl` contains
`validation` nested blocks, so nested blocks must be ignored rather than rejected.

**Decision**: iterate `block.Attributes()` against the allowed set; never inspect `NestedBlocks()`.

## R-4 Type parsing with optional defaults

`typeexpr.TypeConstraintWithDefaults(expr)` returns `(cty.Type, *typeexpr.Defaults, hcl.Diagnostics)`.
`internal/spec.ValidateType` (`internal/spec/cty.go:29`) already rejects `cty.NilType`, dynamic types
(including nested dynamic), and capsule types, and recurses into list/set/map/tuple/object element
types.

**Decision**: exactly this order; wrap errors with the variable name.

## R-5 Preserving authored type text

`golden.HclAttribute.ExprString()` returns trimmed `hclwrite` token bytes for the expression. The
planner already wraps this in `savedExpressionSource(*golden.HclAttribute)`
(`internal/planner/export.go:1357`) which appends `"\n"` for heredocs.

**Decision**: `TypeExpr = savedExpressionSource(typeAttr)`; when the trimmed result is empty, fall
back to `varType.FriendlyName()`.

## R-6 Default conversion and `optional` defaults

The real example declares `writable_paths = list(string)` with a tuple literal default; `convert.Convert`
normalizes it to the declared type. For object types with `optional(...)`, `Defaults.Apply` fills in
optional attributes before conversion, so `default = { tag = "v1" }` on
`object({ count = optional(number, 2), tag = string })` becomes `{"count":2,"tag":"v1"}`.

**Decision**: `UnmarkDeep` → null/nullable guard → `defaults.Apply` when non-null → `convert.Convert`
→ `ctyjson.Marshal` guarded by `!sensitive && !IsNull()`.

## R-7 Existing adjacent implementation

`internal/variableschema` already extracts root variable metadata for the CLI, but it sorts
alphabetically, exposes a different JSON shape, lacks `kind` / `type_expr`, and returns a `null`
default sentinel for redacted values. It is therefore not reusable for the UI contract and is left
untouched (slice scope forbids modifying it).

## R-8 Declaration order

`LoadDirectoryContext` returns blocks in filename-sorted, in-file declaration order. Sorting is
never applied, so grouping comments in `variables.sofa.hcl` surface in the same order in the UI.

**Decision**: return the appended slice untouched.
