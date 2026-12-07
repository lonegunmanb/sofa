# Tasks — 124 `internal/specgen` AST frontend, restricted-syntax validator & `ActorSpecIR`

Strict Red → Green → Refactor. Tests are never optional; every story lists failing test tasks before
implementation tasks. All tasks below are complete.

## Phase 1 — Red: prove each rule has no implementation

- [x] T001 Write `TestParser_ValidDirectivesBoundedRangeAndSingleFlight` in `internal/specgen/parser_validate_test.go`: assert the `//sofa:actor` identity, `//tla:bound MaxEpoch = 2`, `//tla:model_set Tickets = {t1, t2}`, a bracket-aware `tla:"name=Leases, elem={Lease}, live=1"` tag split into three keys, `OnWorkerDead → method=OnWorkerDead` (the `On` prefix preserved), `OnEnqueueCandidate → method=EnqueueCandidate`, the `coalesced_resp` binding, and a single-level `for k, v := range ctrl.Leases` lowered to `RangeStmtIR{Kind:"map", Container:"Leases"}`.
- [x] T002 Write `TestValidate_InfiniteLoopAndNestedRangeRejected`: `for {}` and a nested `range` must both report `[SPEC001]`.
- [x] T003 Write `TestValidate_NonExhaustiveOutcomeSwitchRejected`: a switch missing an enum constant, and a switch with `default:`, must report `[SPEC003]` with the missing constant named.
- [x] T004 Write `TestValidate_MidEffectsWithoutSingleFlightAndStaleSnapshotRejected`: state work after the `Effects` cut point without `s.SingleFlight()` reports `[SPEC004]`; a `ctrl` snapshot referenced after the cut point reports `[SPEC005]`; the same snapshot wrapped in `actorspec.PinID(...)` must **not** report.
- [x] T005 Write `TestValidate_SelfCallbackEffectRejected`: an `Effects` method whose `//tla:rpc target=MergeActor.X` names the owning actor reports `[SPEC006]` with the frozen message.
- [x] T006 Write `TestValidate_ModelBoundInGuardRejected`: `s.BranchRequire` referencing `MaxQueue` reports `[SPEC007]` with the frozen message.
- [x] T007 Write `TestValidate_RequirePositionRejected` (`[SPEC002]`), `TestValidate_ValidFixtureIsFindingFree`, `TestParser_ActionWithoutRPCBindingRejected` (error path) and `TestIssue_StringFormatIsFrozen`.
- [x] T008 Build the fixtures as real Go packages under `internal/specgen/testdata/`: `valid`, `invalid_for`, `invalid_nested_range`, `invalid_nonexhaustive`, `invalid_default_case`, `invalid_effects_no_singleflight`, `invalid_stale_snapshot`, `invalid_self_callback`, `invalid_bound_guard`, `invalid_require_position`.
- [x] T009 Run the suite and confirm it does not compile, because `internal/specgen` has no parser, IR or validator yet.

RED evidence captured:

```
# before the frontend existed
internal/specgen/parser_validate_test.go:25:12: undefined: specgen.ParseFile
internal/specgen/parser_validate_test.go:41:12: undefined: specgen.Validate
FAIL    github.com/lonegunmanb/sofa/internal/specgen [build failed]

# after the first (name-based) parser, before the go/types fixes
--- FAIL: TestValidate_ModelBoundInGuardRejected
    expected a SPEC007 finding, got none
--- FAIL: TestValidate_NonExhaustiveOutcomeSwitchRejected
    expected a SPEC003 finding, got none
--- FAIL: TestParser_ValidDirectivesBoundedRangeAndSingleFlight
    expected 2 RPC bindings, got 1   # second stacked //sofa:rpc was swallowed
```

## Phase 2 — Green: implement the frontend

