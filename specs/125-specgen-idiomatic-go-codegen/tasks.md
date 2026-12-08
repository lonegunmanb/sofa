# Tasks — 125 `internal/specgen` idiomatic Go codegen backend

Strict Red → Green → Refactor. Tests are never optional: every story lists failing test tasks before
implementation tasks. All tasks below are complete.

## Phase 1 — Red: prove the backend has no implementation

- [x] T001 Create the golden fixture `internal/specgen/testdata/ticketactor/spec.go` as a real, finding-free Go package: `//sofa:actor`, `//tla:model_set`, `//tla:bound MaxAttempts = 3`, payload types, `TicketCtrl` with `tla`/`json` tags, the `TicketOutcome` enum, `TicketLogic` (`Classify`) and `TicketEffects` (`ClaimSlot`, `ReleaseSlot`), six actions (`OnEnqueue`, `OnWorkerDead`, `OnTryDispatch` with `coalesced_resp`, `OnCancel`, `OnProbe`, `Query_GetState`) and `Inv_QueueBounded`.
- [x] T002 Author the embedded harness (`harnessSource`): payload construction, `fakeDomain` with a forceable `Classify`, `fakeEffects` with a blockable `ClaimSlot` and claim/release recording, `actorrt.NewMemHarness`, and helpers `failf`/`chk`/`newActor`/`envelope`.
- [x] T003 Write `TestGenGo_MultipleMapSetAndBoundedRangeSortedOrder`: many `MapSet`s in one branch plus a `for k, v := range ctrl.Tickets` body, 100 repeated runs, assert every field landed and the `Outbox` order is byte-identical across all runs.
- [x] T004 Write `TestGenGo_BranchRequireFirewallBlocksBuggyDomain`: a domain that lies about its outcome, assert `actorrt.ErrBranchContractViolation` and that the state manager holds no residue.
- [x] T005 Write `TestGenGo_SingleFlightCoalescedRespAndCancelHeadAdvancesNextTicket`: `t1`, `t2` enqueued; block inside `ClaimSlot("t1")`; re-entrant `TryDispatch` must return `Dispatched == true`; a concurrent `Cancel(t1)`; then release and assert the same frame claims `t2` (`InFlight == "t2"`, `Queue` empty, `released == [t1]`, `claimed == [t1 t2]`, Domain called twice).
- [x] T006 Write `TestGenGo_PreservesOnWorkerDeadMethodNameAndPointerSignatures`: reflection over the generated actor proves `actor.ServerContext` conformance, `req *Req` / `resp *Resp` pointer signatures, and an untouched `OnWorkerDead` name.
- [x] T007 Write `TestGenGo_GeneratedSourceIsReflectionFreeAndIdiomatic`: assert the `DO NOT EDIT` header, the exact `for _, ticketID := range actorrt.SortedKeys(prevCtrl.Tickets) {` line, and the absence of `reflect`, `map[string]func` and `internal/actorspec`.
- [x] T008 Run the suite against a `GenerateGo` stub and capture the first Red.

RED evidence:

```
# RED 1 (no symbol at all)
internal/specgen/gen_go_test.go:212:12: undefined: specgen.GenerateGo
FAIL    github.com/lonegunmanb/sofa/internal/specgen [build failed]

# RED 2 (stub returns an error, the harness cannot be built)
--- FAIL: TestGenGo_MultipleMapSetAndBoundedRangeSortedOrder
    gen_go_test.go:441: generated harness build failed: specgen.GenerateGo: not implemented
```

## Phase 2 — Green: implement the backend

