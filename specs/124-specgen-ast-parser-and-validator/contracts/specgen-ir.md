# Contract: `ActorSpecIR` (frozen for slices `125` / `126`)

**Package**: `github.com/lonegunmanb/sofa/internal/specgen`
**Consumers**: `cmd/sofa-spec-gen` (this slice), the Go backend (`125`), the TLA+ backend (`126`).

## Load entry points

```go
// ParseFile loads, lowers and does NOT validate.
func ParseFile(specPath string) (*ActorSpecIR, error)

// Check loads, lowers and enforces [SPEC001]-[SPEC007].
// A non-nil error means the spec could not be loaded/parsed at all;
// rule violations are returned as []Issue with a nil error.
func Check(specPath string) (*ActorSpecIR, []Issue, error)
```

Both accept either a spec file path or a spec directory, relative to the process working directory
or absolute. The package is loaded with:

```go
packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
    packages.NeedImports | packages.NeedTypes | packages.NeedTypesSizes |
    packages.NeedSyntax | packages.NeedTypesInfo
```

with `Config.Dir` set to the directory of the resolved spec path. A non-empty `pkg.Errors` aborts
with the first formatted Go compile error.

## Guarantee 1 — types never leak

`ActorSpecIR` (and every nested struct) is composed only of strings, ints, bools and other IR
structs. There is exactly one unexported field, `parsed *parsedSpec`, used only by `Validate` inside
the package. A backend therefore never needs `go/types`, `go/ast` or `go/packages`.

## Guarantee 2 — expression round-trip

```go
// GoString renders an ExprIR back to canonical Go source text.
func (e ExprIR) GoString() string
```

`ExprIR` is a tree: `Kind` (one of `ident`, `literal`, `selector`, `call`, `binary`, `unary`,
`paren`, `index`, `slice`, `star`, `composite_lit`, `other`), `Op`, `Name`, `Value`, `X`, `Y`,
`Low`, `High`, `Args`, `Line`, `Col`.

## Guarantee 3 — flat indexes are complete and source-ordered

Every `ActionIR` carries both the nested `Stages []StageIR` tree **and** the flat indexes
`Requires`, `BranchRequires`, `Assignments`, `Ranges`, `Switches`, `DomainCalls`, `EffectsCalls`,
`ContainerOps`, `Emits`, `WakeSelfs`, `Reminders`, `Returns`. The flat call indexes are rebuilt by a
single source-ordered `ast.Inspect`, so calls nested inside `if` conditions and `Eval(...)` arguments
are present exactly once. Backends must not re-derive them from `Stages`.

## Guarantee 4 — method identity comes from the directive

`ActionIR.Method` is the `method=` value of `//sofa:rpc`, verbatim. The frontend never derives a
method name from the Go function name, so `OnWorkerDead → method=OnWorkerDead` and
`OnEnqueueCandidate → method=EnqueueCandidate` are both expressible. An `On*`/`Query_*` function
without `//sofa:rpc` is a parse error.

## Guarantee 5 — container ops are named, not inferred

`CallIR.Method` keeps the raw `actorspec` primitive spelling (`"SeqAppend"`, `"MapSet"`, …), while
`StageIR.ContainerOp` uses the lowered constants `OpSetAdd`, `OpSetDel`, `OpMapSet`, `OpSeqAppend`,
`OpSeqPrepend`, `OpSeqRemove` together with `StageIR.Field`. A backend must switch on
`StageIR.ContainerOp`, never on the raw method name.

## Guarantee 6 — outcome switches are typed

`SwitchIR.OutcomeType` is the `TOut` name of the `actorspec.Eval[TOut](...)` call that produced the
switch tag, resolved through a preceding single-value assignment. `[SPEC003]` guarantees the case set
is exactly the enum constant set and that no `default:` exists, so the Go backend can emit an
exhaustive switch and the TLA+ backend one disjunct per case.

## Guarantee 7 — bounded ranges are single-level

`RangeStmtIR.Kind` is `"map"` or `"seq"`, `Container` is the control-state field name, and `Body`
never contains another `RangeStmtIR` (guaranteed by `[SPEC001]`). `[SPEC001]` also guarantees the
body contains no `Effects` call, so a loop can always be generated inside the turn lock.

## Compatibility rule

Field names, JSON tags, helper method signatures and the `Issue.String()` format are frozen. Adding
a new field is allowed (backends ignore unknown fields); renaming, retyping or removing one requires
an explicit slice amendment.
