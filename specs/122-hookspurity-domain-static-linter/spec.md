# Spec: Slice 122 — `hookspurity` domain static purity linter (`HP001`–`HP005`)

**Feature**: `specs/122-hookspurity-domain-static-linter/`
**Blueprint**: `docs/stage9/122-hookspurity-domain-static-linter.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` §2 (directory/package table) and §3
(native Go grammar contract)
**Depends on**: none (first slice of Stage 9 Track A).

## 1. Problem statement

Stage 9 replaces hand-written Dapr Actor state machines with a model-driven dual code generator. The
generated Go actor and the generated TLA+ model are two projections of one restricted Go spec, so the
purity of `internal/actor/<name>/domain` is a hard correctness prerequisite: a domain package that
starts a goroutine, reads the wall clock, calls Dapr, or caches mutable service state silently
desynchronizes the TLA+ model from production behaviour.

`hookspurity` is a `golang.org/x/tools/go/analysis` analyzer that statically rejects those five
classes of impurity in every package whose import path matches `*/internal/actor/*/domain`. It ships
with a standalone `cmd/hookspurity` entry point (`singlechecker`) so the gate can run in CI and
locally without a bespoke driver.

## 2. User stories

- **US1 — Purity gate for domain packages**: as a compiler/CI maintainer, running the analyzer as a
  `go vet` tool fails the build when any `internal/actor/*/domain` package violates `HP001`–`HP005`,
  with a message that names the rule and prescribes the fix.
- **US2 — No false positives on legitimate domain code**: as an actor author, pure data state structs
  that legitimately own `map`/`slice`/pointer fields (plus a value-receiver `Clone()`), service
  structs that hold only read-only scalars and a `*slog.Logger`, `time.Time` value arithmetic and
  `errors.New` sentinels are all accepted with zero diagnostics.
- **US3 — Scope isolation**: as a maintainer, packages that are not `internal/actor/*/domain` (for
  example `internal/actor/relay`, `internal/actor/other`) are never scanned, so `sync.Mutex` and
  `time.Now()` there do not report.
- **US4 — Deterministic diagnostics**: as a tooling author, each diagnostic carries a stable
  `[HP00X] … | FIX: …` message so the gate can be asserted with `analysistest` `// want` regexes and
  read uniformly in CI logs.

## 3. Functional requirements

- **FR-001** `tools/linters/hookspurity/analyzer.go` (package `hookspurity`) exports
  `var Analyzer = &analysis.Analyzer{Name: "hookspurity", ...}` whose `Run` scans a package only when
  `isTargetDomainPkg(pass.Pkg)` is true.
- **FR-002** `isTargetDomainPkg` returns `true` iff `pkg != nil`, `pkg.Name() == "domain"`, the
  slash-normalised `pkg.Path()` contains `/internal/actor/` and ends with `/domain`. It must never
  hard-code the `github.com/lonegunmanb/sofa/` prefix, so `analysistest` GOPATH fixtures
  (`sofa/internal/actor/bad/domain`) are scanned instead of silently skipped. Each of the four
  conditions carries its own regression so no clause can be deleted without a test failing.
- **FR-003** `HP001` rejects `sync`, `sync/atomic`, `golang.org/x/sync` and any
  `golang.org/x/sync/...` import at the import spec, plus `go` statements, channel types, channel
  sends and channel receives (`<-ch`) anywhere in the package files, using the descriptors
  `goroutine (go statement)`, `channel type`, `channel send`, `channel receive`, and
  `import "<path>"` for the import itself.