- [x] T009 Implement `GenerateGo`, `GoGenOptions{Package, Imports}`, `GoIfaceFileName`, `goActorFileName` (`snakeCase` on `ActorType − "Actor"`), the `DO NOT EDIT` header and `goFormat` (wrap `format.Source`, return the parser error with the file name).
- [x] T010 Implement `genGoIfaceFile`: `<Ctrl>` with re-emitted `tla:"..."`/`json:"..."` tags, `default<Ctrl>()` seeding maps/slices, spec-local enums, `<Domain>Logic` (`IsActorDomainLogic()`), `<Effects>` (`IsActorEffects()`), and `goMethodSignature` (positional `p0..pN` names). *(Superseded for `Domain` by T035: the production boundary replaces the DSL signature.)*
- [x] T011 Implement the actor struct, `var _ actor.ServerContext = (*<ActorType>)(nil)`, `New<ActorType>`, `Type()`, and per-SingleFlight `sfMu`/`sfRunning_*`/`sfWake_*` fields.
- [x] T012 Implement the helpers: `clone<Ctrl>` (maps/slices clone), `loadEnvelope`, `saveEnvelope`, `flushOutbox`, `publishWake`, `armReminder`, `cancelReminder` — each nil-guarded, declarations emitted only from rendered-body flags.
- [x] T013 Implement every stage renderer: assign (plain, declared, inc/dec), container write, guard, emit, wake-self, reminder, effects call, if, switch, range, return, block.
- [x] T014 Implement `renderExpr` with root rewriting (`ctrl.X` → `prevCtrl.X` / `nextCtrl.X`, `&ctrl.X` → `nextCtrl.X`), `actorspec.PinID`/`Eval` erasure, `actorrt.*` container mapping, keyed composite literals, and `readsFromNext` (container-typed or already-written field).
- [x] T015 Implement `emitCut`/`emitSaveIfDirty`/`emitReload` and `hoistEffects` so every slow boundary call happens outside `turnMu` and every cut re-seeds all locals.
- [x] T016 Implement the SingleFlight public method (blueprint §3.4 loop verbatim) plus `run<Method>Once`.
- [x] T017 Implement `renderCoalescedHelpers` / `acceptedResponse` / `firstBoolField`: synthesize `coalesced<Method>Resp()` returning the declared response's single `bool` field as `true` (`&DispatchResponse{Dispatched: true}`), unless the spec declares the function itself.
- [x] T018 Implement `goImportBlock`/`goQualifierUsed`: emit only referenced qualifiers, stdlib group before module group.
- [x] T019 Wire `cmd/sofa-spec-gen --go-out <dir>` (`writeGoBackend`): reject an empty directory, `MkdirAll`, write sorted filenames with `0644`, print `wrote <path>`, and keep `--check` write-free; drop `--go-out` from the reserved-flag table and add the write + empty-dir CLI subtests.

## Phase 3 — Refactor: fix what the RED→GREEN loop exposed

- [x] T020 `containerOpArgs`: a chained primitive arrives either as a classified `StageIR.Call` or as one `ExprIR` call value; taking `stage.Values` directly double-wrapped the call (`SeqAppend(nextCtrl.Queue, SeqAppend(nextCtrl.Queue, id))`, which broke generic inference with `type []string ... does not match inferred type string for T`).
- [x] T021 Dependency flags: `emitSaveIfDirty` now raises `useSM`/`useNext`/`useDom`/`useOutbox`, so an action whose stages end in a `switch` with returning cases still declares `sm` and `nextDom` (previously `undefined: sm`, `undefined: nextDom`).
- [x] T022 `ExprKeyValue` in `ir.go` + `*ast.KeyValueExpr` lowering in `parser.go`: keyed literals (`Ticket{ID: ..., Worker: ...}`, `&DispatchResponse{Dispatched: true}`) previously lost their keys.
- [x] T023 `readsFromNext`: container reads must observe the working copy. Binding every read to `prevCtrl` made `if len(ctrl.Queue) > 0` inspect the pre-removal snapshot, so the actor re-woke itself for the ticket it had just dispatched and the follow-up turn tripped `ErrGuardRejected` (observed as `dispatch err: actorrt: precondition guard rejected`).
- [x] T024 `commit` order: `emitSaveIfDirty` must precede the unlock at every cut, including the `WakeSelf` and reminder sites, so a pending mutation is never lost across the boundary.
- [x] T025 `nextWritten` reset in `emitReload` and per action, so a stale "already wrote this field" hint cannot steer a read to a snapshot that was just replaced.
- [x] T026 Remove the temporary IR dump tool (`internal/specgen/_probe`) and the `SOFA_KEEP_HARNESS` debug hook; delete every `testdata/_gentmp*` leftover.
- [x] T027 `unsupported()` returns a positioned error (`method`, `line`) for any stage or arity the backend cannot render, instead of emitting nothing.
- [x] T028 `gofmt -w ./internal/specgen ./cmd/sofa-spec-gen` and `go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...` — clean.

