# Tasks — 129b compiler & controlled-runtime completeness

Strict Red → Green → Refactor. Tests are never optional: every phase lists failing test tasks before its
implementation tasks. All tasks below are complete.

## Phase 1 — Investigate the frozen pipeline (no code)

- [x] T001 Read `docs/stage9/README.md`, `docs/stage9/model-driven-actor-codegen-design.md` and
  `docs/stage9/129b-specgen-effects-eval-set-peek-and-domain-resp.md` end to end.
- [x] T002 Trace every symbol the blueprint names and confirm none exists yet (`DomainResp`, `SetPeek`,
  `NextOutboxSeq`, `ActorIDFunc`, `CorrelationID`, `DispatchReminder`, `kind=Set`, multi-`PinID`).
- [x] T003 Read `internal/actorrt/runtime.go`, `internal/actorrt/envelope.go` and
  `internal/protocol/handoff.go` to fix the exact `Runtime`/`Config`/envelope shapes.
- [x] T004 Read `internal/specgen/{ir,parser,validate,gen_go,gen_tla}.go` and the golden fixtures
  `internal/specgen/testdata/{ticketactor,tlaactor}/spec.go` to fix the lowering surfaces.
- [x] T005 Read `cmd/sofa-spec-gen/main.go`, `tools/linters/hookspurity/analyzer.go` and
  `internal/specgen/formal_negative_control_test.go` to fix the discovery and formal-gate surfaces.
- [x] T006 Record that `actorrt.ReminderEnvelope` carries no `Epoch` field, so `DispatchReminder` decodes the
  epoch from the action's own request JSON (`plan.md` §D5, `research.md`).

## Phase 2 — Red: dynamic actor id & outbox integrity (US1, US2)

- [x] T007 `internal/actorrt/dynamic_identity_test.go`: add `TestRuntimeResolvesActorIDLazily`,
  `TestRuntimeResolveActorIDRejectsStaticMismatch` — fail with `cfg.ActorIDFunc undefined`.
- [x] T008 `internal/actorrt/dynamic_identity_test.go`: add `TestFlushHeadOutboxPrefersFallbackOverDaprClient`
  and `TestAckOutboxRemovesOnlyTheNamedRow`, and retarget the conflicting
  `TestFlushHeadOutbox_HasDaprClientSuppressesLoopback` at the real precedence — fail on the current
  `switch` order and the duplicate-clearing loop.
- [x] T009 Confirm the Red: `go test ./internal/actorrt/` reports the two undefined fields and the two failing
  behaviours.

## Phase 3 — Red: markers (US3, US4, US6)

- [x] T010 `internal/actorspec/markers_test.go`: add `TestDomainResp_ReturnsZeroValue` and
  `TestSetPeek_ReturnsHeadOrZero` — fail with `undefined: actorspec.DomainResp` / `SetPeek`, then update the
  `actorspec.Eval` signature assertion to the variadic `func(int, ...error) int`.

## Phase 4 — Red: compiler IR, parser and validator (US3, US5, US6, US7)

- [x] T011 `internal/specgen/parser_validate_test.go`: add `TestParserDetectsDomainRespReturn`,
  `TestValidate_DomainRespWithoutDomainCallIsRejected`, `TestParserKeepsEvalEffectsCutPoint`,
  `TestValidate_EvalEffectsSwitchRequiresExhaustiveCases`, `TestParserReadsSetKindCtrlField`, backed by the new
  `testdata/invalid_domainresp`, `testdata/valid_eval_effects` and
  `testdata/invalid_eval_effects_nonexhaustive` fixtures.
- [x] T012 Confirm the Red for T011 before touching `ir.go`: the `[SPEC008]` cases report no finding and
  `valid_eval_effects` trips `[SPEC005]` until the `Eval(eff)` result exemption lands (re-verified by
  temporarily removing the exemption).

## Phase 5 — Red: Go backend (US1–US5, US7)

- [x] T013 `internal/specgen/gen_go_slice129b_test.go`: add `TestGenGo_Slice129bNilRequestGuard`,
  `TestGenGo_Slice129bMonotonicOutboxSequence`, `TestGenGo_Slice129bDomainRespForward`,
  `TestGenGo_Slice129bEvalEffectsCutPoint`, `TestGenGo_Slice129bDispatchReminderRouter`,
  `TestGenGo_Slice129bCrossMethodWakeSelfLoopback`,
  `TestGenGo_Slice129bExportedAckOutboxAndLazyActorID`.
