# Implementation Plan: Remove `qc.sandbox` and Bind QC/Gatekeeper to `worker.sandbox`

**Branch**: `main` | **Date**: 2026-12-03 | **Spec**:
`specs/056-remove-qc-sandbox-schema/spec.md`

## Summary

Delete `sandbox` from the `qc` schema and from the `QCConfig`, JSON wire, `.sofaplan`
export, applyeval decode, effective session settings, and `WorkerRunner` resolution path.
QC and Gatekeeper then unconditionally use the owning worker's `sandbox`. The change is a
schema/binding closure only; the QC session keeps its separate read-only launch and its
host shallow-clone isolation.

## Technical Context

**Language/Version**: Go (repository `go.mod` module `github.com/lonegunmanb/sofa`)

**Primary Dependencies**: `hashicorp/hcl/v2`, `github.com/lonegunmanb/golden`,
`github.com/zclconf/go-cty`; no new dependency.

**Storage**: Existing `.sofaplan` archive format and Dapr Actor JSON wire; no schema
migration because the removed key is rejected on input and absent on output.

**Testing**: Tier 1 Go unit tests (spec decode, planner plan/export, applyeval, runner
scripted sessions, actor node state, example plan tests). No new external daemons.

**Target Platform**: Unchanged host/container parity.

**Project Type**: Single Go backend repository.

**Constraints**: No second QC key allowlist; list-element `qc = { ... }` must keep the
`object_source.go` synthesized-`qc`-block path. `golden` capabilities are used as-is.

**Scale/Scope**: One HCL attribute across worker/spec, planner/export, applyeval,
worker/runner, actor/node summaries, docs, and one example.

## Constitution Check

| Principle | Gate | Evidence |
| --- | --- | --- |
| I - Spec-First | Spec/plan exist before Go edits | this directory |
| II - TDD | RED tests listed before GREEN tasks in `tasks.md` | `tasks.md` Phases 2-6 |
| III - Pure core | Decode/export/eval changes stay deterministic; runner only reuses existing sandbox lookup | `internal/worker/spec`, `internal/planner`, `internal/applyeval` |
| IV - Runtime enforcement | QC/Gatekeeper sandbox is fixed by the host from `worker.sandbox`; no prompt or user override | `worker_runner.go` unconditional assignment |
| V - Parity & traceability | Export/wire/apply round-trip tests and example plan tests | `export_test.go`, `eval_test.go`, `examples_test.go` |
| VI - Research-first & surgical | Inventory in `research.md`; no invented scanning in `plan_refs.go` / `handlers.go` | `research.md` |

## Complexity Tracking

No constitutional exceptions or added complexity. The slice removes a branch and one
field; the mixed-phase platform plumbing is collapsed rather than extended.

## File Scope

| File | Change |
| --- | --- |
| `internal/worker/spec/qc.go` | Remove `sandbox` key, `QCConfig.Sandbox`, decode block |
| `internal/worker/spec/json_codec.go` | Remove `Sandbox` wire field |
| `internal/worker/spec/session_settings.go` | Remove `SandboxOverridden` and override branch |
| `internal/planner/export.go` | Remove `sandbox` from exported `qc` object |
| `internal/applyeval/eval.go` | Do not decode `sandbox` into `QCConfig` |
| `internal/worker/runner/worker_runner.go` | `qcSandbox := workSandbox`; simplify phase/platform plumbing |
| `internal/actor/config/plan_refs.go` | Verified: no QC sandbox scanning, no change |
| `internal/server/handlers.go` | Verified: no QC sandbox scanning, no change |
| `docs/hcl-contract.md` | Remove `qc.sandbox`, state rejection contract |
| `examples/copilot-agy-self-host/*` | Remove `qc_audit` sandbox and QC sandbox reference |
| Tests | Rewrite/remove QC sandbox fixtures; add rejection and inheritance coverage |