## Phase 4 — Verify

- [x] T029 `go test -v ./internal/specgen/ -run TestGenGo -count=1` — 5/5 pass.
- [x] T030 `go test -race ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1` — clean (the concurrency scenarios are race-checked).
- [x] T031 `go test ./... -count=1` — whole repository green (`internal/specgen 19.4s`, every other package `ok`).
- [x] T032 `go run ./scripts/check-go-quality.go` — clean.
- [x] T033 Guardrail audit: no file under `internal/actor/*`, `internal/server`, `internal/protocol`, `internal/actorspec` or `contracts/actors` modified; no hand-edited `*.gen.go`/`*.tla`/`*.cfg`; no `//go:build formal` file in this slice; `internal/specgen` is imported by `cmd/sofa-spec-gen` only.
- [x] T034 Write `/.sofa/artifacts/summary.md`.

## Phase 5 — QC rework round 1 (eight accepted blockers)

- [x] T035 (QC-001) Generate the *production* `Domain` boundary instead of copying the DSL signature: `goDomainProdSignature` synthesises `M(ctrl <Ctrl>, dom <Dom>, req <Req>) (<Dom>, [<Out>,] <Resp>, error)` and `Query<M>(ctrl, dom, req) (<Resp>, error)` from the call sites (`goDomainProdSigs`/`goWalkDomainCalls`); `renderDomainMutation` emits `actorrt.CloneDomain(nextDom)` → `a.logic.<M>(prevCtrl, clone, req)` → `emitReload` → `nextDom = sfDomN; dirty = true`; `renderDomainQueryTurn` clones and returns `a.logic.Query<M>(env0.Control, domIn, req)` without persisting. Removed the local `clone<Dom>` helper in favour of the shipped `actorrt.CloneDomain`. Errors propagate with the zero response and without a second `turnMu.Unlock()`.
- [x] T036 (QC-001 tests) New `domain_boundary` scenario proving (a) successful domain persistence across a turn, (b) deep-copy isolation on a rejected branch (process-global clone counter + committed envelope unchanged), (c) query non-persistence, (d) `Domain` error propagation.
- [x] T037 (QC-002) Preserve qualifier → import-path metadata: `ActorSpecIR.Imports` + `parser.collectImports`, merged by `goMergedImports`, validated by `goCheckSpecQualifiers` (positioned, fail-closed error when a spec type's qualifier has no path) and content-scanned for **both** outputs by `goImportBlock`.
- [x] T038 (QC-002 tests) New `internal/specgen/testdata/qualifiedactor` fixture (qualified `time.Time` control field, `time.Duration` Effects parameter, `*protocol.OutboxEnvelope` pointer RPC response, `Query_Peek` → `Project` qualified `Domain` signature) + `TestGenGo_QualifiedTypesResolveSpecImports`, which generates and *compiles* the package.
- [x] T039 (QC-003) Lower `Effects` at the evaluation site: `effectsArity`/`directEffectsCall` keep multi-result arity (`sfTmpN_0, sfTmpN_1 := ...`, `_, _ = ...`), `hoistMultiResult` gives each nested call its own cut point, `prepareBool` lowers `&&`/`||` operands inside the guard so a short-circuited effect never runs, and container writes plus `Emit`/`WakeSelf`/reminder arguments route through `prepareExpr`.
- [x] T040 (QC-003 tests) New `gate` scenario: short-circuited `&&` effect count is 0, open gate runs each effect once with the dirty write saved before the cut, a multi-result `TryClaim` error is handled, and `FailNextSave` propagates without committing.
- [x] T041 (QC-004) `StageIncDec` reads the real IR shape (`StageIR.Expr` + `StageIR.Operator`, normalised to `++`/`--`) and emits `dirty = true`; `renderRange` binds index/value for sequences (blank-normalised) and `SortedKeys` + key/value for maps instead of dropping a binding.
- [x] T042 (QC-004 tests) New `tick` scenario (`ctrl.Epoch++` persisted per turn, only the envelope key written) and the `sweep` scenario (`for idx, ticketID := range`, `for _, ticketID := range`, `for ticketID, _ := range` all compile and run).
- [x] T043 (QC-005) `goZeroValue`/`zeroResp()` make every generated error path return the correct zero for pointer **and** value responses; verified by compiling the emitted package in the CLI positive regression.
- [x] T044 (QC-006) `branch_firewall` scenario rewritten: the harness injects observable staged state into the real `actorrt.MemStateManager`, asserts `BranchRequire` discards it (`ErrBranchContractViolation` + `Flush`), and asserts a plain `Require` rejection does **not** flush staged state. Mutation-checked by deleting `sm.Flush(ctx)` (scenario fails). Summary wording corrected.
- [x] T045 (QC-007) New `wake_self_only` scenario (no re-entrant call: only the `WakeSelf` flag write can dispatch the second item) and `no_wake_no_redispatch` negative control (flag suppressed ⇒ exactly one iteration); `buildGeneratedHarness` appends `-race` when the parent test is race-instrumented (`race_on_test.go` / `race_off_test.go` + `TestGenGo_GeneratedHarnessMatchesRaceInstrumentation`), so the generated actor and the scenario subprocess are really race-checked.
- [x] T046 (QC-008) `writeGoBackend` validates `supplied && dir == ""` **before** the `--check` shortcut, and no file is written on findings; CLI table extended with `--check --go-out=` (exit 2), `--check --go-out <dir>` (exit 0, directory untouched) and a findings-with-`--go-out` case (exit 1, directory empty).
- [x] T047 Re-verify after the rework: `gofmt -l`, `go vet ./...`, `go test ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1`, `go test -race ./internal/specgen/... -count=1`, `go test ./... -count=1`, `go run ./scripts/check-go-quality.go` — all clean.

## Verification log

```
$ gofmt -l ./internal/specgen ./cmd/sofa-spec-gen
(clean)

$ go vet ./...
(clean)

$ go test -v ./internal/specgen/ -run TestGenGo -count=1
--- PASS: TestGenGo_GeneratedHarnessMatchesRaceInstrumentation
--- PASS: TestGenGo_MultipleMapSetAndBoundedRangeSortedOrder
--- PASS: TestGenGo_BranchRequireFirewallBlocksBuggyDomain
--- PASS: TestGenGo_SingleFlightCoalescedRespAndCancelHeadAdvancesNextTicket
--- PASS: TestGenGo_RootedCounterUpdateIsPersisted
--- PASS: TestGenGo_IncDecAndBoundedMultiBindingRange
--- PASS: TestGenGo_EffectsLoweringPreservesArityShortCircuitAndCutOrder
--- PASS: TestGenGo_DomainProductionBoundaryPersistsIsolatesAndPropagates
--- PASS: TestGenGo_WakeSelfAloneDrivesTheSecondIteration
--- PASS: TestGenGo_TurnWithoutWakeSelfNeverRedispatches
--- PASS: TestGenGo_PreservesOnWorkerDeadMethodNameAndPointerSignatures
--- PASS: TestGenGo_GeneratedSourceIsReflectionFreeAndIdiomatic
--- PASS: TestGenGo_QualifiedTypesResolveSpecImports
ok      github.com/lonegunmanb/sofa/internal/specgen

$ go test ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
ok      github.com/lonegunmanb/sofa/internal/specgen
ok      github.com/lonegunmanb/sofa/cmd/sofa-spec-gen

$ go test -race ./internal/specgen/... -count=1
ok      github.com/lonegunmanb/sofa/internal/specgen
(the generated harness is built with `-race` in this configuration; the concurrency,
coalescing, WakeSelf and race-parity scenarios run under the race detector)

$ go test ./... -count=1
ok      (whole repository, every package)

$ go run ./scripts/check-go-quality.go
(clean, exit 0)
```

### Mutation checks performed on the new coverage (each one turns the named scenario red)

| mutation | failing scenario |
| :-- | :--- |
| delete `sm.Flush(ctx)` from the `BranchRequire` path | `branch_firewall` |
| delete the `sfWake_<Method>` write in the `WakeSelf` cut | `wake_self_only` |
| delete `nextDom = sfDomN` | `domain_boundary` |
| delete the `actorrt.CloneDomain` call | `domain_boundary` (clone counter drops) |
| drop the `dirty = true` write after `ctrl.Epoch++` | `tick` |
| hoist an `&&` operand out of the short-circuit guard | `gate` |
| emit `sfTmp := a.fx.<M>()` for a two-result call | `gate` compile + run |
