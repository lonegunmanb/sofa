# Summary: Shared `nib/session` Gate, Read-Budget, and Fact-Ledger Fixes

Consolidated the shared fixes from GitHub Issues #92 (B.1, B.3), #93 (B.1-B.3), and #94 (B.1-B.2) within `nib/session` and `nib/harness/runtime`.

## Changes

- **Event-fallback reservation protection**: `nib/harness/runtime/client.go` now marks `toolCompleted[callID]` before launching the async PostToolUse hook. `nib/session/gates.go` restricts `event-*` fallback completion to exact `ToolCallID` matching (no alias lookup), while preserving unique-reservation alias reconciliation for non-fallback PostToolUse. Extended `gateToolFamily` with `powershell`, `pwsh`, `sh`, and `cmd`.
- **Advisory retention and deny folding**: `consumePendingForAllowLocked` preserves `pendingAdvisoryContext` when `!supportsPostToolContext` or when feedback is not inline, so advisories are delivered once via the next `sofa_*` host tool response or inline deny. `PreToolUse` now deduplicate-folds `AdditionalContext` onto `DenyReason` after `recordBlindDenyLocked`, keeping `AdditionalContext` unchanged and `blindDenyKey()` clean.
- **Failing verifier refill**: Added `CappedReadOnlyBucket.SettleWithExitCode` (`Settle` delegates with `hasExitCode=false, exitCode=0`) and `verifierQualifiesForRefill` (`succeeded || (hasExitCode && exitCode >= 0 && exitCode != 126 && exitCode != 127)`). Wired through direct settlement, provisional settlement, and event-first reconciliation without changing `admitAtZeroLocked` first-verifier ordering.
- **Bounded scratchpad exemptions**: Added a per-digest cap of 8 case-insensitive bookkeeping/UI-progress tools (Claude, Copilot, AGY lists), reset on digest change. Under-cap calls mark `exemptScratchpad`, skip read-bucket settlement and `callsSinceLastMutation`, avoid probation and handoff-grace/forced-handoff impact, and pass Gate 1, while Gate 2/2b/3, negotiation lock, and `isReadOnlyBuiltInTool` still apply. Beyond the cap they degrade to normal accounting. `stop_bash`/`stop_powershell` at zero tokens no longer burn probation but still count as calls.
- **Gate 1 and classification**: Gate 1 allows `ToolCategoryRead` and unspecified `isReadOnlyBuiltInTool` tools (plus under-cap scratchpad tools). `isReadOnlyBuiltInTool` adds only pure local workspace read tools, preserving the Stage 11 sidecar boundary. `isKnownWriteTool` adds structured write tools without `str_replace_editor`; zero-token fallback is limited to write category or unspecified known-write tools. Probation denial keeps `Explicit file-writing shell commands` and mentions structured write tools. `factPathKeys` adds `notebook_path`, `AbsolutePath`, `DirectoryPath`, `SearchPath`, and `CodeFile`.
- **Tests**: Updated `TestGateController_PendingAdvisorySingleShotAcrossConcurrentPreToolUse`; added unit coverage in `nib/harness/runtime/client_tool_completion_test.go`, `nib/session/issues92_94_gates_test.go`, and `nib/session/issues92_94_budget_test.go`. With explicit human approval, updated the stale Scenario 08 expectation in `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` to match the new non-context advisory-retention contract.

## Verification

- `gofmt -l nib/session nib/harness/runtime internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` -> clean.
- `go test ./nib/session ./nib/harness/runtime -count=1` -> pass.
- `go test ./internal/session -count=1` -> pass.
- `go test ./internal/worker/runner -run 'Test.*Sidecar|TestSidecar' -count=1` -> pass.
- `go run ./scripts/check-go-quality.go` -> pass (0 lint issues, incremental mode 37 affected packages including `internal/session`, `internal/worker/runner`, and `nib/session`).
