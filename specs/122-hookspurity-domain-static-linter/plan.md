# Plan: Slice 122 — `hookspurity` domain static purity linter

**Blueprint**: `docs/stage9/122-hookspurity-domain-static-linter.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` §2, §3

## Constitution check

| Gate | Verdict |
| :--- | :--- |
| Pre-task investigation | Done: read `docs/stage9/README.md`, `docs/stage9/model-driven-actor-codegen-design.md` §2/§3, slice blueprint, `scripts/check-go-quality.go`, `golang.org/x/tools@v0.51.0` `go/analysis/{analysis,analysistest,singlechecker}` sources (GOPATH fixture loading, `// want` line matching, `GOPATH=testdata` + `GO111MODULE=off`), and `go.mod` (x/tools already cached as indirect). |
| No spec, no code | `spec.md` precedes every source file; RED fixtures/tests land before `analyzer.go`. |
| Anti-monolith | One analyzer package, one CLI shim, one `go.mod` promotion. No actor, server, generator or spec work. |
| TDD | `analyzer_test.go` + `testdata` fixtures are authored first and must fail (analyzer absent) before the implementation. |
| `golden` reuse | No HCL/DAG capability touched. |
| Protocol boundary | Analyzer imports only `go/{ast,token,types}` and `golang.org/x/tools/go/analysis`; no `contracts/actors`, no `internal/actorspec`. |
| 082–093 | Zero imports, zero references. |
| Singular paths | Only new dirs `tools/linters/hookspurity`, `cmd/hookspurity`, spec dir. |

## File plan

| File | Action | Responsibility |
| :--- | :--- | :--- |
| `tools/linters/hookspurity/analyzer.go` | create | `Analyzer`, `isTargetDomainPkg`, `HP001`–`HP005` checks and fixed messages. |
| `tools/linters/hookspurity/analyzer_test.go` | create | Three `analysistest.Run` tests over the fixtures. |
| `tools/linters/hookspurity/testdata/src/sofa/internal/actor/valid/domain/valid.go` | create | Pure positive fixture (data state + service + sentinel + interface assertion). |
| `tools/linters/hookspurity/testdata/src/sofa/internal/actor/bad/domain/bad.go` | create | One `// want` per `HP001`–`HP005` violation; `net/url` / `log/slog` clean. |
| `tools/linters/hookspurity/testdata/src/sofa/internal/actor/other/nondomain.go` | create | Non-`domain` package with `sync.Mutex` + `time.Now()`, must be skipped. |
| `cmd/hookspurity/main.go` | create | `singlechecker.Main(hookspurity.Analyzer)` (≤ 15 lines). |
| `go.mod` / `go.sum` | modify | `golang.org/x/tools` indirect → direct. |

## Data flow

```
go vet -vettool=hookspurity ./...
        │
        └─ go/analysis driver ──> hookspurity.run(pass)
                                    │ isTargetDomainPkg(pass.Pkg)?
                                    │   no  ──> return (no diagnostics)
                                    │   yes
                                    ├─ HP001 imports + GoStmt/ChanType/SendStmt/UnaryExpr(<-)
                                    ├─ HP002 isForbiddenImport(impPath)
                                    ├─ HP003 package-level var (blank / errors.New exempt)
                                    ├─ HP004 Uses[*ast.Ident] -> *types.Func (time only when package-level)
                                    │        + crypto/rand.Reader method selectors
                                    └─ HP005 service types (go/types pointer receivers) field types
                                             + pointer-receiver body writes / &receiver / index / deref
```

`analysistest` drives the same `run` over a synthetic GOPATH (`testdata/src/sofa/...`) with
`GO111MODULE=off`, so the target-package match must rely on `/internal/actor/` + `/domain`, not the
module prefix.

## Decisions

- **D1 — Import-path substring matching.** `isTargetDomainPkg` uses
  `strings.Contains(path, "/internal/actor/") && strings.HasSuffix(path, "/domain")`; a module-prefix
  check would silently skip every fixture.
- **D2 — One descriptor per construct.** `HP001` reports the import as `import "<path>"` and AST
  constructs with the blueprint's exact descriptors; `// want` regexes therefore stay line-local and
  order-free.
- **D3 — Service discovery by `go/types` pointer receivers.** A type is a service type iff it is a
  named, non-alias type with at least one pointer-receiver method; its fields come from
  `types.Unalias(tn.Type()).Underlying().(*types.Struct)`, so named underlying structs and
  parenthesized receivers are covered, and every grouped field name is reported at its own position.
  Value-only types (`MergeDomain.Clone`) stay exempt from field-type checks, which is exactly what the
  persisted `Domain` state needs (QC-003).
- **D4 — Purity recursion with a visited set.** `isPureFieldType` recurses through named structs and
  reports only at the service struct's own field, so cross-package nested struct positions never leak
  into another file's diagnostics and recursive types cannot loop.
- **D5 — `errors.New` sentinel check via `types`.** The exemption resolves the callee through
  `pass.TypesInfo.Uses` (`Pkg().Path() == "errors"`, `Name() == "New"`) plus a string `*ast.BasicLit`
  argument, so shadowed `errors` identifiers or `fmt.Errorf` are still rejected.
- **D6 — `HP004` keys off functions, not selectors.** Resolving `*ast.Ident` through `TypesInfo.Uses`
  to `*types.Func` distinguishes `time.Now()` (rejected) from `t.Add(...)` (allowed) without name
  heuristics; the `time` denylist is additionally gated on `(*types.Signature).Recv() == nil`, because
  `time.Time.After` is a deterministic value method that shares package path and name with the ambient
  `time.After` (QC-001). `crypto/rand.Reader` is a variable of static type `io.Reader`, so its method
  calls are resolved by object identity (`*types.Var` in `crypto/rand` named `Reader`) instead of by
  method package (QC-002).
- **D7 — Body mutation roots.** `rootIdent` strips parens, `*`, index and selector chains; the root
  object must be the receiver `types.Object`, so `l.cfg.Delay` reads never trip while
  `l.maxBatch = 2`, `l.maxBatch++` and `p := &l.maxBatch` all report.

## Complexity tracking

None. One new direct dependency already present in the module graph (`golang.org/x/tools`), one new
linter package, one CLI shim, no runtime surface.
