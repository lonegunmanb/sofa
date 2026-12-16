# Implementation Plan: Read-Only `sofa_qc_list_issues` Built-In Tool

## Technical Context

- **Language**: Go (module `github.com/lonegunmanb/sofa`).
- **Primary packages**: `nib/session`, `internal/worker/runner`.
- **Existing seams**: `WorkProtocolTools`/`WorkProtocolOptions`, `QCProtocolTools`, `QCLedger` interface (`OpenIssuesSnapshot`, `AllIssues`), `GateController.WrapHostTool`, `runState`, `workAttemptParams`, `qcRoundParams`, `formatQCRevisePrompt`, `buildQCPrompt`, `prompt_contract.go`, `checkpoint_watchdog.go`.
- **Constraints**: no mutation of `QCLedger` or workspace; nil-ledger behavior unchanged; `funlen <= 80`, `gocognit <= 30`, no `//nolint`; no Stage 10 ledger semantics changes.

## Architecture Decisions

1. **Read-only projection instead of exposing `QCIssue` directly**: `QCIssue` lacks `status` and `resolved_round`. Define a small output projection in `nib/session/protocol_tools.go` with `status` derived from `Resolved` and `resolved_round` defaulted to `0` (schema-compatible without changing ledger storage). Use `*string` with `omitempty` for `repair_hint` so the key is physically omitted when `StripRepairHints` is true or the issue's `ResolutionEvidence` is `superseded_by_arbitration`, and present otherwise.
2. **Snapshot-only reads**: `status: "open"` reads `OpenIssuesSnapshot()`; `status: "all"` reads `AllIssues()` and counts unresolved entries for `open_count`. Always allocate `issues` as a non-nil slice so JSON renders `[]`.
3. **Conditional registration and typed-nil safety**: `WorkProtocolTools` mounts `sofa_qc_list_issues` only when `WorkProtocolOptions.Ledger != nil`; `QCProtocolTools` mounts it only when its `ledger != nil`. Runner config builders must assign `*session.QCLedger` into interface fields only when non-nil, so no-QC and gatekeeper-only sessions never advertise a typed-nil tool. Registration uses `HostToolReadOnly`.
4. **Watchdog applicability**: `WorkProtocolTools` marks `GateController.SetQCListIssuesAvailable(true)` when it mounts the tool. `noChangeWatchdogReportLocked` appends the tool hint to guidance only when that flag is set; base guidance helpers stay unchanged for byte-compatible callers/tests.
5. **Runner wiring and durable stripping policy**: Add `Ledger QCLedger` and `StripRepairHints bool` to `WorkSessionConfig` and `WorkProtocolOptions`. Add `Ledger` and `StripRepairHints` to `workAttemptParams`; populate from `runState.qcLedger` and `runState.stripRepairHints`. Set `stripRepairHints` true for post-arbitration E3 proceed/resume, keep it across artifact/gatekeeper validation retries, and reconstruct it on epoch recovery from the restored ledger (`PendingFreshQC`, `ArbitrationExecuted`, superseded evidence, and post-trigger-round issues). Clear it only when ordinary QC/negotiation rework takes over.
6. **Prompt projections and strict JSON**: `criticalQCReworkContract` and `formatRecoveredQCPrompt` render a hint-suppressed ledger projection through a temporary snapshot copy so the live ledger is untouched. `parseQCListIssuesStatus` decodes to `map[string]json.RawMessage` to enforce the exact case-sensitive `status` key, distinguish omitted from explicit `null`, and reject non-string values before any ledger read. `formatQCRevisePrompt` and `buildQCPrompt` mention `sofa_qc_list_issues`; runtime contract prompts mention it only when a ledger is wired.

## Files

- `nib/session/protocol_tools.go`: constant, schema, handler, projection, conditional mounts in `WorkProtocolTools` and `QCProtocolTools`; `WorkProtocolOptions.Ledger`/`StripRepairHints`.
- `nib/session/runner.go`: `WorkSessionConfig.Ledger`/`StripRepairHints`, pass through in `prepareWorkPhase`.
- `nib/session/gates.go`: `qcListIssuesAvailable` field and `SetQCListIssuesAvailable`.
- `nib/session/checkpoint_watchdog.go`: conditional `sofa_qc_list_issues` guidance.
- `nib/session/qc_list_issues_test.go` (new): tool/filter/registration/watchdog tests.
- `internal/worker/runner/worker_runner.go`: `workAttemptParams` ledger/strip fields, `formatQCRevisePrompt`/`buildQCPrompt` mentions.
- `internal/worker/runner/run_attempt_helpers.go`: populate Work config/params from `runState`.
- `internal/worker/runner/run_state.go`: `stripRepairHints` state and arbitration-resume setting.
- `internal/worker/runner/run_phases.go`: arbitration/normal rework flag transitions.
- `internal/worker/runner/prompt_contract.go`: conditional protocol mentions when ledger is present.
- `internal/worker/runner/qc_list_issues_test.go` (new): end-to-end runner wiring and hint-stripping tests.

## Risks & Mitigations

- **Prompt regression**: Only add ledger-specific prompt lines when a ledger is present; add explicit tests for nil-ledger byte compatibility.
- **Ledger mutation**: Tests use a fake ledger that fails if any mutating method is called; handler only calls snapshot methods.
- **Stale repair hints after arbitration**: `stripRepairHints` is tied to arbitration rework transitions, survives retries/recovery, and is cleared when normal QC/negotiation rework takes over; arbitration-superseded issues never re-expose their withheld hints in list or history projections.
- **Linters**: Split handler/projection/schema helpers into small functions to stay under `funlen` and `gocognit` thresholds.
