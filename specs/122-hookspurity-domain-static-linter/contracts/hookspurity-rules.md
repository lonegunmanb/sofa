# Contract: `hookspurity` analyzer behaviour

**Feature**: `specs/122-hookspurity-domain-static-linter/`
**Consumer**: `cmd/hookspurity` (standalone `go vet -vettool` gate) and `analysistest` fixtures.

## 1. Entry point

```go
package hookspurity

var Analyzer = &analysis.Analyzer{
    Name: "hookspurity",
    Doc:  "checks HP001-HP005 purity rules for internal/actor/*/domain packages",
    Run:  run, // func(*analysis.Pass) (any, error)
}
```

- `Name` is stable: `hookspurity`.
- `Run` returns `(nil, nil)` on success and never returns a non-nil error; violations are diagnostics.
- `Flags` is empty; the analyzer needs no configuration.

## 2. Scope contract

A pass is scanned **iff**:

```text
pass.Pkg != nil
&& pass.Pkg.Name() == "domain"
&& strings.Contains(filepath.ToSlash(pass.Pkg.Path()), "/internal/actor/")
&& strings.HasSuffix(filepath.ToSlash(pass.Pkg.Path()), "/domain")
```

Any other package yields zero diagnostics, even when it contains `sync.Mutex` or `time.Now()`.

## 3. Diagnostic contract

| Code | Position | Message (with placeholders filled) |
| :--- | :--- | :--- |
| `HP001` | import spec or offending node | `[HP001] concurrency primitive (%s) is forbidden in actor domain logic \| FIX: keep domain calculation single-threaded; declare async coordination via Outcome branches and s.Emit in contracts/actors/*_spec.go.` |
| `HP002` | import spec | `[HP002] forbidden I/O or runtime SDK import %q in actor domain package \| FIX: strip direct Dapr/network/OS calls; return updated Domain state and Outcome enum so generated actor code executes persistence and messaging.` |
| `HP003` | var name ident | `[HP003] package-level mutable variable %q creates unpersisted shadow state \| FIX: move persistent business data into the Domain state struct, or declare static constants as const.` |
| `HP004` | callee ident, or `crypto/rand.Reader` method selector | `[HP004] non-deterministic call %s.%s breaks state-machine replayability \| FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators.` |
| `HP005` | field ident / write node; local service type ident for fields declared in another package | `[HP005] mutating or holding mutable receiver field %q in domain service creates unpersisted state lost on Actor deactivation \| FIX: keep service receiver fields strictly read-only scalars (or *slog.Logger); store all mutable maps/slices/pointers in the Domain state struct.` |

`%s` descriptors for `HP001`: `import "<path>"`, `goroutine (go statement)`, `channel type`,
`channel send`, `channel receive`.

## 4. Rule-by-rule accept/reject

### HP001

| Input | Verdict |
| :--- | :--- |
| `import "sync"`, `import "sync/atomic"`, `import "golang.org/x/sync/errgroup"` | reject at import |
| `go func() {}()` | reject (`goroutine (go statement)`) |
| `make(chan int)` / `chan int` type | reject (`channel type`) |
| `ch <- 1` | reject (`channel send`) |
| `<-ch` | reject (`channel receive`) |
| `sync.Once` in a *non-domain* package | accept (out of scope) |

### HP002

| Input | Verdict |
| :--- | :--- |
| `context`, `os`, `os/exec`, `syscall`, `unsafe`, `reflect`, `net`, `net/http`, `io/ioutil`, `io/fs`, `path/filepath`, `database/sql`, `plugin`, `runtime`, `runtime/debug`, `hash/maphash`, `log`, `github.com/dapr/go-sdk/client`, `github.com/lonegunmanb/sofa/internal/actorrt` | reject at import |
| `net/url`, `net/netip`, `log/slog`, `time`, `errors`, `fmt`, `cmp`, `slices`, `maps`, `math`, `sort`, `strings`, `bytes`, `encoding/json`, `encoding/hex`, `crypto/sha256`, `internal/protocol`, `internal/third_party/wontonsched` | accept |

### HP003

| Input | Verdict |
| :--- | :--- |
| `var cache = map[string]int{}` | reject |
| `var counter int` | reject |
| `var _ Handler = (*Logic)(nil)` | accept (blank name) |
| `var ErrUnknown = errors.New("unknown")` | accept (sentinel, one name, one string value) |
| `var ErrBad = fmt.Errorf("bad")` | reject (not `errors.New`) |
| `var A, B = errors.New("a"), errors.New("b")` | reject (two names) |
| `const maxBatch = 8` | accept (const, not var) |

### HP004

The `time` denylist applies to **package-level functions only** (`(*types.Signature).Recv() == nil`).
Ambient entropy from `crypto/rand.Reader` is recognised by object identity (the `*types.Var` declared
in `crypto/rand` named `Reader`) rather than by method package, because `Reader` has static type
`io.Reader` and its `Read` method resolves to `io`.