- **FR-004** `HP002` rejects the exact imports `context`, `os`, `syscall`, `unsafe`, `reflect`, `net`,
  `io/ioutil`, `database/sql`, `plugin`, `runtime`, `hash/maphash`, `log`, plus the prefixes
  `github.com/dapr/`, `os/`, `runtime/`, `io/fs`, `path/filepath`, `database/`, `net/`,
  `github.com/lonegunmanb/sofa/internal/actorrt`,
  `github.com/lonegunmanb/sofa/internal/daprhost` and
  `github.com/lonegunmanb/sofa/internal/actor/relay`; `net/url` and `net/netip` are explicitly
  allowed, and `log/slog`, `time`, `cmp`, `errors`, `fmt`, `slices`, `maps`, `math`, `sort`,
  `strings`, `bytes`, `encoding/json`, `crypto/sha256`, `encoding/hex`, `internal/protocol`,
  `internal/sandbox/spec`, `internal/worker/...` and `internal/third_party/wontonsched` are never
  reported.
- **FR-005** `HP003` rejects every package-level `var` name except blank `_` declarations and the
  single-name `errors.New(<string literal>)` sentinel shape.
- **FR-006** `HP004` rejects calls (`*types.Func` resolved through `pass.TypesInfo.Uses`) to the
  package-level functions `time.Now`, `time.Since`, `time.Until`, `time.Sleep`, `time.After`,
  `time.Tick`, `time.NewTimer`, `time.NewTicker`, `time.AfterFunc` — the `time` denylist applies only
  when the resolved signature has no receiver — and to any function or method of `math/rand`,
  `math/rand/v2` or `crypto/rand`. Because `crypto/rand.Reader` is a variable whose static type is
  `io.Reader`, method calls on it are recognised by object identity (the `*types.Var` named `Reader`
  declared in `crypto/rand`) and reported as `crypto/rand.Reader.<method>`; the callee is unwrapped
  before matching and the receiver may be package-qualified or dot-imported, so
  `rand.Reader.Read(b)`, `(rand.Reader).Read(b)`, `(rand.Reader.Read)(b)` and a dot-imported
  `Reader.Read(b)` are all rejected, while unrelated `io.Reader` values stay clean. Deterministic
  value methods such as `Time.Add`, `Time.Sub`, `Time.Before`, `Time.After` and `Time.Equal` stay
  allowed.
- **FR-007** `HP005` identifies **service types** through `go/types` — named, non-alias types with at
  least one pointer-receiver method — and resolves their fields via
  `types.Unalias(tn.Type()).Underlying().(*types.Struct)`, so a service whose underlying struct comes
  from another named type (`type Service Config`) is checked and a parenthesized receiver
  (`func (p (*Paren)) M()`) is discovered like `func (p *Paren) M()`. It rejects fields whose type
  (after recursing through nested pure value structs) is a map, slice, channel, function, interface,
  or any pointer other than `*log/slog.Logger`; read-only scalars, `time.Duration`, pure named enums
  and nested scalar structs are accepted. Every name of a grouped declaration is reported at its own
  identifier position, and each offending field **object** is reported exactly once — deduplication
  uses field identity (`*types.Var`), never `token.Pos`, because compiler export data collapses
  grouped fields from another package onto a single line-only position. A field declared outside the
  service's own package is therefore still reported (one diagnostic per name), anchored at the local
  service type declaration rather than at the dependency's lossy coordinates.
- **FR-008** `HP005` also rejects, inside every named pointer-receiver method, assignment to the root
  receiver (`l.x = …`, `l.buf[0] = …`, `(*l).x = …`), `l.x++`/`l.x--`, address-of the receiver or
  its field (`&l.cfg`), and receiver-rooted targets of an assignment-form range clause
  (`for _, l.x = range xs`, `for l.x = range xs`); declaration-form ranges introduce new locals and
  stay clean. Pure data state structs with only value receivers (e.g. `Clone()`) are exempt from the
  field-type check. Pointer-receiver detection is type-based, so parenthesized receivers are
  covered.
