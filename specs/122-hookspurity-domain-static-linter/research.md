# Research: Slice 122 — `hookspurity`

All findings below come from source that exists on this machine; no upstream redesign was introduced.

## R1 — `analysistest` fixture loading (the silent-skip trap)

`golang.org/x/tools@v0.51.0/go/analysis/analysistest.loadPackages` builds:

```go
env := []string{"GOPATH=" + dir, "GO111MODULE=off", "GOWORK=off"} // GOPATH mode
```

when `dir` (= `testdata/`) has no `go.mod`. Therefore the loaded `types.Package` for
`testdata/src/sofa/internal/actor/bad/domain` is:

- `pkg.Path() == "sofa/internal/actor/bad/domain"`
- `pkg.Name() == "domain"`

A module-prefix guard (`strings.HasPrefix(p, "github.com/lonegunmanb/sofa/")`) would return `false`
for every fixture, the analyzer would emit nothing, and all positive tests would pass vacuously —
a false green. The guard is therefore:

```go
strings.Contains(p, "/internal/actor/") && strings.HasSuffix(p, "/domain")
```

with `pkg.Name() == "domain"` as an additional guard so host packages are not scanned accidentally.

## R2 — `// want` matching semantics

`analysistest.check` collects `// want …` comments into `map[{file,line}]expectations`, where the key
line is the **comment line plus an optional signed offset**:

```go
lineDelta, expects, err := parseExpectations(rest)
want[key{filename, linenum + lineDelta}] = expects
```

Diagnostics are matched only at their exact reported line (`posn := fset.Position(f.Pos())`). The
patterns are Go regular expressions; backtick raw strings are accepted and avoid double escaping.
Consequences for the fixtures:

- a diagnostic must be reported on the same line as its `// want` comment (no end-of-block matching);
- each diagnostic on a line needs its own pattern slot; surplus patterns fail the test;
- regexes are unanchored, so a prefix match such as `` `\[HP001\] concurrency primitive` `` is valid,
  but escaping `[`, `]`, `(` and `)` is still required because they are regex metacharacters.

## R3 — Diagnostic anchoring per rule

| Rule | Report position | Why |
| :--- | :--- | :--- |
| `HP001` import | `*ast.ImportSpec.Pos()` | keeps every import violation on its import line |
| `HP001` AST | the statement/type node (`GoStmt`, `ChanType`, `SendStmt`, `UnaryExpr`) | one line per construct |
| `HP002` | `*ast.ImportSpec.Pos()` | import-line `// want` |
| `HP003` | each `*ast.Ident` in `ValueSpec.Names` | one diagnostic per declared name |
| `HP004` | the callee `*ast.Ident` (`time.Now`, `rand.Int`) or the `crypto/rand.Reader` method selector | the call line |
| `HP005` field | `types.Var.Pos()` of each offending service field name | declaration line |
| `HP005` write | the `AssignStmt` / `IncDecStmt` / `UnaryExpr` node | statement line |

## R4 — `go/types` signals used

- `pass.TypesInfo.Uses[ident]` → `*types.Func` with `Pkg()` for `HP003` (`errors.New`) and `HP004`
  (`time`, `math/rand`, `math/rand/v2`, `crypto/rand`). `fn.Pkg() == nil` skips builtins. For
  `HP004` the resolved `*types.Signature` also decides whether the `time` denylist applies: only
  package-level functions (`Recv() == nil`) are ambient, so `time.Time.After` stays pure.
- `pass.TypesInfo.Uses[sel.Sel]` on a `*ast.SelectorExpr` whose (paren-unwrapped) receiver is
  `crypto/rand.Reader` resolves to the `io.Reader` interface method, so the receiver is identified by
  its `*types.Var` object (`Pkg().Path() == "crypto/rand"`, `Name() == "Reader"`) rather than by the
  method's package.
- `pass.TypesInfo.TypeOf(field.Type)` → underlying `*types.Basic` / `*types.Struct` /
  `*types.Pointer` / `*types.Map` / `*types.Slice` / `*types.Chan` / `*types.Signature` /
  `*types.Interface` for `HP005`.
- `pass.TypesInfo.Defs[recvName]` → receiver `types.Object`; comparing against the root object of an
  assignment LHS is identity-safe (no name shadowing false positives). Pointer-receiver detection uses
  `types.Unalias(recvType)` + `(*types.Pointer)` so parenthesized receivers behave like plain ones.
- `time.Duration`'s underlying type is `int64` (`*types.Basic`), so it needs no special case; named
  enums with a basic underlying type are equally accepted.
- `*slog.Logger` is recognised by `*types.Pointer` whose element is `*types.Named` with
  `Obj().Pkg().Path() == "log/slog"` and `Obj().Name() == "Logger"`.

## R5 — Import blacklist shape

`isForbiddenImport` uses one exact-match set plus one prefix list where an entry matches when
`impPath == entry` or `strings.HasPrefix(impPath, entry+"/")`. The two whitelists are checked first:

```go
if impPath == "net/url" || impPath == "net/netip" {
    return false
}
```

`log/slog` never reaches the blacklist because the exact entry is `log`, not a `log/` prefix. `time`
is allowed at import level; its impure functions are handled by `HP004`.

## R6 — Service vs data struct split

`collectServiceTypes` records every named, non-alias package-scope type that declares at least one
pointer-receiver method (resolved through `go/types`: `(*types.Signature).Recv()` is `*types.Pointer`
after `types.Unalias`). Fields are read from
`types.Unalias(tn.Type()).Underlying().(*types.Struct)`, so a service whose underlying struct comes
from another named type (`type Service Config`) is field-checked, and grouped declarations report every
name. A type with only value receivers (the blueprint's `MergeDomain.Clone`) is a persisted data state
and may keep `Tickets map[…]`, `History []…`, `ProbeNonce uint64` and friends.

## R7 — `rootIdent` chaining

`rootIdent(expr) (*ast.Ident, string)` recurses through `ParenExpr`, `StarExpr`, `IndexExpr`,
`IndexListExpr`, `SliceExpr` and `SelectorExpr`, returning the base identifier and the accumulated
field path. `l.maxBatch` → `(l, "maxBatch")`; `l.buf[0]` → `(l, "buf")`; `&l.cfg` → `(l, "cfg")`.
The receiver object is then compared by `types.Object` identity.

## R8 — Determinism / zero external dependency

The analyzer is pure AST/type inspection: no `go/packages` in production code, no network, no
containers. `analysistest` loads the standard library from the local toolchain in GOPATH mode, so
`go test ./...` keeps the repository's zero-external-dependency Tier 1 guarantee.

## R9 — CLI shim

`golang.org/x/tools/go/analysis/singlechecker.Main` provides the `go vet -vettool` protocol
(`flags`, unit checking with `singlechecker`, exit codes) in one call, so `cmd/hookspurity/main.go`
stays a ≤ 15-line shim exactly as the blueprint requires.

## R10 — Module graph

`go.mod` already lists `golang.org/x/tools v0.51.0 // indirect`. Its `go/analysis` packages are in the
local module cache, so promoting it to a direct requirement requires no download and no `go.sum`
change.
