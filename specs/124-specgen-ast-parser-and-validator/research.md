# Research: Slice 124 — `internal/specgen` frontend

## R1 — Why `go/packages` and not `go/parser` alone?

`[SPEC002]`, `[SPEC005]` and `[SPEC006]` all need *type* facts, not just syntax:

- `[SPEC002]` needs to know a call is a `Domain` or `Effects` method;
- `[SPEC005]` needs to know a field is a control-state field, obtainable only by type;
- `[SPEC006]` needs to read a directive attached to an `Effects` interface method.

`go/ast` alone would force name-matching heuristics, which the design forbids (the blueprint
requires `types.Implements(paramType, domainMarker)` / `types.Implements(paramType, effectsMarker)`
and explicitly bans guessing from parameter names). `go/packages` gives syntax + types + type info
in one load.

The `Mode` is frozen by the blueprint (`NeedName | NeedFiles | NeedCompiledGoFiles | NeedImports |
NeedTypes | NeedTypesSizes | NeedSyntax | NeedTypesInfo`): `NeedCompiledGoFiles` keeps the load
cheap, and `NeedTypesInfo` is what supplies `types.Uses` / `types.Instances` for the `Eval[TOut]`
resolution.

## R2 — Why does `Dir` have to be the spec's own directory?

`packages.Load` resolves file-path patterns relative to the process working directory, so a test
that loads `testdata/valid/spec.go` from `internal/specgen` would not find the module. Setting
`Config.Dir` to `filepath.Dir(absoluteSpecPath)` and loading `"file="+absoluteSpecPath` makes
`go/packages` behave identically for the CLI (absolute `--spec`) and for tests (relative `testdata`
paths). `sameFilePath` normalises the returned `GoFiles`/`CompiledGoFiles` entries so the comparison
survives symlinked temp dirs.

## R3 — Why directives are scanned per comment, not per comment group

`ast.CommentGroup.List` preserves individual `//` comments, but a `directive(group, name)` helper
that looks at `group.Text()` collapses a stacked block:

```go
//sofa:rpc method=EnqueueCandidate req=*Req resp=*Resp
//sofa:rpc method=OnWorkerDead req=*Req2 resp=*Resp2
```

into a single blob, and only the first directive survived — the second action silently disappeared
from the IR. `parsedSpec.comments()` now returns one synthetic single-line `CommentGroup` per
comment, so `actorDirective` / `collectFileDirectives` see every directive while still requiring the
directive to be the leading text of its own line.

## R4 — Why `paramRole` unwraps pointers

`internal/actorspec` declares its context methods on `*Ctx`:

```go
func (s *Ctx) Require(reason string, ok bool)
func (s *Ctx) BranchRequire(reason string, ok bool)
```

so a spec action's context parameter is `*actorspec.Ctx`, not `actorspec.Ctx`. The first
implementation compared the `*types.Named` directly and classified that parameter as `request`,
which made `[SPEC002]`, `[SPEC004]` and `[SPEC005]` silently no-ops (`[SPEC004]` reported instead
that `s.SingleFlight()` was missing everywhere). `paramRole` now unwraps `*types.Pointer` first. The
same fix keeps `*Ctrl` recognisable.

## R5 — Why `[SPEC003]` needs tag resolution through a local assignment

Specs do not switch on the `Eval` call directly; they name the outcome:

```go
outcome := actorspec.Eval[Phase](actorspec.SeqHead(ctrl.Queue))
switch outcome {
case PhaseA, PhaseB:
    ...
}
```