- **FR-009** Every diagnostic uses `pass.Reportf` at the offending position and the exact templates:

  ```text
  [HP001] concurrency primitive (%s) is forbidden in actor domain logic | FIX: keep domain calculation single-threaded; declare async coordination via Outcome branches and s.Emit in contracts/actors/*_spec.go.
  [HP002] forbidden I/O or runtime SDK import %q in actor domain package | FIX: strip direct Dapr/network/OS calls; return updated Domain state and Outcome enum so generated actor code executes persistence and messaging.
  [HP003] package-level mutable variable %q creates unpersisted shadow state | FIX: move persistent business data into the Domain state struct, or declare static constants as const.
  [HP004] non-deterministic call %s.%s breaks state-machine replayability | FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators.
  [HP005] mutating or holding mutable receiver field %q in domain service creates unpersisted state lost on Actor deactivation | FIX: keep service receiver fields strictly read-only scalars (or *slog.Logger); store all mutable maps/slices/pointers in the Domain state struct.
  ```

- **FR-010** `cmd/hookspurity/main.go` is a `main` package of at most 15 lines calling
  `singlechecker.Main(hookspurity.Analyzer)`.
- **FR-011** `go.mod` promotes the already-cached `golang.org/x/tools` from `// indirect` to a direct
  requirement; no other dependency changes.
- **FR-012** No file under `internal/`, `cmd/sofa`, `internal/server`, `contracts/`, or any Stage 7
  Track A (`082`–`093`) IM type is created or modified by this slice.

## 4. Acceptance scenarios

1. `analysistest.Run(..., "sofa/internal/actor/valid/domain")` reports **zero** diagnostics for a pure
   data struct with `map`/`slice`/`*bool` plus value-receiver `Clone()`, a service struct with scalar
   config and `*slog.Logger`, `time.Time` value arithmetic (including `b.After(a)`), a caller-supplied
   `io.Reader` read, an `errors.New` sentinel and a `var _ Handler = (*Logic)(nil)` assertion.
2. `analysistest.Run(..., "sofa/internal/actor/bad/domain")` matches every `// want` line for
   `HP001`–`HP005`, while `net/url` and `log/slog` imports produce no diagnostic. Covered branches
   include `sync`/`sync/atomic`/`golang.org/x/sync`, `net/netip` and the remaining blacklist prefixes,
   `fmt.Errorf` plus multi-name and non-literal sentinel rejects, the full `time` function family
   alongside clean `time.Time` value methods, `math/rand`, `math/rand/v2`, `crypto/rand.Read` and
   `crypto/rand.Reader.Read`, and `HP005` fields for named underlying structs, grouped names,
   parenthesized receivers, nested mutable structs, interface and channel fields, plus indexed,
   dereferenced and increment receiver writes.
3. `analysistest.Run(..., "sofa/internal/actor/other")` reports **zero** diagnostics despite
   `sync.Mutex` and `time.Now()` in that package.
4. In-memory `analysis.Pass` tests assert the exact frozen diagnostic text and line for every rule,
   the import matrices, `time.Time` value-method purity, `crypto/rand.Reader` identity, and
   type-based service discovery, so each repaired defect has a real type-checked regression test.
5. `go build ./cmd/hookspurity` succeeds and the binary can be used as a standalone `go vet` tool over
   `./internal/...`.

## 5. Out of scope

- No change to `internal/actor/*` production code (the tree gains no `domain` packages in this slice;
  the analyzer is proven against `testdata`).
- No `internal/actorspec`, `internal/actorrt`, `contracts/actors` or `specgen` work (slices
  `123`–`129`).
- No generator, TLA+ runner, or GitHub Actions wiring beyond the analyzer itself.
- Zero `082`–`093` IM types, actors, or imports.

## 6. Success criteria

- `gofmt` clean, `go vet ./tools/linters/hookspurity/... ./cmd/hookspurity/...` clean.
- `go test ./tools/linters/hookspurity/... -count=1` green with all three fixture tests.
- `go build ./cmd/hookspurity` succeeds; `go test ./... -count=1` and
  `go run ./scripts/check-go-quality.go` stay green.
