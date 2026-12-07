# Plan — 125 `internal/specgen` idiomatic Go codegen backend

**Input**: `specs/125-specgen-idiomatic-go-codegen/spec.md`
**Blueprint**: `docs/stage9/125-specgen-idiomatic-go-codegen.md`
**Depends on**: `internal/specgen` frontend (slice 124) and `internal/actorrt` (slice 123)

## 1. Approach

The backend is a *renderer*, not an interpreter: `GenerateGo` walks the `ActorSpecIR` and writes two
concrete Go files, then hands them to `go/format.Source`. It never inspects `go/types` for output.
Because a renderer's bugs only appear as *generated* compile errors, the test strategy is a
**dynamic compile-and-run loop** rather than string assertions:

1. generate both files for a golden fixture spec,
2. write them plus a hand-written `harness.go` into a temporary module-internal directory,
3. `go build` the directory as a real `main` package,
4. execute one scenario per test as a subprocess and assert on its exit status and stdout.

That way every defect — a missing declaration, wrong generic inference, a stale snapshot, a lost
write — is caught by the Go compiler or by observable actor behaviour, exactly as a migrated Actor
would experience it.

## 2. Artifacts

| Operation | Path | Package | Responsibility |
| :-- | :--- | :--- | :--- |
| Create | `internal/specgen/gen_go.go` | `specgen` | `GenerateGo`, interface file, actor file, the `goActorGen` renderer |
| Create | `internal/specgen/gen_go_test.go` | `specgen_test` | dynamic compile + run harness, the four mandated scenarios |
| Create | `internal/specgen/testdata/ticketactor/spec.go` | `ticketactor` | finding-free golden fixture: 100-run map/set churn, branch firewall, single-flight head advance |
| Modify | `internal/specgen/ir.go` | `specgen` | `ExprKeyValue` so keyed composite literals survive lowering |
| Modify | `internal/specgen/parser.go` | `specgen` | lower `*ast.KeyValueExpr` |
| Modify | `cmd/sofa-spec-gen/main.go` | `main` | implement `--go-out <dir>` |
| Modify | `cmd/sofa-spec-gen/main_test.go` | `main` | replace the `slice 125` fail-closed expectation with write + empty-dir cases |

The golden fixture is a full spec, not a toy: it must pass `[SPEC001]`–`[SPEC007]` unchanged, so it
doubles as the frontend's end-to-end proof. Fixtures live under `testdata/`, which Go tooling ignores
for `./...`, and the dynamic harness writes only to `testdata/_gentmpXXXX` (leading underscore), so the
repository's build graph never sees generated code.

## 3. Renderer design

`goActorGen` is a tiny emitting DSL: `linef(indent, format, args...)` plus explicit `depth`
bookkeeping, with per-action state (`ctrlName`, `domName`, `fxName`, cut counter, written-field set)
and per-file "used feature" flags (`usePrev`, `useNext`, `useDom`, `useOutbox`, `useDirty`, `useSM`).
Declarations are emitted only for the flags a rendered body actually raised, so an action never
declares an unused variable (Go would reject it) and never misses a needed one.

Two structural decisions drive correctness:

* **Rooted reads.** `renderExpr(e, ctrlVar)` rewrites a `ctrl.<Field>` selector to `prevCtrl.<Field>`
  for scalars, and to `nextCtrl.<Field>` when the field is a container **or** has already been written
  in this turn (`readsFromNext`). Writes always bind `nextCtrl` and truncate a leading `&`. This is the
  blueprint's §3.3 chain-accumulation rule expressed as one function, and it is what makes two
  consecutive `MapSet`s accumulate instead of overwrite.
* **Cut points as a closed sequence.** `emitSaveIfDirty` → unlock → slow call → `emitReload` is the
  only way the renderer leaves the lock, so every call site (`StageEffectsCall`, bare or hoisted;
  `renderWakeSelf`; `renderReminder`) shares the same ordering and the same re-seed of
  `prevCtrl`/`nextCtrl`/`nextDom`/`nextOutbox`/`dirty`/written-field tracking.

SingleFlight actions are rendered twice: a public guard + `for` loop (the blueprint §3.4 template
verbatim) and a `run<Method>Once` body. `WakeSelf` inside the body sets `sfWake_<Method>` under
`sfMu` so the loop re-runs in the *same* stack frame, which is what makes "release `t1`, immediately
dispatch `t2`" true without a nested turn.

## 4. Execution phases

### Phase 1 — Red

1. Author `internal/specgen/testdata/ticketactor/spec.go` (finding-free) plus the harness source:
   payload types, a `fakeDomain` whose `Classify` can be forced to lie, a `fakeEffects` that can block
   inside `ClaimSlot`, and four scenarios.
2. Author `gen_go_test.go` with the four blueprint-mandated tests plus the source-inspection test.
3. Add a `GenerateGo` stub returning `not implemented`, run the suite, and capture the failure as the
   first Red.
4. Add the IR/parser gap (`ExprKeyValue`) test-first: the fixture's keyed literals must round-trip.

### Phase 2 — Green

1. Implement `GenerateGo`: options, validation, filename derivation, header, import scan, `format.Source`.
2. Implement the interface file: struct + tags, `default<Ctrl>()`, enums, `Logic` / `Effects` interfaces.
3. Implement the actor file: struct, `Type()`, helpers (`clone`, `loadEnvelope`, `saveEnvelope`,
   `flushOutbox`, `publishWake`, `armReminder`, `cancelReminder`), constructor, coalesced helpers, and
   one renderer per stage kind.
4. Wire `cmd/sofa-spec-gen --go-out`.
5. Iterate the dynamic harness until all five tests are green.

### Phase 3 — Refactor

Fix what the Red→Green loop exposed (see `tasks.md` T020–T028) without widening the slice: argument
extraction for chained container primitives, dependency flags for the save/cut helpers, coalesced
helper synthesis, and the container-vs-scalar read rule that turned a stale-snapshot wake bug into a
green single-flight test.

### Phase 4 — Verify

`gofmt`, `go vet`, `go test -race ./internal/specgen/... ./cmd/sofa-spec-gen/...`, `go test ./...`,
`go run ./scripts/check-go-quality.go`, then the guardrail audit and `summary.md`.

## 5. Risks and mitigations

| Risk | Mitigation |
| :-- | :--- |
| Generated code that compiles but deadlocks (`turnMu` held across a slow call) | cut points are emitted by one helper trio only; SC-003 blocks inside `ClaimSlot` and asserts a concurrent `Cancel` lands |
| Silent overwrite of a sequential container write | `readsFromNext` + chained `nextCtrl.X = actorrt.X(nextCtrl.X, ...)`; SC-001 churns 100 runs |
| Unused-variable compile break in the generated file | declarations are emitted from rendered-body flags, never guessed |
| Unused or missing import | content scan (`goQualifierUsed`) over the rendered body |
| Stale snapshot after a reload | `emitReload` re-seeds every declared variable and clears the written-field set |
| Renderer silently skipping a construct | `unsupported()` returns a positioned error naming the action, stage and spec line |
| Nondeterministic `Outbox` order | every map range goes through `actorrt.SortedKeys`; SC-001 asserts byte-identical order |

## 6. Guardrails honoured

No file under `internal/actor/*` (the other six Actors), `internal/server`, `internal/protocol` or
`contracts/actors` is modified; no `//go:build formal` file is added; `internal/specgen` remains
imported by `cmd/sofa-spec-gen` only; no generated `*.gen.go` / `*.tla` / `*.cfg` file is hand-edited
(all outputs of this slice are produced by the generator inside a temporary directory).
