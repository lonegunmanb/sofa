# Tasks: Slice 221 QC Revise Triage HCL Schema and Plan Parity

## Schema & Spec (`internal/worker/spec`)
- [x] Add `QCReviseTriageSpec` struct and range/default constants.
- [x] Add `revise_triage` to `qc` allowed nested blocks and decode defaults/attrs/ranges.
- [x] Handle deferred/unknown `revise_triage.model_provider` like QC arbitrator refs.
- [x] Add `ReviseTriage` field to `QCConfig` and deep clone support.
- [x] Add `EffectiveReviseTriageSettings` inheritance/validation (`revise_triage -> qc -> worker`, never arbitrator; honor `qc.ModelProviderSet`).
- [x] Emit `revise_triage` in `writeDeferredQC`.
- [x] Add `revise_triage` to `writeQCBlock` and `writeAnonymousNestedBlocks`.
- [x] Add JSON wire encode/decode for `revise_triage` including cty `model_provider`.

## Plan / Apply / Diverge / Provider / NIB
- [x] Planner `encodeWorkerQC` exports `revise_triage`.
- [x] Apply `decodeQCFromPlanVal` and deferred apply decode/validate `revise_triage`.
- [x] Diverge `export_hcl` tracks presence and emits `revise_triage` block only when present.
- [x] Diverge `merge_eval` exposes `self.qc.revise_triage` and validates overrides.
- [x] `plan_provider_rehydrate` includes effective revise-triage provider ref.
- [x] `nib_task_bridge.effectiveNibProviderAddresses` includes enabled explicit provider.

## Tests (Red-Green-Refactor + Adversarial)
- [x] Spec unit tests: defaults, timeout/max token bounds, disabled provider bypass, qc null provider error, deferred unknown provider, clone.
- [x] Spec round-trip tests: dynamic_worker / serialized_worker object_source, deferred template, JSON wire.
- [x] Planner tests: export/absence compatibility, revise_triage fields, range validation, null provider rejection.
- [x] Applyeval tests: plan decode, validation errors, enabled=false bypass (dynamic_worker/serialized_worker plan validation covered in spec tests).
- [x] Diverge tests: absent output compatibility, present block export, `self.qc.revise_triage`, override validation, shard export round-trip.
- [x] Provider rehydration test: explicit and inherited revise-triage provider refs, disabled skip.
- [x] NIB bridge test: enabled + ModelProviderSet address included; disabled/unset excluded.
- [x] Backward compatibility test: existing QC fields/JSON/plan/diverge behavior unchanged without revise_triage.

## Verification Artifacts
- [x] Run targeted `CGO_ENABLED=0 go test -count=1` on changed packages; `-race` on changed packages; `golangci-lint run`; `go run ./scripts/check-go-quality.go`.
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
