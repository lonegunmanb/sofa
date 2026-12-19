# Implementation Plan: Slice 221 QC Revise Triage Schema & Plan Parity

## Overview

Implement `qc.revise_triage` end-to-end across the worker spec, plan export,
apply decode/validation, diverge export/eval, provider rehydration, and NIB
task bridge. No new runtime behavior is introduced in this slice beyond schema,
validation, and configuration propagation.

## Affected Files

- `internal/worker/spec/qc.go` — `QCReviseTriageSpec`, constants, nested block
  decode (`revise_triage` in `qcAllowedNested`), deferred unknown
  `model_provider`, clone, validation helpers.
- `internal/worker/spec/session_settings.go` — `EffectiveReviseTriageSettings`
  inheritance (`revise_triage -> qc -> worker`, never arbitrator) and
  `qc.ModelProviderSet` handling.
- `internal/worker/spec/deferred.go` — `writeDeferredQC` emission of
  `revise_triage` object with defaults and resolved raw attributes.
- `internal/worker/spec/object_source.go` — both `writeQCBlock` and
  `writeAnonymousNestedBlocks` handle `revise_triage`.
- `internal/worker/spec/json_codec.go` — `QCConfig` JSON wire encode/decode for
  `revise_triage` including cty `model_provider`.
- `internal/planner/export.go` — `encodeWorkerQC` exports revise triage.
- `internal/applyeval/eval.go` — `decodeQCFromPlanVal` and deferred apply path
  decode/validate revise triage.
- `internal/diverge/export_hcl.go` — presence tracking and HCL block emission.
- `internal/diverge/merge_eval.go` — `qcSelfValue` exposes
  `self.qc.revise_triage`; override validation.
- `internal/worker/runner/plan_provider_rehydrate.go` — include effective
  revise triage provider in active provider refs.
- `internal/actor/run/nib_task_bridge.go` — `effectiveNibProviderAddresses`
  includes explicit enabled revise triage provider address.
- Tests in the corresponding packages.

## Old-Path Parity Table

| Existing path / contract | How preserve | Verification |
|---|---|---|
| Workers without `revise_triage` in Plan | Do not synthesize a HCL body; keep existing decode/export keys unchanged when `QC.ReviseTriage == nil`. | Planner export compat test; existing planner tests unchanged. |
| `qc` JSON wire fields (`Criteria`, `Harness`, `ModelProvider`, `Model`, `Profile`, `ReasoningEffort`, `Permission`, `MaxQCRounds`, `MaxQCNegotiationRounds`, `MaxGatekeeperReworks`) | Keep existing fields/names; new field omitted when nil via `omitempty`; legacy payloads without field decode to nil. | `internal/worker/spec/json_codec_test.go` plus new round-trip tests. |
| `qc.retry` and `qc.gatekeeper(s)` nested blocks | Keep existing decode branches and export order; add `revise_triage` alongside without reordering existing fields. | Existing `qc` schema/export/diverge tests. |
| `dynamic_worker` / `serialized_worker` object source | Continue existing `gatekeepers`/`retry` handling; add `revise_triage` partition and anonymous nested block only when present. | Object-source round-trip tests for both worker types. |
| Deferred QC template defaults | Keep existing `max_qc_rounds`, `max_qc_negotiation_rounds`, `max_gatekeeper_reworks`, `retry`, `gatekeeper` emission; add `revise_triage` only when present, preserving `model_provider` reference semantics. | `deferred_qc_test.go` plus deferred unknown provider test. |
| `EffectiveQCSettings` behavior | Do not alter existing resolution; add independent `EffectiveReviseTriageSettings`. | Existing `session_settings_test.go`. |
| Diverge HCL output without `revise_triage` | Byte-identical output when presence is false; preserve existing attribute order and gatekeeper/retry suffix emission. | Existing diverge export tests plus new absence test. |
| `self.qc` object shape | Add `revise_triage` key while preserving existing keys/shape. | Diverge merge eval tests. |
| Provider rehydration | Existing worker/QC/arbitrator provider refs remain; dedup prevents duplicates; revise triage only added when effective provider resolves. | Existing `plan_provider_rehydrate_test.go` plus new test. |
| NIB provider address discovery | Existing work/QC/arbitrator addresses remain; add revise triage explicit provider only when enabled and `ModelProviderSet`. | Existing `nib_task_bridge_qc_test.go` plus new test. |
| `qc { model_provider = null }` behavior without `revise_triage` | Unchanged; only enabled `revise_triage` requiring provider triggers new error when no own provider. | Existing null-provider tests. |

## Validation Strategy

- Decode validation in `internal/worker/spec` for ranges and provider rule.
- Plan validation via planner worker decode/export path.
- Apply validation in `applyeval` plan decode and deferred apply.
- Diverge override validation in `merge_eval`.
- Tests cover defaults, bounds, negative/rejection, null provider, disabled
  bypass, deferred unknown refs, dynamic/serialized round-trip, diverging
  absent/present output, provider rehydration, and NIB addresses.
