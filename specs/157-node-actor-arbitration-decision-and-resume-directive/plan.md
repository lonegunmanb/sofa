# Implementation Plan — Slice 157

**Blueprint**: `docs/stage10/157-node-actor-arbitration-decision-and-resume-directive.md`
**Spec**: `spec.md`

## 1. Touch points (blueprint file list only)

| Layer | File | Change |
| --- | --- | --- |
| DTO | `internal/worker/runner/types.go` | `ArbitrationDirectiveAction` + 4 constants, `ArbitrationResumeDirective`, `NodeExecutionRequest.ArbitrationDirective/ArbitrationCompleted` |
| Dispatch DTO | `internal/worker/daemon/daemon.go` | `StartNodeRequest.ArbitrationDirective/ArbitrationCompleted` and verbatim copy into `NodeExecutionRequest` |
| Card types | `internal/actor/node/types.go` | `DecisionKindArbitration`, `ArbitrationDecisionContext`, `DecisionCard.Arbitration` |
| Actor | `internal/actor/node/actor.go` | `pendingArbitrationDirective`/`arbitrationCompleted` state, deep clone, `buildDecisionCard` arbitration case, `SubmitDecision` arbitration case, board-chat gates, cleanup in `ReportNodeOutcome`/`ResetForRerun`/`AdvanceForRework`, `buildDaemonStartNodeRequest` forwarding |
| Tests | `internal/actor/node/arbitration_decision_test.go` (new) | Red cases for build, all options, both sentinels, board gates, cleanup timing, crash retention, dispatch forwarding |

No other file is modified.

## 2. Frozen behavior details

- `buildDecisionCard` checks `ArbitrationDecision` before `DecisionRequest`, so a payload can never
  degrade into a free-text card.
- Options are derived only from `IsOverrideConfirm`; `Recommended` is `approve_e2` only for the
  override confirmation, empty for the split verdict.
- Category is `session.DecisionCategoryReleaseGate`; tags are normalized to
  `["qc","duo-review"]` (hyphen, never underscore).
- Every arbitration validation error wraps `ErrInvalidInput` **and** `ErrInvalidDecision`, which the
  existing REST translation turns into `400 Bad Request`.
- The directive is built from card facts only: `adopt_*` copy the chosen expert's
  `RemediationPlan` and trimmed `answer_text`; `approve_e2` copies the e2 `ResultJSON`;
  `clarify_and_rework` requires and stores trimmed `answer_text`.
- Board chat is gated through a new `isSubmitDecisionOnlyKind` helper (trap kinds + arbitration);
  trap conversation semantics (`WaitForConfirmation`) stay unchanged.
- The directive is cleared on a new `WAITING_HUMAN`, `SUCCEEDED`, `FALLBACK_TRIGGERED` and `FAILED`;
  `ArbitrationCompleted` survives those transitions and is only cleared by `ResetForRerun` /
  `AdvanceForRework`. `OnWorkerDead` clears neither.
- `buildDaemonStartNodeRequest` copies persisted state after the RUNNING commit, so the directive is
  attached to the same epoch that now owns it.

## 3. Red → Green evidence

New failing tests (`internal/actor/node/arbitration_decision_test.go`):

1. `TestNodeActor_ReportNodeOutcomeBuildsArbitrationCard` (override + split option sets,
   category, tags, payload mirroring, precedence over `DecisionRequest`)
2. `TestNodeActor_SubmitDecisionArbitrationRejectsInvalidOptions` (unknown option and
   adopt-on-override, both sentinels, HTTP-400 contract text)
3. `TestNodeActor_SubmitDecisionArbitrationClarifyRequiresAnswerText`
4. `TestNodeActor_SubmitDecisionArbitrationAdoptExpertPersistsDirective`
5. `TestNodeActor_SubmitDecisionArbitrationApproveE2PersistsResultJSON`
6. `TestNodeActor_ArbitrationPendingBlocksBoardChat`
7. `TestNodeActor_ArbitrationDirectiveCleanupTiming` (new `WAITING_HUMAN` clears directive, keeps
   completed; terminal clears; reset/rework clears both; `OnWorkerDead` keeps both)
8. `TestNodeActor_DispatchForwardsArbitrationDirective`

## 4. Risks and mitigations

- **Double resume**: the arbitration branch reuses the single `state.CurrentEpoch++` path, so no
  trap-style zero-slot branch can be mixed in.
- **Stale replay**: the directive is cleared before a new pause is persisted, so e3 asking another
  question cannot re-enter `approve_e2`.
- **Chat bypass**: both ingress paths and the legacy auto-answer helper are hardened.
- **Backward compatibility**: every new branch is keyed on the arbitration kind/payload; all other
  cards keep byte-identical behavior, verified by the existing `internal/actor/node` suite.
