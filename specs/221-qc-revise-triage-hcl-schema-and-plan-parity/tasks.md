# Tasks: Slice 221 QC Revise Triage HCL Schema and Plan Parity

## Schema & Spec (`internal/worker/spec`)
- [ ] Add `QCReviseTriageSpec` struct and range/default constants.
- [ ] Add `revise_triage` to `qc` allowed nested blocks and decode defaults/attrs/ranges.
- [ ] Handle deferred/unknown `revise_triage.model_provider` like QC arbitrator refs.
- [ ] Add `ReviseTriage` field to `QCConfig` and deep clone support.
- [ ] Add `EffectiveReviseTriageSettings` inheritance/validation (`revise_triage -> qc -> worker`, never arbitrator; honor `qc.ModelProviderSet`).
- [ ] Emit `revise_triage` in `writeDeferredQC`.
- [ ] Add `revise_triage` to `writeQCBlock` and `writeAnonymousNestedBlocks`.
- [ ] Add JSON wire encode/decode for `revise_triage` including cty `model_provider`.

## Plan / Apply / Diverge / Provider / NIB
- [ ] Planner `encodeWorkerQC` exports `revise_triage`.
- [ ] Apply `decodeQCFromPlanVal` and deferred apply decode/validate `revise_triage`.
- [ ] Diverge `export_hcl` tracks presence and emits `revise_triage` block only when present.
- [ ] Diverge `merge_eval` exposes `self.qc.revise_triage` and validates overrides.
- [ ] `plan_provider_rehydrate` includes effective revise-triage provider ref.
- [ ] `nib_task_bridge.effectiveNibProviderAddresses` includes enabled explicit provider.

## Tests (Red-Green-Refactor + Adversarial)
- [ ] Spec unit tests: defaults, timeout/max token bounds, disabled provider bypass, qc null provider error, deferred unknown provider, clone.
- [ ] Spec round-trip tests: dynamic_worker / serialized_worker object_source, deferred template, JSON wire.
- [ ] Planner tests: export/absence compatibility, revise_triage fields, range validation, null provider rejection.
- [ ] Applyeval tests: plan/deferred decode, validation errors, enabled=false bypass, dynamic_worker round-trip.
- [ ] Diverge tests: absent output compatibility, present block export, `self.qc.revise_triage`, override validation, merge/override round-trip.
- [ ] Provider rehydration test: explicit and inherited revise-triage provider refs, disabled skip.
- [ ] NIB bridge test: enabled + ModelProviderSet address included; disabled/unset excluded.
- [ ] Backward compatibility test: existing QC fields/JSON/plan/diverge behavior unchanged without revise_triage.

## Verification Artifacts
- [ ] Run targeted `CGO_ENABLED=0 go test -count=1` on changed packages; `-race` on changed packages; `golangci-lint run`; `go run ./scripts/check-go-quality.go`.
- [ ] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
