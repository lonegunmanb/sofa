# Issue #130: Remove `qc.revise_triage.enabled` and support `dynamic "revise_triage"`

## Goal
- Block presence of `revise_triage` inside `qc {}` means enabled; absence means disabled (nil spec).
- Remove `enabled` attribute from `revise_triage` schema and all consumers. `revise_triage { enabled = ... }` must fail with `unsupported argument "enabled" in qc revise_triage block`.
- Support `dynamic "revise_triage" { for_each = ... content { ... } }` end-to-end: 0 elements disables (nil), 1 element enables, >=2 elements fail with `qc supports at most one revise_triage block`.

## Behavior
- Decode (`internal/worker/spec/qc.go`): `reviseTriageAllowedAttrs` removes `"enabled"`; `QCReviseTriageSpec` removes `Enabled`; `DefaultQCReviseTriageSpec` no longer sets Enabled; remove `decodeEnabled`.
- Effective settings (`session_settings.go`): `ReviseTriageSettings.Enabled = worker.QC != nil && worker.QC.ReviseTriage != nil`; when nil return Enabled=false, Configured=false.
- Plan export (`planner/export.go`): omit `enabled` key from encoded revise_triage object.
- ApplyEval (`applyeval/eval.go`): remove `spec.Enabled` read; nil/null revise_triage => nil spec.
- Diverge (`export_hcl.go`, `merge_eval.go`): stop writing `enabled` attribute and stop exposing it in `self.qc.revise_triage`.
- Deferred (`deferred.go`): remove `"enabled": "true"` default; honor expanded block (0/1/>1).
- object_source.go/json_codec.go: verify dynamic/object round trips without enabled.
- Nib provider refs (`actor/run/nib_task_bridge.go`), runner (`revise_triage_phase.go`, `plan_provider_rehydrate.go`): drop `.Enabled` field checks; spec non-nil means enabled.
- Tests: update qc_revise_triage_test.go, planner revist_triage tests, applyeval, diverge, actor/run, runner tests; add dynamic 0/1/>1 and unknown `enabled` rejection tests across decode/plan/applyeval/diverge.
- Docs: update docs/hcl-contract.md (add revise_triage section) and docs/stage13/221-qc-revise-triage-hcl-schema-and-plan-parity.md.
