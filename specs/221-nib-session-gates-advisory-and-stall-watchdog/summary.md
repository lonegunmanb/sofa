# Slice 221 Summary

## Scope

Implemented Stage 12b Slice 221 within `nib/session/**` and the slice spec directory. No changes were made to `internal/**`, `plugins/**`, or `nib/worker/**`.

## QC Blocker Fixes

- QC-001 (hook binding): `assembleSessionConfig` binds both `PostToolUseHook` and `PostToolUseContextHook`, covering Work, QC, and arbitrator sessions. The regression test builds a Work config through `prepareWorkPhase`, applies the runtime's `PostToolUseContextHook`-first precedence, and verifies the third read is denied at `ReadOnlyCallCap=2` with `CallsSinceLastMutation()==2`.
- QC-002 (single settlement): `PostToolUseContext` correlates terminal reports with the live admitted reservation through `releaseNonHostCompletionLocked` and one-shot `settledReadCalls` markers, so event-fallback, definitive, and alias reports settle bucket/dedup state exactly once. Definitive failure still rolls reserved tool quota back exactly once.
- QC-003 (read-only phase exemption): QC and arbitrator phases force read-only `GateController` context from the phase itself, independent of optional role labels or `BaseSession.PermissionMode`, while `SnapshotReadDedup` remains active.
- QC-004 (advisory early returns): every inline final `PreToolUse` allow/denial consumes the pending advisory once under `g.mu`, including drain-error denials and same-ID retry allows.
- QC-005 (anonymous dedup): anonymous read metadata is preserved in `anonReadMeta` separately from named calls and reconciled only for anonymous completions; anonymous posts never borrow named reservation metadata.
- QC-006 (stale metadata): shared `cleanupNonHostLocked` (`EndTurn` / `AbortTurnCleanup`) clears `inFlightReadMeta`, `anonReadMeta`, `settledReadCalls`, and pending post-completion state with the reservation maps.
- QC-007 (probation loss): quota reservation precedes read-budget admission on both channels, read-guard denials roll reserved quota back, and quota denials never spend a probation pass.
- QC-008 (baseline warning): `openWorkPhaseSession` installs the event relay before `SeedWorkspaceBaseline`, so an initial snapshot error reaches `WorkSessionConfig.OnEvent` while the session still completes.
- QC-009 (event-first advisory delivery): event fallback requests are distinguished by the runtime's synthetic `event-<ToolCallID>` hook ID. Synchronous advisories are retained in `pendingPostCompletion` keyed by canonical call/alias IDs and delivered exactly once in the definitive `PostToolUseAck`; if no definitive report arrives, `consumePendingAdvisoryLocked` drains them into the next `PreToolUse` allow context or denial reason. Physical bucket/dedup settlement remains one-shot via `settledReadCalls`.
- QC-010 (failed verifier refill): event-first verifier refills record the pre-refill digest, tokens actually added, prior probation count, and prior verifier-credit value. A matching definitive failure removes only that attempt's unconsumed refill, restores probation and successful-verifier credit, and applies one no-progress charge (zero tokens and incremented stalled-call count for an exhausted bucket). A changed workspace digest supersedes the provisional refill so later physical progress is never undone.
- QC-011 (turn-end advisory loss): `cleanupNonHostLocked` drains undelivered advisories from `pendingPostCompletions` into `pendingAdvisoryContext` before clearing the per-call map, so an event-only completion at turn end still delivers its warning exactly once on the next decision while per-call read metadata is cleared.
- QC-012 (failed verifier stale stall): definitive verifier failure reconciliation now recomputes the post-commit stall advisory after its no-progress charge and replaces the provisional stall text in both the synchronous `PostToolUseAck` and the buffered next-`PreToolUse` advisory, including the 45-call soft and 60-call hard threshold crossings.
- QC-013 (stale snapshot reset): workspace probe samples receive a monotonic sequence before I/O, and both non-host and host settlement paths apply only newer digests. An older probe completing after a newer mutation cannot roll back the stored digest, refill tokens, reset `CallsSinceLastMutation`, or clear duplicate-read history; QC-015 further prevents obsolete different-digest completions from touching newer-snapshot accounting at all.
- QC-014 (QC negotiation exemption): `prepareQCNegotiation` now builds its `GateController` with a `qc-negotiation` role fallback and `PermissionMode: read_only`, independent of optional `SessionRole` or `BaseSession.PermissionMode` metadata, while `SnapshotReadDedup` remains active. `TestQCNegotiationAssembledHooksExemptReadCapButKeepDedup` exercises the assembled pre/post hooks for both defaults and explicit read-only settings, admits more than 35 distinct reads, and denies the third identical read.
- QC-015 (stale completion scoping): `resolveWorkspaceSnapshotLocked` distinguishes a missing probe from a known obsolete snapshot by comparing a superseded probe's digest against the latest accepted digest. Obsolete completions now skip bucket settlement, verifier refills, stall accounting, and duplicate-read recording on both non-host and host channels, while missing probes and same-digest concurrent completions still account against the current snapshot. `TestGateController_StaleCompletionAccountingScopedToSnapshot` covers a delayed verifier across a mutation, delayed non-host and host reads across a mutation, and concurrent unchanged-snapshot accounting.

