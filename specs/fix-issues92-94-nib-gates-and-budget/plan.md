# Implementation Plan: Shared `nib/session` Gate, Read-Budget, and Fact-Ledger Fixes

**Feature**: `fix-issues92-94-nib-gates-and-budget`
**Scope**: `nib/session/**`, `nib/harness/runtime/**`, and `specs/fix-issues92-94-nib-gates-and-budget/**`, plus the human-approved stale Scenario 08 expectation update in `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go`.

## Technical Approach

1. Characterize current failures with focused tests before production changes: concurrent event-fallback release, advisory retention under `supportsPostToolContext=false`, inline deny folding, verifier exit-code refill, scratchpad cap and gate boundaries, zero-token stop tools, read/write classification, and fact path keys.
2. Mark authoritative PostToolUse completion before launching async settlement, then gate alias lookup behind `!isEventFallbackPostInput(input)` and extend `gateToolFamily` with shell aliases.
3. Correct pending-advisory consumption and inline deny folding while keeping `blindDenyKey()` clean and `AdditionalContext` unchanged.
4. Add `SettleWithExitCode` and `verifierQualifiesForRefill`, thread exit metadata through provisional settlement and reconciliation, and preserve the existing zero-token verifier escape-hatch ordering.
5. Add a per-digest bounded scratchpad tracker to `CappedReadOnlyBucket` with pure helper membership checks, carry `exemptScratchpad` on `inFlightReadRecord`, and apply exemptions at admission, settlement, handoff, and Gate 1 without bypassing any other gate. Add zero-token stop-tool handling.
6. Update Gate 1, the read-only allowlist, write-tool recognition, probation denial wording, and fact path keys.
7. Run targeted tests, `go vet`, `nibboundary`, and `go run ./scripts/check-go-quality.go`; record concise evidence in `summary.md` and `/.sofa/artifacts/summary.md`.

## Constitution Check

- **No Spec, No Code**: Artifacts are created before production edits.
- **TDD**: Characterization tests are added and run red before implementation.
- **Pure Core**: All logic remains in pure `nib/session` state machines; no Git or process execution is introduced.
- **NIB001/NIB002 / Hookspurity**: No new imports outside allowed `nib` dependencies; no `internal` imports.
- **Quality Gates**: Split helpers keep `funlen <= 80` and `gocognit <= 30`; no lint suppressions.
- **Parallel Isolation**: Only `nib/session/**`, `nib/harness/runtime/**`, and this spec directory are modified.

## Key Design Decisions

- Represent scratchpad exemptions as an explicit per-digest count with a constant cap of `8`; only `Admit` decides exemption, and `PostToolUseContext` honors the stored flag so the decision cannot drift between pre and post hooks.
- Keep `isReadOnlyBuiltInTool` as the strict Stage 11 sidecar allowlist and keep the broader scratchpad list separate.
- Preserve `Settle` compatibility by delegating to the exit-code-aware method.
