# Implementation Plan — Slice 154

**Blueprint**: `docs/stage10/154-arbitration-protocol-tool-and-routing-engine.md`
**Spec**: `spec.md`

## 1. Touch points (exactly the blueprint's 6-file list)

| Layer | File | Change |
| --- | --- | --- |
| Domain | `internal/session/arbitration.go` (new) | `ArbitratorEvidence`, `ArbitratorOpinion`, `ArbitrationAction`, `DuoReviewInput`, `DuoReviewOutcome`, `ValidateArbitratorOpinion`, `EvaluateDuoReview`, `ArbitratorOpinionToolName`, verdict/split constants, normalization helpers |
| Prompts | `internal/session/arbitration_prompts.go` (new) | `FormatArbitratorExpertPrompt`, `FormatArbitrationReworkPrompt` (physical `RepairHint` strip), `FormatFreshQCArbitrationNotice` (truncated diff + human decision) |
| Ledger | `internal/session/qc_ledger.go` | `SupersedeAllOpenIssues(reason, round) int`; `ArbitrationExecuted` / `PendingFreshQC` persisted in `qcLedgerSnapshot` with `MarkArbitrationExecuted` / `ArbitrationExecuted` / `PendingFreshQC` accessors |
| Tools | `internal/session/protocol_tools.go` | `sofa_arbitrator_submit_opinion` spec + schema + handler; `ArbitratorProtocolTools`; `ArbitratorOpinionState` |
| Runner | `internal/session/runner.go` | `ArbitratorSessionConfig`, `ArbitratorResult`, `RunArbitratorPhase`, `arbitratorProtocolReminderPrompt` |
| Tests | `internal/session/arbitration_test.go` (new) | 100% branch table tests for validation, all six routes, ledger supersede/flags, prompt red lines, tool handler and `RunArbitratorPhase` protocol retry |

No other file is touched.

## 2. Routing contract (frozen)

```text
gatekeepers != pass                       -> error "gatekeepers did not pass"
overrule + overrule, no human confirm     -> pass_override
overrule + overrule, human confirm        -> confirm_override_human
uphold + uphold, equal normalized sets    -> proceed_e3
uphold + uphold, unequal normalized sets  -> escalate_split_human (criteria_mismatch)
any mixed verdict                         -> escalate_split_human (verdict_conflict)
```

Normalization is `TrimSpace` → drop empties → dedupe → ascending sort. `EvaluateDuoReview` is
defensive: an unexpected verdict value falls into the mixed-verdict split path instead of
panicking; `ValidateArbitratorOpinion` is the gate that rejects it before routing.

## 3. Red → Green evidence

Red tests are written first in `internal/session/arbitration_test.go`:

- `TestValidateArbitratorOpinion` — table over every frozen error message plus normalization.
- `TestEvaluateDuoReviewRoutes` — all six table rows plus the Gatekeeper veto error.
- `TestQCLedgerSupersedeAllOpenIssues` — pass deadlock release, resolution evidence, flag
  lifecycle and snapshot/restore round-trip.
- `TestFormatArbitratorExpertPrompt` — Spec/criteria/Gatekeeper ledger/tool instruction and no
  sibling-expert leak.
- `TestFormatArbitrationReworkPromptStripsRepairHint` — `DO_NOT_LEAK_OLD_QC_HINT_XYZ` sentinel.
- `TestFormatFreshQCArbitrationNotice` — diff truncation and human decision declaration.
- `TestArbitratorProtocolTool` — role force-overwrite, accepted and rejected submissions.
- `TestRunArbitratorPhaseRetriesThenAccepts` and
  `TestRunArbitratorPhaseExhaustsProtocolAttempts`.

Then the Green implementation in blueprint order, followed by `gofmt -w internal/session`,
`go vet ./...`, `go test ./... -count=1`, `go run ./scripts/check-go-quality.go`.

## 4. Risks and mitigations

- **Protocol reminder precedence**: `driveTurnLoop` prefers checkpoint/human-pause prompts; the
  arbitrator reminder only replaces the generic "no business tool" continuation, so a failed
  submission still advances `protocolAttempts` through `RejectedHandoffs`.
- **Ledger lock ordering**: `SupersedeAllOpenIssues` mutates under the existing mutex and reuses
  `cloneQCIssue`, so snapshots stay defensive and concurrent riders cannot observe a torn open
  list.
- **Diff truncation**: `FormatFreshQCArbitrationNotice` cuts at a byte cap and repairs a split
  UTF-8 tail, so prompts stay valid UTF-8 for the plugin boundary.
