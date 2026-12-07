# Tasks: Slice 122 — `hookspurity` domain static purity linter

**Blueprint**: `docs/stage9/122-hookspurity-domain-static-linter.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` §2, §3

Legend: `[x]` complete. Every story lists its failing test task **before** its implementation task (Red → Green → Refactor).

---

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (scope, HP001–HP005 user stories, acceptance criteria, non-goals).
- [x] T002 Author `plan.md` (constitution check, file plan, data flow, verification plan).
- [x] T003 Author `research.md` (x/tools `analysistest` GOPATH fixture loading, `// want` line matching, `singlechecker` CLI shape, go.mod promotion).
- [x] T004 Author `data-model.md` (analyzer pass, package selector, rule descriptors, diagnostic message templates).
- [x] T005 Author `contracts/hookspurity-rules.md` (rule IDs, descriptors, message templates, allowed/forbidden import sets, exemption rules).
- [x] T006 Author `quickstart.md` (`go test ./tools/linters/hookspurity/...`, `go build -o /tmp/hookspurity ./cmd/hookspurity`, `go vet -vettool=/tmp/hookspurity ./...`).

## Phase 2 — RED (tests + fixtures first)

- [x] T007 Create `tools/linters/hookspurity/analyzer_test.go` with three `analysistest.Run` tests: `TestHooksPurity_ValidDomainPackageZeroDiagnostics`, `TestHooksPurity_AllFiveRulesTriggered`, `TestHooksPurity_IgnoresNonDomainPackages`.
- [x] T008 Create `testdata/src/sofa/internal/actor/valid/domain/valid.go` — pure domain fixture (data state with map/slice/`*bool`, value-receiver `Clone`, interface assertion, `errors.New` sentinel, service struct `Logic{cfg Config; logger *slog.Logger}` with `Eval(now time.Time, ...)` using `now.Before`/`now.Add`).
- [x] T009 Create `testdata/src/sofa/internal/actor/bad/domain/bad.go` — one `// want` per violation for HP001 (`sync` import, `go` stmt, `chan` type, send, receive), HP002 (`context`, `hash/maphash`, `log`, `net/http`, `os`, `runtime`) with `net/url` and `log/slog` clean, HP003 (`globalCache`, `counter`), HP004 (`time.Now`, `time.Sleep`, `rand.Int`), HP005 (`cache`/`buf`/`ptr`/`clockFn` fields, `l.maxBatch = 2`, `l.maxBatch++`, `&l.maxBatch`).
- [x] T010 Create `testdata/src/sofa/internal/actor/other/nondomain.go` — `package other` with `sync.Mutex` + `time.Now()`, must produce zero diagnostics.
- [x] T011 **RED evidence**: `go test ./tools/linters/hookspurity/... -count=1` → `no non-test Go files in /workspace/tools/linters/hookspurity` / `[build failed]` (analyzer package absent, as expected).

## Phase 3 — GREEN (implementation)

- [x] T012 Create `tools/linters/hookspurity/analyzer.go` — `Analyzer` (`Name: "hookspurity"`), `isTargetDomainPkg`, `run`, `rootIdent`, `isPureFieldType`, `collectServiceStructs`, fixed `msgHP001`–`msgHP005` templates.
- [x] T013 Implement HP001 (concurrency primitives: `sync`, `sync/atomic`, `golang.org/x/sync/*`, `go` stmt, `chan` type/send/receive).
- [x] T014 Implement HP002 (forbidden import sets + prefix sets, `pureImportExceptions` short-circuit).
- [x] T015 Implement HP003 (mutable package-level `var`, with `errors.New(<string literal>)` sentinel exemption).
- [x] T016 Implement HP004 (ambient time/randomness: `time.{Now,Since,Until,Sleep,After,Tick,NewTimer,NewTicker,AfterFunc}`, `math/rand*`, `crypto/rand`; `Time.Add/Sub/Before/After/Equal` allowed).
- [x] T017 Implement HP005 (service struct field purity + receiver-rooted write detection).
- [x] T018 Create `cmd/hookspurity/main.go` — `singlechecker.Main(hookspurity.Analyzer)`.
- [x] T019 Promote `golang.org/x/tools v0.51.0` from indirect to direct `require` in `go.mod` (no `go.sum` change needed).
- [x] T020 **GREEN evidence**: `go test -v ./tools/linters/hookspurity/... -count=1` → 3/3 PASS (8/8 after the QC round-1 rework in Phase 5).

## Phase 4 — Refactor & verification

