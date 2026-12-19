# Tasks 219

- [x] T001 Add `QCSeverityNit` and `RealisticTrigger` fields to `nib/session/qc_ledger_types.go`
- [x] T002 Export `QCSeverityNit`, accept `nit` in `normalizeQCSeverity`, enforce atomic `realistic_trigger` requirement in `OpenIssues`, persist/render it, keep `nit`/`suggestion` non-blocking in `internal/session/qc_ledger.go`
- [x] T003 Update `sofa_qc_open_issues` schema/description and `sofa_qc_list_issues` output projection in `nib/session/protocol_tools.go`
- [x] T004 Render per-issue normalized severity (`- Severity:`), render `- Realistic trigger:` when non-empty, and strengthen pragmatic overrule standard in `internal/session/arbitration_prompts.go`
- [x] T005 Inject built-in QC severity/realistic-trigger guidance and blocker-only verdict contract into QC start/continuation prompts, and normalize the inherited QC system prompt clause in `nib/session/runner.go`
- [x] T006 Add `internal/session/qc_ledger_nit_trigger_test.go` covering nit pass/revise, atomic blocker rejection, legacy snapshot compat, history rendering
- [x] T007 Extend `nib/session/qc_list_issues_test.go` for realistic_trigger projection, nit schema enum, and open-issues schema description
- [x] T008 Extend `internal/session/arbitration_test.go` for realistic trigger rendering and pragmatic overrule wording
- [x] T009 Update in-scope existing test fixtures for the new blocker `realistic_trigger` contract
- [x] T010 Add `internal/session/qc_verdict_prompt_contract_test.go` table-driven regression through `RunQCPhase` covering both prompt channels and registered host handlers
- [x] T011 Run targeted/race tests, nibboundary and golangci-lint
- [x] T012 Restore human-approved prerequisite test-fixture repairs (fixture-only, QC-001 waived): `WorkerDead` stub in `internal/server/nib_proxy_test.go` plus `realistic_trigger` fixtures in `internal/legacy/node/node_test.go` and `internal/worker/runner/*_test.go`