- [x] T010 Create `internal/specgen/ir.go`: `ExprKind`/`ExprIR` (+`GoString()`), `ModelSetIR`, `ModelBoundIR`, `RPCBindingIR`, `CtrlFieldIR`, `ParamIR` + `RoleCtx`/`RoleCtrl`/`RoleDomain`/`RoleEffects`/`RoleRequest`, `MethodSignatureIR` (with `TargetActor`/`TargetMethod`), `CallIR`, `GuardIR`, `AssignIR`, `ReturnIR`, `SwitchIR`/`CaseIR`, `RangeStmtIR`, `StageKind` + `StageIR`, container op constants, `ActionIR`, `PredicateIR`, `ActorSpecIR` (+`Action`/`Bound`/`CtrlField`).
- [x] T011 Create `internal/specgen/parser.go`: freeze `packageLoadMode` to the blueprint's eight `packages.Need*` bits, resolve the spec path, load with `Config.Dir` = the spec's directory, and abort on the first `pkg.Errors` entry.
- [x] T012 Implement directive scanning (`//sofa:actor`, `//sofa:rpc`, `//tla:model_set`, `//tla:bound`, `//tla:rpc`) with per-comment granularity, so stacked directives on consecutive lines are all discovered.
- [x] T013 Implement `splitTLATag(raw) (map[string]string, error)` with `{}`/`[]` depth tracking, splitting on commas only at depth `0`.
- [x] T014 Implement `paramRole` with `types.Implements` against the `actorspec.Domain` / `actorspec.Effects` marker interfaces, unwrapping `*types.Pointer` first so `*actorspec.Ctx` and `*Ctrl` classify correctly.
- [x] T015 Implement `collectCtrlFields`, `collectInterfaces` (incl. embedded interfaces and `//tla:rpc target=` capture), `collectActions`/`actionBinding`, and `collectPredicates` (`Inv_*`/`Live_*`).
- [x] T016 Implement statement lowering: `parseBlock`, `parseStmt`, `parseAssign`, `parseSwitch`, `parseRange`, `parseCallStmt`, plus `containerField`/`containerOp` mapping `actorspec.SetAdd` → `OpSetAdd`, `SetDel` → `OpSetDel`, `MapSet` → `OpMapSet`, `SeqAppend` → `OpSeqAppend`, `SeqPrepend` → `OpSeqPrepend`, `SeqRemove` → `OpSeqRemove`.
- [x] T017 Create `internal/specgen/validate.go`: `Issue` with the frozen `%s:%d:%d: [SPEC00X] <message>` rendering in `String()`/`Error()`, `Validate(ir) []Issue`, and `[SPEC001]`–`[SPEC007]` with `dedupeAndSort`.
- [x] T018 `[SPEC001]`: reject `*ast.ForStmt`, `GoStmt`, `DeferStmt`, `FuncLit`, `SendStmt`, `SelectStmt` and every `BranchStmt`; allow exactly one `range` level over `ctrl.<map|slice|array>` and reject `Effects` calls inside the body.
- [x] T019 `[SPEC002]`: require `s.Require` to be top-level and earlier than every `Domain`/`Effects` call and every `ctrl` mutation; allow `s.BranchRequire` only as the first statement of a `switch` case.
- [x] T020 `[SPEC003]`: reject `default:` and any missing enum constant of the switch's `TOut` type, naming the missing constants in sorted order.
- [x] T021 `[SPEC004]`: a cut point is the span of an `Effects` call; any state work after the last cut end requires `s.SingleFlight()` as the literal first statement, while a trailing lock-free `Effects` tail call stays legal.
- [x] T022 `[SPEC005]`: seed taint on `local := ctrl.<Field>` (except `actorspec.PinID(...)`), propagate through derived locals, and report any post-cut-point reference.
- [x] T023 `[SPEC006]` / `[SPEC007]`: frozen messages; `[SPEC007]` matches declared `//tla:bound` names plus the `MaxEpoch`/`MaxNonce`/`MaxDrainEpoch`/`MaxQueue` exact names and prefixes, only inside `s.Require` / `s.BranchRequire` / `if`.
- [x] T024 Create `cmd/sofa-spec-gen/main.go` with a testable `run(args, stdout, stderr) int`, exit codes `0`/`1`/`2`, and fail-closed reserved `--go-out` / `--tla-out` / `--compose`.
- [x] T025 Create `cmd/sofa-spec-gen/main_test.go` with five subtests (missing spec, valid check, invalid check with positioned findings, unknown path, reserved backends).
- [x] T026 Promote `golang.org/x/tools v0.51.0` from the indirect block to a direct `require` in `go.mod`.

## Phase 3 — Refactor: fix the gaps the RED→GREEN loop exposed