The switch tag is therefore an `*ast.Ident`, not an `*ast.CallExpr`, so a resolver that only
accepted the call form returned nothing and non-exhaustive switches passed.
`parsedSpec.outcomeFor` binds the tag to its `*types.Var` object and walks back to the nearest
preceding single-value assignment (including the switch's own `Init`), so a binding that only
appears *after* the switch can never satisfy the rule and a shadowing local cannot hijack it.
`evalOutcome` then requires the callee to resolve to `internal/actorspec.Eval` through `types.Uses`
and reads the *instantiated* result type from `types.Info.Types[call]`, which makes inferred
`actorspec.Eval(...)` calls and qualified `actorspec.Eval[Phase](...)` calls behave identically and
keeps a look-alike function from another package out of the enumerability requirement. Case values
are compared by `*types.Const` object identity against the package-scope constants of that outcome
type, so a same-named foreign constant cannot stand in for an enum case. `parseSwitch` fills
`SwitchIR.OutcomeType` from the same resolution.

## R6 — Enum extraction is declaration-order independent

The exhaustive set is the set of `*types.Const` values of the named outcome type in the spec
package scope. `sortedKeys` makes the "missing case(s)" list deterministic, which the frozen message
assertion requires.

## R7 — Why the flat call indexes are rebuilt by a full AST walk

`ActionIR.EffectsCalls` / `DomainCalls` were first appended only where a call appeared as a
*statement*. Real specs call `Effects` inside `if` conditions and nest `Domain` helpers inside
`Eval(...)` arguments, so `[SPEC004]`'s "second Effects" and "state work after the cut point" checks
under-reported. `collectCallIndex` runs one `ast.Inspect` over the whole function in source order and
rebuilds both slices; `parseCallStmt` no longer appends, so no call is recorded twice.

## R8 — `[SPEC004]` intent, precisely

The rule is not "every `Effects` call needs `s.SingleFlight()`". It is:

> a *cut point* is the span of an `Effects` call. If executable state work happens **after** the
> last character of a cut point, the action must have declared `s.SingleFlight()` as its literal
> first statement.

So `effects.Persist(ctx); return resp` is legal (the tail call is the documented escape hatch),
while `effects.Persist(ctx); ctrl.Phase = X` is not. The "second Effects call" and "reminder
scheduling after the cut" cases fall out of the same predicate.

## R9 — `[SPEC005]` taint propagation

`taintedCtrlSnapshot` is seeded by any `*ast.AssignStmt` whose RHS is a `ctrl.<Field>` selector and
whose LHS is a plain ident, unless the RHS is wrapped in `actorspec.PinID(...)`. Taint then
propagates: `n := tainted` taints `n`. References are checked only after the cut point. Range keys
and values are deliberately **not** treated as `AssignStmt` LHS idents, so a bounded
`for k, v := range ctrl.Leases` body that reads `k` does not false-positive — those values are
re-read from `ctrl` on every generation anyway.

## R10 — `[SPEC007]` and the four `Max*` prefixes

`//tla:bound MaxQueue = 4` must never become a production threshold. The check therefore rejects
three things in any `s.Require` / `s.BranchRequire` / `if` expression: (a) an ident matching a
declared bound name, (b) an ident matching `MaxEpoch` / `MaxNonce` / `MaxDrainEpoch` / `MaxQueue`
exactly, and (c) an ident with one of those four prefixes (`MaxQueueSize`, `MaxEpochForDrain`), so a
Go `const MaxQueueSize = 4` copy of the model bound fails closed too.

## R11 — The `127` `Require`-ordering tension

`docs/stage9/127-merge-actor-spec-and-migration.md` sketches an action that performs lock-free
`Effects` cleanup and then calls `s.Require(...)`. That ordering makes `Require` a post-condition,
not a guard, and would let side effects run on a rejected input. Slice `124`'s rule text is
unambiguous (the guard must be top-level and earlier than every state mutation, `Domain` call and
`Effects` call), so `[SPEC002]` is implemented strictly and the `127` prose is recorded as the
deviation to fix when `127` lands.

## R12 — `golang.org/x/tools` as a direct dependency

`go/packages` was already in the module graph transitively (`// indirect`). Using it directly in
`internal/specgen` requires `require golang.org/x/tools v0.51.0` in the direct block. `go mod tidy`
cannot run in this environment (the module cache download directory is read-only for unrelated
transitive zips), so the `require` line was promoted by hand — exactly the diff `go mod tidy` would
produce for this single promotion.

## R13 — Why `On` is never stripped

The blueprint is explicit: `OnWorkerDead` binds `method=OnWorkerDead` while `OnEnqueueCandidate`
binds `method=EnqueueCandidate`. A mechanical `strings.TrimPrefix(name, "On")` cannot express both,
so the method name is *always* read from `//sofa:rpc`, and an `On*`/`Query_*` function without the
directive is a hard parser error rather than a guess.