- [x] T014 Extend the compile fixture (`internal/specgen/testdata/dispatchactor/spec.go`) with a `DomainResp`
  mutation, an `Eval(eff)` classification, a pointer request, a monotonic `s.Emit`, a cross-method `WakeSelf`
  and a reminder router, then confirm every T013 test fails.

## Phase 6 — Red: TLA+ backend & discovery (US6, US7, US8)

- [x] T015 `internal/specgen/gen_tla_slice129b_test.go` + `testdata/tlasetactor/spec.go`: add
  `TestGenTLA_SetKindCtrlField`, `TestGenTLA_SetPeekExistentialPin`, `TestGenTLA_MultiplePinIDSlots`,
  `TestGenTLA_LivenessUsesOwnGuards`.
- [x] T016 `cmd/sofa-spec-gen/main_test.go`: add `TestResolveActorGoPackageFindsGenTree`.
- [x] T017 `tools/linters/hookspurity/analyzer_test.go`: add `TestHooksPurity_CutoverGenDomainPackage`.
- [x] T018 `internal/specgen/formal_negative_control_test.go`: add
  `TestFormal_SetKindAndPinnedEvalModelPassesSafetyAndLiveness` so the `kind=Set` + `Eval(eff)` +
  multi-`PinID` fixture is checked by the real containerised TLC under `//go:build formal`.
- [x] T019 Confirm the Red for T015–T018.

## Phase 7 — Green: protocol, runtime, markers

- [x] T020 `internal/protocol/handoff.go`: `OutboxEnvelope.CorrelationID`.
- [x] T021 `internal/actorrt/envelope.go`: `PersistedEnvelope.NextOutboxSeq`.
- [x] T022 `internal/actorrt/runtime.go`: `Config.ActorIDFunc`, `Runtime.resolveActorID`, explicit-id
  `registerAckReminder`/`unregisterAckReminder`, `Fallback` before `HasDaprClient`, single-match `AckOutbox`.
- [x] T023 `internal/actorspec/markers.go`: `DomainResp[TResp any]`, `SetPeek[T cmp.Ordered]`.

## Phase 8 — Green: IR, parser, validator

- [x] T024 `internal/specgen/ir.go`: `ActionIR.DomainResp` / `DomainRespType`.
- [x] T025 `internal/specgen/parser.go`: detect `DomainResp` returns (`domainRespType`); the `kind`/`elem`
  tags stay in `CtrlFieldIR.TLAAttrs` and are interpreted by the TLA+ backend.
- [x] T026 `internal/specgen/validate.go`: `[SPEC008]` `DomainResp` requires a domain mutation on the path,
  plus the `[SPEC005]` exemption for `Eval(eff)` result bindings (`evalEffectsResult`).

## Phase 9 — Green: Go backend

- [x] T027 `internal/specgen/gen_go.go`: exported `AckOutbox`, `ActorIDFunc`, `nextOutboxSeq` +
  `CorrelationID`, `sfRespSink`, nil-request guard, `Eval(eff)` cut point, `DispatchReminder`, cross-method
  `WakeSelf` loopback.

## Phase 10 — Green: TLA+ backend, discovery, purity

- [x] T028 `internal/specgen/gen_tla.go`: `kind=Set`, `SetAdd`/`SetDel`, `SetHas`/`SetLen`, `SetPeek` pinning,
  multi-`PinID` slots, generalized `pinnedArgDomain`, own-guard liveness.
- [x] T029 `cmd/sofa-spec-gen/main.go`: `internal/actor/gen/<pkg>` discovery.
- [x] T030 `tools/linters/hookspurity`: assert the generated `domain` subpackage is analysed.

## Phase 11 — Refactor & regenerate

- [x] T031 Regenerate every affected `*.gen.go` / `*.tla` / `*.cfg` with `go run ./cmd/sofa-spec-gen`; never
  hand-edit; confirm `--check` is clean.
- [x] T032 `gofmt`, `go vet ./...`, `go test -race` on the six packages, then `go run ./scripts/check-go-quality.go`.
- [x] T033 Write `/.sofa/artifacts/summary.md`.