- [x] T027 Fix `paramRole` for pointer receivers (`*actorspec.Ctx`): unwrap `*types.Pointer` before the Ctx/marker checks. Without it every `s.Require`/`s.SingleFlight`/`s.Emit` call was classified as a plain request call, so `[SPEC002]`, `[SPEC004]` and `[SPEC005]` were silently inert and `[SPEC004]` claimed `s.SingleFlight()` was missing in every action.
- [x] T028 Replace comment-group scanning with `parsedSpec.comments()` returning one single-line group per comment, so two stacked `//sofa:rpc` directives both register (the second action previously vanished from the IR).
- [x] T029 Add `outcomeFor(scope, tag)` + `currentFn` in `buildAction`: `[SPEC003]` originally only understood an inline `actorspec.Eval[T](...)` tag, but specs assign to a local first (`outcome := actorspec.Eval[T](...)`), so non-exhaustive switches passed. `parseSwitch` now also fills `SwitchIR.OutcomeType`.
- [x] T030 Verify the `Eval` selector through `types.Uses` in `evalOutcomeType`, so an identically named function from another package can never be treated as the enum source.
- [x] T031 Add `collectCallIndex`, one source-ordered `ast.Inspect` rebuilding `ActionIR.EffectsCalls` / `DomainCalls`, and remove the statement-only appends in `parseCallStmt`. Calls nested in `if` conditions and `Eval(...)` arguments were previously invisible to `[SPEC004]`.
- [x] T032 Rewrite `invalid_bound_guard` to match the blueprint shape (`s.BranchRequire` on `MaxEpoch` plus an `if` on `MaxQueue`, with Go `const`s declared), so both the declared-bound and the `Max*` prefix paths are covered.
- [x] T033 Delete the temporary `smoke_test.go` / `dbg_test.go` scratch harnesses once the real suite covered every rule.
- [x] T034 `gofmt -w ./internal/specgen ./cmd/sofa-spec-gen` and `go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...` — clean.

## Phase 4 — Verify

- [x] T035 `go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1` — 10 specgen tests + 5 CLI subtests pass.
- [x] T036 `go test ./... -count=1` — whole repository green.
- [x] T037 `go run ./scripts/check-go-quality.go` — gofmt, `go vet ./...` and the full suite all clean.
- [x] T038 Guardrail audit: no `internal/actor/*`, `internal/server/*`, `internal/protocol/*`, `internal/actorspec/*`, `cmd/sofa/*` or `contracts/actors/*` modification; no hand edit to any `*.gen.go` / `*.tla` / `*.cfg`; no `//go:build formal` file added in this slice; `internal/specgen` is imported by `cmd/sofa-spec-gen` only.
- [x] T039 Record the `127` `Require`-ordering deviation in `spec.md` §5 and `research.md` R11.
- [x] T040 Write `/.sofa/artifacts/summary.md`.

## Phase 5 — QC round 1 rework (Red → Green)

Every accepted blocker got a real-package regression fixture *first* (Red), then the frontend fix
(Green). Positions below are the asserted `file:line:column` values, not aspirational coverage.

