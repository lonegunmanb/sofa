# Spec: Slice 124 — `internal/specgen` AST frontend, restricted-syntax validator & `ActorSpecIR`

**Feature**: `specs/124-specgen-ast-parser-and-validator/`
**Blueprint**: `docs/stage9/124-specgen-ast-parser-and-validator.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` §3
**Depends on**: `123` (`internal/actorspec` markers, `Ctx` methods and container primitives)

## 1. Problem statement

Stage 9 compiles one restricted Go spec file per Actor into (a) idiomatic production Go (slice
`125`) and (b) a TLA+ model (slice `126`). Before either backend can exist, the repository needs a
**compiler frontend** that:

- loads a spec package through `golang.org/x/tools/go/packages` with a *frozen* `packages.Config`
  `Mode`, so every downstream stage sees identical type information;
- enforces the **`[SPEC001]`–`[SPEC007]`** static legality rules with `file:line:col` precision, so
  an illegal spec is rejected at build time instead of producing a deadlocking or unverifiable
  Actor;
- lowers the Go AST plus the directive comments (`//sofa:actor`, `//sofa:rpc`, `//tla:model_set`,
  `//tla:bound`, `//tla:rpc`) into a strongly typed, transport-free intermediate representation
  **`ActorSpecIR`**, so `125` and `126` never touch `go/types` at all;
- exposes `cmd/sofa-spec-gen --spec <file> --check` as the CI entry point.

## 2. User stories

- **US1 — Spec authors get precise, early rejections**: as a spec author I run
  `sofa-spec-gen --spec x_spec.go --check` and receive `x_spec.go:42:3: [SPEC004] ...` instead of
  discovering at runtime that my Effects cut point deadlocks `daprd`.
- **US2 — Backends are type-system free**: as the Go/TLA+ backend author I consume `ActorSpecIR`
  plus `ExprIR.GoString()` and never re-derive parameter roles, `tla:"..."` tags or enum coverage
  sets.
- **US3 — Method names are never mechanically derived**: as a spec author I bind
  `OnWorkerDead` to `method=OnWorkerDead` and `OnEnqueueCandidate` to
  `method=EnqueueCandidate` through the directive, and the frontend never strips an `On` prefix.
- **US4 — Model-only bounds stay model-only**: as a formal-verification engineer I annotate
  `//tla:bound MaxQueue = 4` and I am guaranteed the executable Go never references that name in a
  guard, so production thresholds can never inherit a model constant.

## 3. Functional requirements

- **FR-001** `internal/specgen` declares `packageLoadMode` as exactly
  `packages.NeedName | NeedFiles | NeedCompiledGoFiles | NeedImports | NeedTypes | NeedTypesSizes |
  NeedSyntax | NeedTypesInfo`, and every `packages.Config` built by the frontend sets `Dir` to the
  directory of the resolved spec file (so relative test paths such as
  `testdata/valid/spec.go` load). A non-empty `pkg.Errors` aborts with the first formatted Go
  compile error.
- **FR-002** `ParseFile(path) (*ActorSpecIR, error)` performs load + lower without validation;
  `Check(path) (*ActorSpecIR, []Issue, error)` performs load + lower + `[SPEC001]`–`[SPEC007]`. An
  `error` is only for unloadable/unparsable specs; rule violations are `[]Issue`.
- **FR-003** Directive grammar is frozen:
  - `//sofa:actor name=<Actor> type=<go-type> package=<pkg> domain_type=<go-type>`
  - `//sofa:rpc method=<Exported> req=<GoType> resp=<GoType> [coalesced_resp=<Helper>] [retry_reminder=<RemName>]`
  - `//tla:model_set <Name> = {a, b, c}`
  - `//tla:bound <Name> = <PositiveInt>`
  - `//tla:rpc target=<ActorName>.<Method>` (on an `Effects` interface method, consumed by
    `[SPEC006]`).
  Each comment in a comment group is scanned independently, so directives stacked on consecutive
  lines are all discovered.
- **FR-004** `paramRole` classifies parameters with `types.Implements` against the frozen
  `actorspec.Domain` / `actorspec.Effects` marker interfaces — never by parameter name — and
  tolerates pointer receivers (`*actorspec.Ctx`). Roles are `ctx`, `ctrl`, `domain`, `effects`,
  `request`.
- **FR-005** Action discovery: a top-level function is an action iff it carries `//sofa:rpc` or its
  name starts with `On`/`Query_`. An `On*`/`Query_*` function **without** `//sofa:rpc` is a parse
  error (the exported method name can never be guessed from the Go identifier). Every other
  `s *Ctx` helper function is skipped; `Inv_*` / `Live_*` become `Invariants` / `Liveness`
  predicates.
- **FR-006** `splitTLATag(raw) (map[string]string, error)` splits a `tla:"..."` struct tag on commas
  only at `{}` / `[]` nesting depth `0`, so `tla:"name=Leases, elem={Lease}, live=1"` yields three
  correct keys. `CtrlFieldIR.TLATag` keeps the raw tag and `TLAAttrs` the parsed map.