- [x] T021 Fix trailing-slash prefix-matching bug in `forbiddenImportPrefixes` (`"os/"` + `"/"` → `"os//"`), keeping `path == p || strings.HasPrefix(path, p+"/")`.
- [x] T022 `gofmt -l tools/linters/hookspurity cmd/hookspurity tools/linters/hookspurity/testdata` → clean.
- [x] T023 `go vet ./tools/linters/hookspurity/... ./cmd/hookspurity/...` → clean.
- [x] T024 `go build -o /tmp/hookspurity ./cmd/hookspurity` → OK (binary produced).
- [x] T025 Non-vacuity check: synthetic module at `/tmp/hpcheck`; `go vet -vettool=/tmp/hookspurity ./...` reports `HP003` (global `cache`), `HP004` (`time.Now`), `HP005` (func field `now`) for the `domain` package and nothing for the non-domain `impl` package.
- [x] T026 `go test ./... -count=1` → all packages `ok` (incl. `tools/linters/hookspurity 1.609s`).
- [x] T027 `go run ./scripts/check-go-quality.go` → exit 0 (gofmt check + `go vet ./...` + `go test ./... -count=1` all green).
- [x] T028 Write `/.sofa/artifacts/summary.md`.

## Guardrail conformance

- [x] T029 No changes to `internal/actor/{run,node,config,mcpjournal}` or any suspended Stage 7 Track A (`082`–`093`) IM type.
- [x] T030 No import of `contracts/actors` or `internal/actorspec` from `cmd/sofa`, `internal/server`, or `internal/actor/*` production code (the analyzer and its tests import only standard-library packages — `go/{ast,astutil,token,types,importer}`, `os`, `path/filepath`, `sort`, `strings`, `testing` — plus `golang.org/x/tools/go/analysis` and `golang.org/x/tools/go/analysis/analysistest`).
- [x] T031 No hand-edited `*.gen.go`, `*.tla`, or `*.cfg` files; no containerized TLC tests added (slice 122 is gate-free).

## Phase 5 — QC round-1 rework (accepted blockers QC-001…QC-004)

- [x] T032 **RED (QC-001/QC-002)**: standalone `go vet -vettool` probe on the extended fixtures showed `other.After(now)` (`a, b time.Time`) wrongly reported as `HP004` and `rand.Reader.Read(b)` silently accepted.
- [x] T033 **RED (QC-003)**: the same probe accepted `type Config struct{ Cache map[string]int }; type Service Config; func (*Service) Eval()`, reported only `Left` for `type Direct struct{ Left, Right map[string]int }`, and skipped `func (s (*Alias)) M2() { s.M[1] = 2 }` entirely.
- [x] T034 **RED (QC-004)**: fixtures lacked `sync/atomic` + `golang.org/x/sync`, `net/netip` and the remaining blacklist prefixes, `fmt.Errorf`/multi-name/non-literal sentinel rejects, the `time` function family, `math/rand/v2`, `crypto/rand.Reader.Read`, and `HP005` nested/interface/channel fields with indexed and dereferenced receiver writes.
- [x] T035 **GREEN (QC-001)**: `checkNonDeterministicCalls` now switches on the callee node; the `time` denylist applies only when `isPackageLevelFunc(fn)` (`(*types.Signature).Recv() == nil`), so `time.Time.After` stays pure while `time.After` is still reported.
- [x] T036 **GREEN (QC-002)**: added `isCryptoRandReader` (a `*types.Var` in `crypto/rand` named `Reader`) and `checkCryptoRandReaderCall`, which unwraps parenthesized selectors and reports `crypto/rand.Reader.<method>` by object identity, leaving unrelated `io.Reader` values clean.
- [x] T037 **GREEN (QC-003)**: replaced AST-based discovery with `serviceTypes`/`collectServiceTypes`/`hasPointerReceiverMethod` (pointer-receiver methods resolved through `go/types`, aliases canonicalised with `types.Unalias`), `checkServiceFields` walking `Underlying().(*types.Struct)` and reporting every grouped name at its own position, and `ownsPointerReceiver` for write detection so parenthesized receivers are covered.
- [x] T038 **GREEN (QC-004)**: expanded `testdata/src/sofa/internal/actor/{bad/domain/bad.go,bad/domain/service.go,valid/domain/valid.go,other/nondomain.go}` and added five in-memory `analysis.Pass` tests (`TestHooksPurity_ImportMatrices`, `TestHooksPurity_TimeValueMethodsStayPure`, `TestHooksPurity_CryptoRandReaderCalls`, `TestHooksPurity_ServiceTypeResolution`, `TestHooksPurity_DiagnosticMessageTemplates`) asserting exact frozen text and line numbers.
- [x] T039 **GREEN evidence**: `go test -v ./tools/linters/hookspurity/... -count=1` → 8/8 PASS; `gofmt -l` empty; `go vet ./tools/linters/hookspurity/...` clean.
- [x] T040 **QC-005**: rewrote `/.sofa/artifacts/summary.md` to describe the implemented HP004 behaviour precisely (package-level `time` functions plus `crypto/rand` symbols and `crypto/rand.Reader` methods) and to list the real dependency set (standard library + `golang.org/x/tools`).
- [x] T041 Re-ran `go run ./scripts/check-go-quality.go` → exit 0.