## Implementation Files

- `nib/session/gates.go`: read-budget state including the last accepted workspace digest, one-shot completion release, settled-call markers, pending post-completion state, quota-before-read-guard ordering with rollback, advisory consumption on early returns, and turn cleanup.
- `nib/session/gates_read_budget.go`: workspace sampling and snapshot scoping, admission guards, tracked provisional verifier settlement and reconciliation, event-first advisory retention/drain, and host/non-host settlement.
- `nib/session/read_budget.go`: shared read-only permission-mode constant.
- `nib/session/checkpoint_watchdog.go`: post-commit stall thresholds, handoff-draining exemption, call-count-aware warnings, and payload reporting.
- `nib/session/runner.go`: hook binding in `assembleSessionConfig`, Work relay timing before baseline seeding, and inherent read-only gate contexts for QC/arbitrator and QC negotiation.
- `nib/session/gates_read_budget_test.go`: original Slice 221 tests plus QC-001 through QC-015 regressions, including event-first allow/deny delivery, failed-verifier rollback and stall replacement, event-only turn-cleanup delivery, delayed-probe ordering, assembled negotiation exemption with dedup, and stale-completion snapshot scoping across both settlement channels.
- `nib/session/checkpoint_watchdog_test.go`: post-commit stall, continuous-edit zero-false-positive, and handoff exemption coverage.

## Verification

- `go test ./nib/session/... ./internal/session/... -count=1` — passed.
- `go test -race ./nib/session/... -count=1` — passed.
- `go run ./cmd/hookspurity ./nib/...` — passed.
- `go run ./scripts/check-go-quality.go` — passed (exit 0; repo-wide tests, `golangci-lint` hard gates including `funlen`/`gocognit` with 0 issues, and NIB boundary checks including `TestProductionFilesNeverInvokeGit`).
- QC-009/QC-010 regressions (`TestGateController_EventFallbackAndDefinitivePostSettleOnce`, `TestGateController_EventFallbackAdvisoryReachesNextPreToolDecision`, `TestGateController_EventFirstVerifierFailureReversesProvisionalRefill`, `TestGateController_EventFirstVerifierFailurePreservesLaterProgress`, `TestGateController_EventFirstDefinitiveFailureRollsBackQuotaOnce`) — passed in normal and race runs.
- QC-011/QC-012/QC-013 regressions (`TestGateController_EventOnlyAdvisorySurvivesTurnCleanup`, `TestGateController_EventFirstFailedVerifierUpgradesStallWarning`, `TestGateController_StaleProbeDoesNotResetBudget`) — passed in targeted normal/race runs and the full session suites.
- QC-014/QC-015 regressions (`TestQCNegotiationAssembledHooksExemptReadCapButKeepDedup`, `TestGateController_StaleCompletionAccountingScopedToSnapshot`) — passed in targeted normal/race runs, full session suites, and the session race suite.
- `go run ./cmd/nibboundary ./nib/...` and `TestProductionFilesNeverInvokeGit` — passed.
- `gofmt -l` on modified Go files — clean.
