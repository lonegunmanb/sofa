# Data model: Slice 122 — `hookspurity`

No persisted data. The model is the analyzer's in-memory view of one package pass.

## Entities

### Target package predicate

| Field | Type | Rule |
| :--- | :--- | :--- |
| `Name` | `string` | must equal `"domain"` |
| `Path` | `string` (slash-normalised) | contains `/internal/actor/` and has suffix `/domain` |

### Rule catalogue

| Code | Trigger | Descriptor / placeholder | Exemptions |
| :--- | :--- | :--- | :--- |
| `HP001` | import of `sync`, `sync/atomic`, `golang.org/x/sync[/…]`; `go` stmt; `chan` type; channel send; `<-ch` | `import "<path>"`, `goroutine (go statement)`, `channel type`, `channel send`, `channel receive` | none |
| `HP002` | exact/prefix forbidden import (see §Import sets) | import path `%q` | `net/url`, `net/netip`, `log/slog`, `time` and every pure data/algorithm package |
| `HP003` | top-level `token.VAR` name | variable name `%q` | blank `_`; `errors.New("<string literal>")` with exactly one name and one value |
| `HP004` | call to a package-level forbidden `time` func (receiver `nil`), any `math/rand`, `math/rand/v2`, `crypto/rand` func/method, or any method on `crypto/rand.Reader` | `pkgPath.funcName` | `time.Time.Add/Sub/Before/After/Equal/…` value methods (receiver non-nil); unrelated `io.Reader.Read` |
| `HP005` field | service struct field of map/slice/chan/func/interface/non-slog pointer (recursing nested value structs) | field name `%q` per name | scalars, `time.Duration`, pure named enums, nested pure scalar structs, `*slog.Logger` |
| `HP005` write | pointer-receiver assignment to root receiver (incl. index/deref forms), `recv.f++/--`, `&recv`/`&recv.f` | field path `%q` | value receivers (e.g. `Clone()`), constructor `New*` |

### Import sets (`HP001` / `HP002`)

```text
HP001 exact     : sync, sync/atomic, golang.org/x/sync
HP001 prefix    : golang.org/x/sync/

HP002 exact     : context, os, syscall, unsafe, reflect, net, io/ioutil,
                  database/sql, plugin, runtime, hash/maphash, log
HP002 prefix    : github.com/dapr/, os/, runtime/, io/fs, path/filepath,
                  database/, net/,
                  github.com/lonegunmanb/sofa/internal/actorrt,
                  github.com/lonegunmanb/sofa/internal/daprhost,
                  github.com/lonegunmanb/sofa/internal/actor/relay
HP002 allow     : net/url, net/netip, log/slog, time (functions gated by HP004),
                  cmp, errors, fmt, slices, maps, math, sort, strings, bytes,
                  encoding/json, crypto/sha256, encoding/hex,
                  github.com/lonegunmanb/sofa/internal/third_party/wontonsched,
                  internal/protocol, internal/sandbox/spec, internal/worker/...
```

### Service struct discovery

Discovery is type-based (`go/types`), never receiver-syntax based:

| Set | Membership rule | Field-type check | Body-write check |
| :--- | :--- | :--- | :--- |
| `serviceTypes` | named non-alias type with ≥ 1 pointer-receiver method (`(*types.Signature).Recv()` is `*types.Pointer`) | yes, via `types.Unalias(tn.Type()).Underlying().(*types.Struct)` | yes (per method, via `ownsPointerReceiver(recvType)`) |
| data state structs | value receivers only | no | no |

Consequences:

- `type Service Config` is checked through `Config`'s struct fields.
- Grouped fields (`Left, Right map[string]int`) yield one `*types.Var` per name; every name is
  reported at its own identifier position.
- Parenthesized receivers (`func (p (*Paren)) M()`) are discovered identically to `func (p *Paren) M()`.
- Field diagnostics are deduplicated by `types.Var.Pos()`, and service types are visited in
  `Scope().Names()` (sorted) order, so output is deterministic.

### `HP005` field purity (recursive, visited-set)

```text
Basic (bool/int/float/string/time.Duration/named enum)      -> pure
Struct (named or anonymous), recursion into every field     -> pure iff all fields pure
*slog.Logger                                                -> pure
*T (T != *slog.Logger)                                      -> impure
map / slice / chan / func / interface                       -> impure
```

### Diagnostic message contract

Every message is exactly one of the five templates in `spec.md` FR-009, always ending with a
` | FIX: …` clause, so `// want` regexes and CI log scraping stay stable.

## State transitions

The analyzer is stateless between passes: `run(pass)` returns `(nil, nil)` and emits diagnostics only.
No facts are exported, so `analysistest` needs no `// want` fact entries.

## Validation matrix

| Fixture package | `Name` | Path contains `/internal/actor/` | Scanned | Expected |
| :--- | :--- | :--- | :--- | :--- |
| `sofa/internal/actor/valid/domain` | `domain` | yes | yes | 0 diagnostics |
| `sofa/internal/actor/bad/domain` | `domain` | yes | yes | all `HP001`–`HP005` |
| `sofa/internal/actor/other` | `other` | yes | no | 0 diagnostics |
