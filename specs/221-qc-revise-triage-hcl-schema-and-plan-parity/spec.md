# Feature Specification: QC Revise Triage HCL Schema and Plan Parity

**Issue**: #127 Part 1/3
**Stage**: Stage 13
**Slice**: 221
**Status**: Implemented

## Summary

Add a first-class `qc { revise_triage { ... } }` HCL nested block to the worker
QC configuration. The block configures the triage step that decides how QC
revision requests are routed. This slice defines the schema, inheritance,
validation, and complete plan/apply/diverge/deferred/JSON/provider-rehydration
parity so later slices (222/223) can consume the configuration without
re-introducing decoding or transport logic.

## User Stories

1. As a workflow author, I can declare `qc { revise_triage { enabled = true,
   model_provider = model_provider.fast, model = "...", reasoning_effort = "high",
   timeout = "60s", max_output_tokens = 2048 } }` on a worker.
2. As a workflow author, I can omit `revise_triage` entirely and observe
   byte/semantic backward compatibility in Plan, JSON, and Diverge output.
3. As a workflow author, I can write `revise_triage {}` and inherit defaults:
   `enabled = true`, `timeout = "60s"`, `max_output_tokens = 2048`, and
   `model_provider` / `model` / `reasoning_effort` from `qc` then `worker`
   (never from `arbitrator`).
4. As a workflow author, I can disable the feature with `enabled = false`;
   disabling skips the required `model_provider` validation.
5. As a workflow author, when `qc { model_provider = null }` explicitly clears
   QC's provider and `revise_triage` is enabled without its own
   `model_provider`, Plan/Apply fail with a clear validation error instead of
   silently falling back to `arbitrator` or an empty provider.
6. As a workflow author, invalid ranges (`timeout` outside `[5s, 5m]` or
   `max_output_tokens` outside `[256, 16384]`) are rejected at Plan and Apply.
7. As a workflow author using `dynamic_worker` / `serialized_worker`, deferred
   `model_provider` references, provider rehydration, or NIB task dispatch, the
   `revise_triage` configuration survives round-trips and is honored.

## Functional Requirements

- **FR-1 Schema**: Add `QCReviseTriageSpec` with:
  - `enabled` (bool, default `true`)
  - `model_provider` (block reference, optional; supports unknown/deferred refs)
  - `model` (string, optional)
  - `reasoning_effort` (string, optional)
  - `timeout` (duration string, default `"60s"`, allowed `[5s, 5m]`)
  - `max_output_tokens` (integer, default `2048`, allowed `[256, 16384]`)
- **FR-2 Inheritance**: Effective settings resolve `revise_triage -> qc ->
  worker`, never `arbitrator`. `qc.ModelProviderSet` (including an explicit
  `model_provider = null`) is respected. When `revise_triage` is enabled and
  has no own provider and the effective QC provider is explicitly cleared/empty,
  Plan and Apply return a validation error. `enabled = false` skips the
  required-provider check.
- **FR-3 Defaults and bounds**: Decode defaults `timeout` to `"60s"` and
  `max_output_tokens` to `2048`; reject out-of-range values at Plan and Apply.
- **FR-4 Nested block persistence**:
  - Deferred worker objects synthesize `qc.revise_triage` symmetrically.
  - `object_source` renders both `writeQCBlock` and
    `writeAnonymousNestedBlocks` for `dynamic_worker` / `serialized_worker`.
  - JSON codec round-trips `revise_triage` and its cty `model_provider` value.
- **FR-5 Plan/Apply parity**: Planner exports `revise_triage` in worker QC
  config; Apply decodes and validates it, including deferred plan values.
- **FR-6 Diverge parity**: Diverge HCL export emits `revise_triage` only when
  present and preserves absence compatibility; `self.qc.revise_triage` is
  exposed during merge evaluation and overrides are validated.
- **FR-7 Provider parity**: `plan_provider_rehydrate` includes the effective
  revise-triage provider reference; `effectiveNibProviderAddresses` includes
  the explicit revise-triage provider when `ReviseTriage != nil`, enabled, and
  `ModelProviderSet`.
- **FR-8 Backward compatibility**: When `revise_triage` is not configured,
  Plan/JSON/Diverge output remains compatible with existing behavior.

## Acceptance Criteria

1. Unconfigured `revise_triage` keeps Plan/JSON/Diverge output backward
   compatible.
2. `timeout` outside `[5s, 5m]` and `max_output_tokens` outside `[256, 16384]`
   fail at Plan and Apply; `enabled = false` bypasses provider-required errors.
3. `qc { model_provider = null; revise_triage {} }` fails at Plan/Apply;
   `revise_triage { model_provider = model_provider.fast; model = "..." }`
   survives `dynamic_worker`, diverge, provider rehydration, and NIB bridge.
4. All affected package tests, race tests, lint, and quality checks pass.