## Phase 6 — QC round-2 rework (accepted blockers QC-006, QC-008, QC-004 narrow)

- [x] T042 **RED (QC-006)**: `TestHooksPurity_CryptoRandReaderCallSpellings` added before the change; it failed with `(rand.Reader.Read)(buf)` missing (2 of 3 qualified diagnostics) and dot-imported `Reader.Read(buf)` missing (0 of 1).
- [x] T043 **GREEN (QC-006)**: `checkCryptoRandReaderCall` unwraps the callee with `ast.Unparen(call.Fun)` and resolves the receiver through `cryptoRandReaderReceiverIdent`, which accepts both a package-qualified `*ast.SelectorExpr` (`rand.Reader`) and a bare `*ast.Ident` from a dot-import before applying the `isCryptoRandReader` object-identity predicate.
- [x] T044 **RED (QC-008)**: `scratchDiagnostic` now carries `col` (`fset.PositionFor(...).Column`), and `TestHooksPurity_ServiceFieldDiagnosticIdentity` asserts each grouped name at its own identifier column plus exactly one diagnostic for a field declaration shared by two service types.
- [x] T045 **GREEN (QC-008)**: added the `lineOf`/`columnOf` helpers and the shared-`Config` two-service case; the existing `types.Var.Pos()` dedupe and per-name reporting already satisfy the new assertions.
- [x] T046 **RED/GREEN (QC-004 narrow)**: added `var SentinelA, SentinelB = errors.New("a"), errors.New("b")` with two HP003 `// want` matchers to `bad/domain/bad.go`, pinning the frozen contract row `var A, B = errors.New("a"), errors.New("b")` -> reject; the strict `len(spec.Names) == 1 && len(spec.Values) == 1` guard keeps it green.
- [x] T047 **Mutation evidence**: (a) relaxing `isSentinelError` to inspect only the first name/value fails both `SentinelA`/`SentinelB` wants; (b) reporting every field at `structType.Field(0).Pos()` fails with `Right reported at 16:2, want 16:8`; (c) removing the shared-position dedupe yields 4 diagnostics (two `Cache`) instead of 3; (d) reverting the callee unwrap/dot-import resolution fails both `CryptoRandReaderCallSpellings` subtests.
- [x] T048 Updated `spec.md` (FR-006 callee spellings), `contracts/hookspurity-rules.md` and `/.sofa/artifacts/summary.md`; re-ran `go run ./scripts/check-go-quality.go` → exit 0.

## Phase 7 — QC round-3 rework (accepted blocker QC-009, suggestions QC-010/QC-011)

- [x] T049 **RED (QC-009)**: built `cmd/hookspurity` and ran `go vet -vettool` on a scratch module whose `config.Config` declares `Left, Right map[string]int` and whose domain declares `type Service config.Config; func (*Service) Eval()`. Vet emitted exactly one `HP005` for `Left` at `config/config.go:5:1` and never `Right`; the export data gives both fields the same line-only position.
- [x] T050 **RED (QC-009, in-repo)**: added `TestHooksPurity_ImportedGroupedFieldsAllReport`, which writes `dep.Config` through `golang.org/x/tools/go/gcexportdata`, asserts up front that the round-tripped grouped fields share one `token.Pos`, type-checks `type Service dep.Config` against the reconstructed package and requires two diagnostics anchored at the local `Service` declaration. It failed with a single `Left` diagnostic before the fix.
- [x] T051 **GREEN (QC-009)**: `checkServiceFields` now deduplicates by field object identity (`map[*types.Var]bool`) instead of `token.Pos`, so distinct grouped fields always report while a `*types.Struct` shared by several service types still reports each field once (the QC-008 guarantee).
- [x] T052 **GREEN (QC-009)**: added `serviceFieldPosition`, which reports at the offending field identifier for locally declared fields and at the local service type declaration when the field comes from another package or carries an invalid position. End-to-end vet output moved from one diagnostic at `config/config.go:5:1` to two at `internal/actor/x/domain/service.go:5:6`.
- [x] T053 **Mutation evidence (QC-009)**: (a) restoring the `token.Pos` dedupe key makes the new test fail with a single `Left` diagnostic; (b) removing the anchor fallback (always `field.Pos()`) makes it fail with `Left reported at 4:1, want 5:6 at the local service type declaration` and the same for `Right`.
- [x] T054 **QC-010/QC-011**: corrected the summary file inventory (`golang.org/x/sync*` and the full HP001/HP002 matrix belong to `TestHooksPurity_ImportMatrices`, `net/netip`/`net/url`/`log/slog` are allowed exceptions, the parenthesized receiver lives in `TestHooksPurity_ServiceTypeResolution` because `gofmt -w` strips it from fixtures) and split the CLI usage comment into `go build -o ./hookspurity ./cmd/hookspurity` and `go vet -vettool=./hookspurity ./...`.
- [x] T055 **GREEN evidence**: `go test -v ./tools/linters/hookspurity/... -count=1` → 11/11 PASS; `gofmt -l` empty; `go vet` clean; `go run ./scripts/check-go-quality.go` → exit 0.