- [x] T041 QC-001 role identity: replace package-wide `ctx`/`ctrl`/`Domain`/`Effects` name strings with per-`*ast.FuncDecl` `declRoles` derived from `types.Info.Defs`; fix `invalid_renamed_params` → 1 `[SPEC002]` at 58:2 and **0** `[SPEC004]`.
- [x] T042 QC-002 mutation order: `writesCtrl` covers `Selector`/`Index`/`Star`/`Paren`/`Ident`/`&`, `IncDecStmt` is a mutation, and guard arguments are inspected for `Domain`/`Effects` calls; fix `invalid_require_ordering` → 3 `[SPEC002]` at 47:2, 54:2, 60:2.
- [x] T043 QC-003 eval identity: resolve `internal/actorspec.Eval` through `types.Uses`, read the instantiated result from `types.Info.Types`, bind the switch tag by object identity (preceding assignment *or* switch `Init`), compare cases by `*types.Const` identity; fix `invalid_eval_identity` → 5 `[SPEC003]` at 49:2, 54:2, 62:2, 67:7, 82:2.
- [x] T044 QC-004 evaluation order: compare state-work *completion* (`node.End() >= cut`) against every cut, so `ctrl.Closed = fx.ClaimSlot(...)` and an enclosing `dom.Accept(fx.ClaimSlot(...))` are both caught; fix `invalid_effects_driven_write` → 2 `[SPEC004]` at 44:16 and 50:25, keep `legal_effects_tail` → 0 issues.
- [x] T045 QC-005 snapshot lifetimes: track every Effects cut end, per-`types.Object` taint across declarations/assignments/refreshes/shadowing, and exempt only an outer call resolving to `internal/actorspec.PinID`; fix `invalid_snapshot_cuts` → 4 `[SPEC005]` at 53:30, 61:30, 73:30, 81:30, keep `valid_snapshot_refresh` → 0 issues.
- [x] T046 QC-006 effects identity: per-interface dedup plus embedded-interface recursion preserving `//tla:rpc` annotations, matched by `*types.Func` identity; fix `invalid_effects_collision` → `DomainMethods` `[Classify, ClaimSlot]`, `EffectsMethods` `[ClaimSlot → CollideActor.ClaimSlot @37]`, 1 `[SPEC006]` at 49:5.
- [x] T047 QC-007 IR fidelity: add `StageIR.Init`/`Declared`, `StageIncDec`, `ExprIR.Ellipsis`/`Max`, complete source-ordered `ContainerOps`, and positioned load errors for unsupported syntax; fix `valid_ir_roundtrip` round-trip assertions (if-init `:=` carrier, `ctrl.Queue[0:1:2]`, `append(window, req.Tags...)`, `ContainerOps` `[SetAdd@50, SeqAppend@52]`) and `invalid_syntax_forms` → 9 `[SPEC001]` at 37:13, 39:2, 40:2, 44:2, 47:2, 48:2, 49:23, 52:12, 56:4.
- [x] T048 QC-008 reserved flags: `flags.Visit` records *presence*; `--go-out`, `--tla-out`, `--compose` exit 2 whatever their value; CLI table covers empty/false/true and the absent-flag acceptance case.
- [x] T049 QC-009 regression coverage: rewrite `TestParser_ActionWithoutRPCBindingRejected` against real `On*`/`Query_*` fixtures, add a real compile-error fixture, pointer `req=`/`resp=` + `coalesced_resp`/`retry_reminder` preservation, and table-driven `[SPEC001]`/`[SPEC002]`/`[SPEC004]`/`[SPEC005]`/`[SPEC006]`/`[SPEC003]` assertions on exact codes and positions.
- [x] T050 QC-011 documentation: drop the trailing whitespace and restate R5 against the shipped identity-based resolution.
- [x] T051 QC-010 summary: rewrite `/.sofa/artifacts/summary.md` so verified behaviour is separated from intended coverage.

## Verification log

```
$ gofmt -l ./internal/specgen ./cmd/sofa-spec-gen
(clean)

$ go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...
(clean)

$ go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
--- PASS: TestParser_ValidDirectivesBoundedRangeAndSingleFlight (0.09s)
--- PASS: TestParser_ActionWithoutRPCBindingRejected (0.10s)
--- PASS: TestValidate_ValidFixtureIsFindingFree (0.10s)
--- PASS: TestValidate_InfiniteLoopAndNestedRangeRejected (0.21s)
--- PASS: TestValidate_NonExhaustiveOutcomeSwitchRejected (0.21s)
--- PASS: TestValidate_MidEffectsWithoutSingleFlightAndStaleSnapshotRejected (0.30s)
--- PASS: TestValidate_SelfCallbackEffectRejected (0.08s)
--- PASS: TestValidate_ModelBoundInGuardRejected (0.08s)
--- PASS: TestValidate_RequirePositionRejected (0.07s)
--- PASS: TestIssue_StringFormatIsFrozen (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/specgen	1.235s
--- PASS: TestRun (0.17s)
    --- PASS: TestRun/missing_spec_is_a_usage_error
    --- PASS: TestRun/check_accepts_a_valid_spec
    --- PASS: TestRun/check_rejects_an_invalid_spec_with_positioned_findings
    --- PASS: TestRun/unknown_spec_path_is_a_finding
    --- PASS: TestRun/reserved_backends_fail_closed
ok  	github.com/lonegunmanb/sofa/cmd/sofa-spec-gen	0.178s

$ go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/valid/spec.go --check
MergeActor: /workspace/internal/specgen/testdata/valid/spec.go OK (4 action(s), 3 ctrl field(s), 1 Domain method(s), 1 Effects method(s))
exit 0

$ go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/invalid_for/spec.go --check
.../invalid_for/spec.go:25:2: [SPEC001] `defer` statements are forbidden in a spec action
.../invalid_for/spec.go:26:2: [SPEC001] `for` statements are forbidden in a spec action; use a single-level `for ... range` over a ctrl container
.../invalid_for/spec.go:29:2: [SPEC001] `go` statements are forbidden in a spec action
sofa-spec-gen: 3 violation(s) in internal/specgen/testdata/invalid_for/spec.go
exit 1

$ go run ./scripts/check-go-quality.go
(clean, exit 0)
```
