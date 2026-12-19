# Plan 219 — QC Structured `nit` Severity & Required `blocker` `realistic_trigger`

## Touched Files
- `nib/session/qc_ledger_types.go`
- `internal/session/qc_ledger.go`
- `nib/session/protocol_tools.go`
- `internal/session/arbitration_prompts.go`
- `nib/session/runner.go`
- Tests: `internal/session/qc_ledger_nit_trigger_test.go`,
  `internal/session/qc_verdict_prompt_contract_test.go`,
  `nib/session/qc_list_issues_test.go`, `internal/session/arbitration_test.go`,
  plus existing in-scope fixtures that open blockers.

## Steps
1. Add `QCSeverityNit` and `RealisticTrigger` fields in `nib/session/qc_ledger_types.go`.
2. Export `QCSeverityNit`, extend `normalizeQCSeverity`, enforce atomic
   `realistic_trigger` validation for blockers, persist/render `RealisticTrigger`, keep
   `nit`/`suggestion` non-blocking in `SubmitVerdict` in `internal/session/qc_ledger.go`.
3. Update `sofa_qc_open_issues` schema/description and `sofa_qc_list_issues` projection in
   `nib/session/protocol_tools.go`.
4. Render per-issue normalized severity (`- Severity: nit|blocker|suggestion`), render
   `- Realistic trigger:` only when non-empty, and strengthen `## Pragmatic Overrule Standard` in
   `internal/session/arbitration_prompts.go`.
5. Add built-in QC start/continuation severity guidance in `nib/session/runner.go`.
6. Normalize the delivered QC system prompt at `prepareQCPhase` assembly so the inherited
   host verdict clause becomes blocker-only, and state the same blocker-only rule in the QC
   start/continuation/truncation guidance.
7. Add positive/negative/backward-compat/adversarial tests and update in-scope existing fixtures.

## Old-Path Parity Table
| Existing Path / Contract | Preserved Behavior | Production Caller | Test |
| --- | --- | --- | --- |
| `QCSeverityBlocker = "blocker"` | Unchanged constant; default when severity omitted; blocks `pass`, enables `revise` | `internal/session/qc_ledger.go` `normalizeQCSeverity` / `issueSeverity` | `TestQCLedgerOmittedSeverityIsBlockerAndSuggestionOnlyPasses` (updated with realistic_trigger) |
| `QCSeveritySuggestion = "suggestion"` | Unchanged; non-blocking; `revise` rejected | `internal/session/qc_ledger.go` `issueSeverity` / `SubmitVerdict` | `TestQCLedgerSeverityControlsVerdictsAndDowngrade` |
| `OpenIssues` atomic validation | Unknown criterion/code/message rejects whole batch without consuming `next_seq` | `nib/session/protocol_tools.go` `qcOpenIssuesHandler` -> `ledger.OpenIssues` | `TestQCLedgerInvalidSeverityRejectsWholeBatchWithoutConsumingSequence` + `TestQCLedgerBlockerRequiresRealisticTriggerAtomically` |
| `Restore` legacy snapshots | Missing `severity` defaults to blocker; missing `realistic_trigger` still restores | `internal/session/qc_ledger.go` `Restore` | `TestQCLedgerLegacySnapshotDefaultsSeverityAndRejectsUnknownSeverity` + `TestQCLedgerLegacySnapshotWithoutRealisticTriggerRestores` |
| `sofa_qc_list_issues` JSON output | Existing fields (`id`, `criterion`, `code`, `severity`, `status`, `path`, `message`, `evidence`, `repair_hint`, `opened_round`, `resolved_round`) unchanged; additive `realistic_trigger` (`omitempty`) | `nib/session/protocol_tools.go` `projectQCListIssue` | `TestQCListIssuesDefaultOpenAndAllFiltering` + `TestQCListIssuesProjectsRealisticTrigger` |
| `FormatHistoryForPrompt` format | Existing headings/fields unchanged; additive `- Realistic trigger:` line only when non-empty | `internal/session/qc_ledger.go` `FormatHistoryForPrompt` | `TestQCLedgerSnapshotRestoreAndHistoryAreStable` + `TestQCLedgerBlockerRequiresRealisticTriggerAtomically` |
| `FormatArbitratorExpertPrompt` ledger rendering | Existing fields/sections unchanged; additive per-issue `- Severity:` line (normalizing omitted severity to `blocker`) and additive `- Realistic trigger:` line only when non-empty | `internal/session/arbitration_prompts.go` `FormatArbitratorExpertPrompt` | `TestFormatArbitratorExpertPrompt`, `TestFormatArbitratorExpertPromptOmitsEmptyRealisticTrigger`, `TestFormatArbitratorExpertPromptRendersSeverityPerIssue` |
| `DowngradeIssue` | Still requires an open blocker and converts to suggestion | `nib/session/protocol_tools.go` `qcResolveDisputesHandler` | `TestQCLedgerSeverityControlsVerdictsAndDowngrade` |
| QC system prompt verdict rule | Inherited host legacy clause rewritten to blocker-only at QC assembly; idempotent when already blocker-only | `nib/session/runner.go` `prepareQCPhase` / `normalizeQCVerdictContract` | `TestQCVerdictPromptContract_BlockerOnly` |
| QC start/continuation prompts | Existing task prompt preserved; additive severity/trigger guidance stating pass requires zero open blockers and revise requires at least one open blocker | `nib/session/runner.go` `RunQCPhase` / `qcProtocolReminderPrompt` | `TestQCVerdictPromptContract_BlockerOnly` |

## Approved Prerequisite Test-Fixture Repairs
Per explicit human direction (waiving QC-001 for fixture-only changes), the following pre-existing
test fixtures were repaired so the repository quality gate passes; zero production code outside
`nib/session/` and `internal/session/` was changed:
- `internal/server/nib_proxy_test.go`: restored the `WorkerDead` stub on
  `nibTestServerTaskClient` so it satisfies `nib/server.TaskClient`.
- `internal/legacy/node/node_test.go`: added `realistic_trigger` to blocker issue fixtures.
- `internal/worker/runner/*_test.go` (7 files): added `realistic_trigger` to blocker issue fixtures
  and defaulted triggers in the QC negotiation test helper.

## Risks
- Out-of-scope production code remains untouched; only the human-approved fixture files above
  differ outside `nib/session/` and `internal/session/`.