## Phase 8 — QC round-4 rework (accepted blockers QC-012, QC-013; suggestion QC-014)

- [x] T056 **RED (QC-012)**: built `cmd/hookspurity` and ran `go vet -vettool` on a scratch module whose domain declares `type Counter struct{ n int }; func (c *Counter) Eval() { for _, c.n = range []int{42} {} }`. Vet emitted no diagnostic: an assignment-form range clause is an `*ast.RangeStmt` (`Tok == token.ASSIGN`), never an `*ast.AssignStmt`, so `checkReceiverWrites` never saw the target.
- [x] T057 **RED (QC-012, in-repo)**: added `TestHooksPurity_RangeReceiverAssignment`, which requires one `HP005` for `n` at each of `for c.n = range …` and `for _, c.n = range …` while keeping declaration-form ranges (`for k, v := range …`, `for i := range xs`) and a value-receiver data struct clean. It failed with zero diagnostics before the fix.
- [x] T058 **GREEN (QC-012)**: `checkReceiverWrites` gained an `*ast.RangeStmt` case that runs the existing `reportReceiverWrite` helper over `Key` and `Value` when `Tok == token.ASSIGN`; declaration-form ranges (`Tok == token.DEFINE`) are untouched, and the blank key (`_`) resolves to no object and is skipped.
- [x] T059 **GREEN (QC-012, fixture)**: added `func (l *Logic) Ranged()` to `testdata/src/sofa/internal/actor/bad/domain/service.go` with the key-only and value assignment forms plus a clean declaration-form range, so the end-to-end `analysistest` fixture covers the node kind.
- [x] T060 **RED (QC-013)**: split the in-memory pass builder into `scratchOptions`/`runScratchAt`, letting a test choose the package path and clear `pass.Pkg`. Added `TestHooksPurity_DomainScopePredicates`, an otherwise-reportable body (`import "sync"` → `HP001`) over five cases: selected package (1 diagnostic), package name `impl`, path `…/internal/actorx/domain`, path `…/internal/actor/x/domainish`, and `pass.Pkg == nil`.
- [x] T061 **GREEN (QC-013)**: the table pins each of the four `isTargetDomainPkg` conditions independently, including the previously untested `/internal/actor/` substring and nil-`pkg` guard, while `TestHooksPurity_ValidDomainPackageZeroDiagnostics` and the scratch positive control keep the selected-package path pinned.
- [x] T062 **Mutation evidence (QC-012)**: deleting the new `*ast.RangeStmt` branch makes `TestHooksPurity_RangeReceiverAssignment` fail with `diagnostics = [], want one per assignment-form range target`.
- [x] T063 **Mutation evidence (QC-013)**: deleting `pkg.Name() != "domain"` fails only `package_name_is_not_domain`; deleting `strings.Contains(path, "/internal/actor/")` fails only `path_has_no_internal/actor_segment`; deleting `strings.HasSuffix(path, "/domain")` fails only `path_has_no_domain_suffix`; deleting the `pkg == nil ||` guard fails only `nil_package` with a nil-pointer panic.
- [x] T064 **QC-014**: `contracts/hookspurity-rules.md` §5 now states that field-level `HP005` diagnostics deduplicate by `*types.Var` object identity and explains why `token.Pos` is unusable (compiler export data collapses grouped imported fields onto one line-only position); §4 and the rule table document the assignment-form range case, and FR-002/FR-008 in `spec.md` record the scope-regression and range obligations.
- [x] T065 **GREEN evidence**: `go test -v ./tools/linters/hookspurity/... -count=1` → 13/13 PASS; `gofmt -l tools/linters/hookspurity` empty; the standalone vettool now reports `HP005` at `internal/actor/x/domain/service.go:8:9` for the range write and stays silent for the declaration form; `go run ./scripts/check-go-quality.go` → exit 0.
