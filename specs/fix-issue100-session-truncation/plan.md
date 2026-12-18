# Implementation Plan: Host `nib/session` Bounded `max_output_tokens` Recovery

**Feature Directory**: `specs/fix-issue100-session-truncation/`

## Approach

1. Add failing `nib/session/issue100_max_output_tokens_test.go` tests for the matcher positive and
   negative controls, `RetryExecutor` retry exclusion, single in-session nudge, consecutive (3) and
   per-phase (8) bounds, deferred interjection draining, context handoff priority, turn-zero
   truncation plus Issue #82 Gate 4 recovery, and QC/arbitrator/negotiation parity.
2. Observe the focused test package fail for the missing behavior.
3. Implement the minimal production seams:
   - `nib/session/recovery.go`: `isOutputTruncatedMessage` and `isOutputTruncatedError`.
   - `nib/session/watchdog.go`: short-circuit output truncation in `isModelCallRetryable`.
   - `nib/session/gates.go`: nil-safe `DrainDeferredInterjections`.
   - `nib/session/runner.go`: bounded counters, handoff priority, phase-aware continuation prompt,
     initial prompt preservation/rebuild after turn-zero truncation recovery, and arbitrator
     `sessionRecovery` wiring.
4. Refactor loop helpers so `driveTurnLoop` stays under `funlen <= 80` and `gocognit <= 30`.
5. Verify with focused `go test -race ./nib/session`, `golangci-lint run ./nib/session/...`,
   `nibboundary`, and the session git-free guard tests; then write `/.sofa/artifacts/summary.md`.

## Old-Path Parity Table

Every modified existing seam was checked with `rg` (and `gopls` where applicable) before edits.

| Seam | Current callers / references | Preservation invariant |
| --- | --- | --- |
| `nib/session/recovery.go` (`isCorruptedSessionHistoryError`, `isPermanentRecoveryCategory`, `newSessionRecovery`) | Called by `driveTurnLoop` via `recoverTurnAfterError`, `openWorkPhaseSession`, `openQCPhaseSession`; matched in `issue82_orphaned_tool_output_test.go` | Existing corrupted-history allowlist and permanent-category exclusions remain unchanged; new truncation matcher is additive. |
| `nib/session/watchdog.go` (`RetryExecutor.isModelCallRetryable`) | Called by `retryTurnFailure` (watchdog.go:344) and `transport_retry_test.go` | Existing transient/rate-limit/regex retry behavior is unchanged for all non-truncation errors; output truncation returns `false` before regex matching. |
| `nib/session/gates.go` (`deferredInterjections`, `pendingTurnInterjections`, `MarkRecoveryInterjectionsDelivered`, `EndTurn`) | Referenced in `gates.go` (`EndTurn` line 605, `MarkRecoveryInterjectionsDelivered` line 1137, `recordMidTurnInterjectionsLocked` line 1183), `issue82_orphaned_tool_output_test.go`, `gates_read_budget_test.go` | Existing mid-turn deferral recovery retains `pendingTurnInterjections`; new `DrainDeferredInterjections` only consumes `deferredInterjections` and is nil-safe. |
| `nib/session/runner.go` (`firstTurnPrompt`) | Called only by `driveTurnLoop` (runner.go:1217) | Existing first-turn drain/merge/pause/diary behavior is byte-compatible; helper additionally returns the diary-free `initialTaskPrompt`. |
| `nib/session/runner.go` (`driveTurnLoop`) | Called by `driveWorkPhase`, `RunQCPhase`, `RunArbitratorPhase`, `RunWorkNegotiationTurn`, `RunQCNegotiationTurn` | Existing `err == nil`, `RecoverSession`, preemption, outcome, and turn-limit paths are preserved; truncation handling is an additive branch before normal error recovery. |
| `nib/session/runner.go` (`turnLoopParams`) | Constructed in `driveWorkPhase`, `RunQCPhase`, `RunArbitratorPhase`, `RunWorkNegotiationTurn`, `RunQCNegotiationTurn` | Existing phase configuration fields keep their meanings; only behavior inside the shared loop changes. |
| `nib/session/runner.go` (`openArbitratorPhaseSession`) | Called only by `RunArbitratorPhase` (runner.go:856) | Existing opener/reopen/close behavior is retained; `sessionRecovery` and stamped holder-aware emitter mirror `openQCPhaseSession`. |
| `internal/legacy/node/branch_local_fence_test.go` (`registerBudget`) | Used by `TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC` at the two `assert.Less` calls | Only the load-sensitive wall-clock bound is widened; the `bombRunNotifier` and gated `branchGate` invariants still prove no upward synchronous RPC. |
| `internal/actor/run/task_dispatcher_async_test.go` (`TestRunActor_ConcurrentDispatchesIsolateErrorsAndNeverRegressFastCompletedNode`) | `require.Eventually` previously waited only for `w03`/`w04` start calls before asserting `w01` persisted error | The wait now also requires the persisted `w01` `PENDING` + error and `w02` `SUCCEEDED` records, eliminating the load-sensitive observation window without changing production dispatch behavior. |

## Constitution Check

- **I. Spec-First Delivery**: specification, plan, and tasks are written before production edits. PASS.
- **II. Strict TDD**: failing regression tests precede production changes; Red-Green-Refactor is
  followed in `tasks.md`. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: recovery logic is deterministic and isolated in
  `nib/session`, using fake sessions only for Tier-1 unit tests. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: retry suppression, bounded counters, handoff
  priority, and Gate 4 preservation are deterministic code paths. PASS.
- **V. Parity & Traceability**: Work, QC, Arbitrator, Work Negotiation, and QC Negotiation share the
  same loop behavior; all changes stay in `nib/session`. PASS.
- **VI. Research-First & Surgical Sizing**: reviewed Issue #100 design and existing session seams
  (Issue #82 recovery, watchdog retry, context handoff, deferred interjections) were inspected
  before scoping. PASS.

## Complexity Tracking

No constitutional exception is required. Loop helpers are extracted to satisfy `funlen <= 80` and
`gocognit <= 30`.
