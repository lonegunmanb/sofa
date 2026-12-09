# Implementation Plan — Slice 153

**Blueprint**: `docs/stage10/153-qc-arbitrator-binding-validation-and-diverge.md`
**Spec**: `spec.md`

## 1. Touch points (exactly the blueprint's 12-file list)

| Layer | File | Change |
| --- | --- | --- |
| Worker schema | `internal/worker/spec/qc.go` | `qcAllowedAttrs += arbitrator`; `QCConfig` gains `Arbitrator cty.Value`, `ArbitratorAddr`, `ArbitratorConfig *arbitratorspec.ArbitratorConfig`, `MaxQCNegotiationRoundsSet`; `decodeQC` decodes the evaluated value (kind/address) and marks omission; `ValidateQCArbitrator` implements the six ordered steps; helpers `EffectiveQCArbitratorHarnessModel`, `LookupArbitratorConfig`, `DecodeArbitratorConfigValue` |
| Object codecs | `internal/worker/spec/object_decode.go`, `object_source.go`, `json_codec.go` | `qc = { ... }` flows through the existing `writeQCBlock`/`bind` path (no key whitelist), `max_qc_negotiation_rounds_set` round-trips through the JSON codec via the embedded alias, `Arbitrator` gets a `wireCtyValue` shadow |
| Deferred | `internal/worker/spec/deferred.go` | always emit `max_qc_negotiation_rounds_set`; with `arbitrator` present and rounds omitted write `0` |
| Registry wiring | `internal/worker/spec/schema.go`, `dynamic.go`, `serialized.go` | `ModuleRegistry.LookupArbitrator`; `ValidateQCArbitrator` in `WorkerBlock.ExecuteDuringPlan` (skipped for deferred plans) and in both static element loops before `item.Config = WorkerConfig()` |
| Planner | `internal/planner/config.go`, `export.go` | `SofaConfig.LookupArbitrator`; `encodeWorkerConfig` adds `arbitrator`, `arbitrator_config`, `max_qc_negotiation_rounds_set` |
| Plan archive | `internal/plan/skills.go` | normalize `qc.arbitrator_config.{expert1,expert2}.skill_directories` |
| Credentials | `internal/actor/config/plan_refs.go` | `arbitrator` is a three-segment root; both experts' harness/model_provider/tool_ids collected |
| Apply | `internal/applyeval/context.go`, `eval.go` | `buildArbitratorValue` + `arbitrator` variable; `decodeQCFromPlanVal` reads the snapshot; `validateMaterializedWorker` resolves and validates |
| Diverge | `internal/diverge/types.go`, `merge_eval.go`, `export_hcl.go` | `Arbitrators` symbols, `self.qc.arbitrator`, export attribute order/rendering, post-decode `ValidateQCArbitrator` |

## 2. Validation contract (frozen order)

`ValidateQCArbitrator(scope, effectiveQCHarness, effectiveQCModel string, qc *QCConfig) error`

1. `qc == nil || qc.ArbitratorConfig == nil` → `nil`.
2. `MaxQCNegotiationRoundsSet && MaxQCNegotiationRounds > 0` → negotiation error.
3. `!MaxQCNegotiationRoundsSet` → `MaxQCNegotiationRounds = 0`.
4. empty criteria → criteria error.
5. `MaxQCRounds < TriggerAfterRound+1` → round-budget error.
6. pairwise trio comparison (`TrimSpace`-normalized models).

`DuoReview == nil` is treated as "no expert constraints" so a typed arbitrator with no duo
payload can never panic.

## 3. Red → Green evidence

Red tests (written first, observed failing):

- `internal/worker/spec/qc_arbitrator_test.go` — US1/US2/US3/US4 decode + `ValidateQCArbitrator`
  table including default-`10` preservation, omission → `0`, explicit `2` rejection, wrong
  reference kind, empty criteria, round budget, and all three heterogeneity messages.
- `internal/worker/spec/deferred_qc_test.go` — deferred template emits
  `max_qc_negotiation_rounds = 0` + `max_qc_negotiation_rounds_set = false` when the arbitrator
  is declared, and keeps `10` when it is not.
- `internal/planner/qc_arbitrator_test.go` — `.sofaplan` positive/negative plans and the exported
  `qc.arbitrator`/`qc.arbitrator_config` snapshot.
- `internal/actor/config/plan_refs_test.go` — both experts' credentials extracted.
- `internal/applyeval/qc_arbitrator_test.go` — deferred materialization enforces the invariants.
- `internal/diverge/qc_arbitrator_test.go` — lossless export + illegal override rejection.

Green: implement the layers in the order of §1, `gofmt -w` the touched packages, then
`go vet ./...`, `go test ./... -count=1`, `go run ./scripts/check-go-quality.go`.

## 4. Risks and mitigations

- **Deferred plans** cannot resolve the arbitrator snapshot at Plan time → validation is skipped
  there and re-run at Apply time from the freshly built eval context.
- **`diverge` uses `golden.NewBasicConfig`** (no module registry) → expert harness names are read
  from the apply-time snapshot resolved through `LookupArbitratorConfig`, never re-decoded.
- **`dynamic_worker`/`serialized_worker` export keeps the raw `workers` value** → the snapshot
  travels only as a reference, so Apply-time resolution from the eval context is mandatory.