| Input | Verdict |
| :--- | :--- |
| `time.Now()`, `time.Since(t)`, `time.Until(t)`, `time.Sleep(d)`, `time.After(d)`, `time.Tick(d)`, `time.NewTimer(d)`, `time.NewTicker(d)`, `time.AfterFunc(d, f)` | reject |
| `t.Add(d)`, `t.Sub(t2)`, `t.Before(t2)`, `t.After(t2)`, `t.Equal(t2)`, `t.UTC()` (value methods, deterministic) | accept |
| `rand.Int()`, `rand.Intn(n)`, `rand.Read(b)`, `r.Int()` on a `*math/rand.Rand`, `randv2.IntN(n)` (any `math/rand`, `math/rand/v2`, `crypto/rand` package-level symbol or method) | reject |
| `crypto/rand.Reader.Read(b)` (and any other method call on `crypto/rand.Reader`), including `(rand.Reader).Read(b)` and `(rand.Reader.Read)(b)` | reject as `crypto/rand.Reader.<method>` |
| dot-imported `Reader.Read(b)` under `import . "crypto/rand"` | reject as `crypto/rand.Reader.Read` (object identity, not package qualification) |
| `r.Read(b)` on a caller-supplied `io.Reader`, `strings.NewReader("x").Read(b)` | accept (unrelated `io.Reader`) |

### HP005

Service discovery and field resolution go through `go/types`, not receiver syntax:

- A **service type** is any named non-alias type in the package with at least one pointer-receiver
  method (`(*types.Signature).Recv()` is `*types.Pointer`).
- A service's fields are the fields of `types.Unalias(tn.Type()).Underlying().(*types.Struct)`, so a
  service whose underlying struct comes from another named type (`type Service Config`) is checked,
  and a parenthesized receiver (`func (p (*Paren)) M()`) is discovered like `func (p *Paren) M()`.
- Grouped declarations (`Left, Right map[string]int`) report every offending name at its own
  identifier position.
- Receiver-rooted writes are found on `*ast.AssignStmt` targets, `*ast.IncDecStmt`,
  `&receiver…` operands, and the `Key`/`Value` targets of an **assignment-form** `*ast.RangeStmt`
  (`Tok == token.ASSIGN`). An assignment-form range clause is its own AST node, so a visitor keyed
  only on `*ast.AssignStmt` would miss `for _, l.x = range xs`. Declaration-form ranges
  (`Tok == token.DEFINE`) introduce fresh local variables and stay clean.
- Each offending field **object** is reported once even when several service types share it.
  Deduplication is by field identity (`*types.Var`), not `token.Pos`: compiler export data collapses
  grouped fields from another package onto one line-only position, so a position key would silently
  drop distinct fields.
- A field declared in another package has no actionable local coordinates, so its diagnostic is
  anchored at the local service type declaration (`type Service dep.Config` → the `Service` ident)
  instead of inside the dependency. Every offending name still gets its own diagnostic.

| Input | Verdict |
| :--- | :--- |
| service struct field `int`, `string`, `bool`, `time.Duration`, named enum, nested pure struct | accept |
| service struct field `*slog.Logger` | accept |
| service struct field `map[…]…`, `[]byte`, `chan int`, `func() int64`, `any`, `*int`, `*Config` | reject at the field |
| service struct field `struct{ M map[string]int }` (nested mutability) | reject at the outer field |
| `type Config struct{ Cache map[string]int }` + `type Service Config` + `func (*Service) Eval()` | reject at `Config.Cache` |
| `type Direct struct{ Left, Right map[string]int }` + pointer-receiver method | two rejections, one per name |
| imported `type Config struct{ Left, Right map[string]int }` + local `type Service dep.Config` + `func (*Service) Eval()` | two rejections, one per name, both anchored at the local `Service` declaration even though export data gives both fields the same position |
| `func (p (*Paren)) M()` with `p.M map[string]int` | discovered; field and writes rejected |
| data state struct (value receivers only) field `map`/`slice`/`*bool` | accept |
| `func (l *Logic) M()` writing `l.x = 1`, `l.x++`, `*l.p = 1`, `&l.cfg`, `(*l).x = 1` | reject at the statement |
| `func (l *Logic) M()` writing `l.buf[0] = 1` (index), `l.cache["k"] = "v"` (index), `l.ptr = nil` | reject at the statement (receiver-rooted) |
| `func (l *Logic) M()` with `for l.x = range xs`, `for _, l.x = range xs` (assignment-form range) | reject at each assignment target |
| `func (l *Logic) M()` with `for i, v := range xs` (declaration-form range) | accept |
| `func (l *Logic) M()` reading `l.cfg.Delay`, calling `l.logger.Debug(...)` | accept |
| `func NewLogic(...) *Logic` (no receiver) | accept |
| `func (s DomainState) Clone() DomainState` (value receiver) | accept |

## 5. Failure semantics

- A malformed package (type errors) is never diagnosed by this analyzer beyond what the compiler
  already reports; the analysis driver may skip the pass. The analyzer adds no facts and no
  `ResultType`.
- Duplicate diagnostics are impossible per node: each AST node is visited once per file, and import
  specs are checked exactly once. Field-level `HP005` diagnostics are deduplicated by `*types.Var`
  **object identity**, so a field shared by several service types is reported once while distinct
  fields always report; `token.Pos` cannot be used because compiler export data collapses grouped
  imported fields onto one line-only position.
- Diagnostic order is deterministic: service types are visited in `Scope().Names()` order and field
  diagnostics within a struct follow declaration order.
