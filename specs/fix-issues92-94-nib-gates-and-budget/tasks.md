# Tasks: Shared `nib/session` Gate, Read-Budget, and Fact-Ledger Fixes

- [x] T001 Add red characterization tests for event-fallback sibling reservations and tool-family aliases in `nib/harness/runtime` and `nib/session`.
- [x] T002 Add red tests for advisory retention at `supportsPostToolContext=false` and inline deny context folding without blind-deny-key pollution.
- [x] T003 Add red tests for `SettleWithExitCode` and `verifierQualifiesForRefill` across settlement, provisional refill, and reconciliation paths.
- [x] T004 Add red tests for bounded scratchpad exemptions, digest reset, gate boundaries, and zero-token stop tools.
- [x] T005 Add red tests for Gate 1, read-only allowlist, write-tool list, probation denial text, and fact path keys.
- [x] T006 Implement fallback reservation protection and shell family aliases.
- [x] T007 Implement advisory consumption guard and inline deny folding.
- [x] T008 Implement exit-code-aware verifier refill.
- [x] T009 Implement bounded scratchpad bookkeeping/UI exemptions and stop-tool zero-token handling.
- [x] T010 Implement Gate 1, read-only allowlist, write-tool classification, denial wording, and fact path keys.
- [x] T011 Update `TestGateController_PendingAdvisorySingleShotAcrossConcurrentPreToolUse` and the approved stale Scenario 08 expectation in `internal/worker/runner`; run targeted tests and `go run ./scripts/check-go-quality.go`; record evidence and finalize summary.