- **FR-007 [SPEC001]** Restricted AST nodes: `*ast.ForStmt`, `*ast.GoStmt`, `*ast.DeferStmt`,
  `*ast.FuncLit`, `*ast.SendStmt`, `*ast.SelectStmt` and any `*ast.BranchStmt` are rejected. A
  `*ast.RangeStmt` is allowed only directly over `ctrl.<MapField>` / `ctrl.<SeqField>`, only one
  level deep, and only when its body contains no `Effects` call (pure helpers, `ctrl` container
  writes and `s.Emit` remain legal).
- **FR-008 [SPEC002]** Every `s.Require(...)` must be a top-level statement of the action and must
  precede every state mutation, `Domain` call and `Effects` call; `s.BranchRequire(...)` is allowed
  only as the first statement of a `switch` case clause.
- **FR-009 [SPEC003]** `switch actorspec.Eval[TOut](...)` must cover **100 %** of the enum constants
  of the named `TOut` type declared in the spec package, and `default:` is forbidden. The switch tag
  is resolved through a preceding single-value assignment (`outcome := actorspec.Eval[T](...)`), and
  the `TOut` name is verified against `types.Uses` so an ident of the same spelling from another
  package cannot satisfy the rule.
- **FR-010 [SPEC004]** If an action keeps doing state work after the first `Effects` cut point ends
  (reads/writes `ctrl`, calls `Domain`, calls a second `Effects`, or schedules a reminder), then
  `s.SingleFlight()` must be the **literal first statement** of the action. A lone trailing
  `Effects` call with no following state work is allowed without `s.SingleFlight()`.
- **FR-011 [SPEC005]** A local variable assigned from `ctrl.<Field>` before a cut point is a *tainted
  snapshot*; referencing it after crossing an `Effects` cut point is rejected. The only exemption is
  an RHS explicitly wrapped in `actorspec.PinID(...)` (immutable business key). Locals derived from
  other tainted locals stay tainted.
- **FR-012 [SPEC006]** An `Effects` interface method whose `//tla:rpc target=<Actor>.<Method>`
  names the owning actor, called inside a `SingleFlight` action, is rejected with the frozen
  message:
  `[SPEC006] Effects method %q targets the owning actor %q synchronously inside SingleFlight, which deadlocks non-reentrant daprd turn locks; use s.WakeSelf instead`.
- **FR-013 [SPEC007]** Any identifier matching a declared `//tla:bound` name, or any identifier whose
  name starts with `MaxEpoch` / `MaxNonce` / `MaxDrainEpoch` / `MaxQueue`, appearing in an
  `s.Require` / `s.BranchRequire` / `if` expression is rejected with the frozen message:
  `[SPEC007] model bound %q must only appear in struct tla tags or //tla:bound directives, never in executable Go guards`.
- **FR-014** `Issue{File, Line, Column, Code, Message}` renders through the frozen
  `%s:%d:%d: [SPEC00X] <message>` format in both `String()` and `Error()`; findings are deduplicated
  and sorted by file, line, column, code so CLI output is deterministic.
- **FR-015** `cmd/sofa-spec-gen` exposes a testable `run(args, stdout, stderr) int`: `--spec` is
  required (`2` on usage error), `--check` prints every issue to stderr and exits `1`, a clean spec
  prints a one-line IR summary to stdout and exits `0`. `--go-out`, `--tla-out` and `--compose` are
  reserved and fail closed with exit `2` so no backend can be silently assumed.
- **FR-016** No file under `internal/actor/`, `internal/server/`, `internal/protocol/`,
  `internal/actorspec/` or `cmd/sofa/` is modified; `internal/specgen` is imported by
  `cmd/sofa-spec-gen` only, and `contracts/actors` / `internal/actorspec` are never imported from
  `cmd/sofa`, `internal/server` or `internal/actor/*`.

## 4. Out of scope

- Emitting production Go (`*_actor.gen.go`) — slice `125`.
- Emitting TLA+ / `.cfg` and the containerized TLC runner — slice `126`.
- Migrating `MergeActor` / `ProcessRegistryActor` — slices `127`–`129`.
- Any Stage 7 Track A (`082`–`093`) IM gateway type.

## 5. Known deviation to record

`docs/stage9/127-merge-actor-spec-and-migration.md` sketches a `MergeActor` action that calls
`s.Require(...)` *after* a lock-free `Effects` cleanup. Slice `124` mandates that `s.Require`
precede **all** `Domain`/`Effects` work (`[SPEC002]`). This slice implements `124` strictly — the
rule is not relaxed; slice `127`'s prose ordering is the deviation and must be rewritten when
`127` lands, because a `Require` that runs after side effects can never be a guard.

## 6. Success criteria

- `gofmt -w ./internal/specgen ./cmd/sofa-spec-gen` produces no diff.
- `go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...` is clean.
- `go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1` passes, including the six
  blueprint-mandated tests.
- `go test ./... -count=1` and `go run ./scripts/check-go-quality.go` pass.
- `internal/specgen/testdata/valid/spec.go` yields **zero** issues and a fully populated
  `ActorSpecIR`.
