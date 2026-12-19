# Issue #132 Implementation Plan

## Design

### Prompt surface (`internal/worker/runner/revise_triage.go`)

- Add constants `reviseTriageWorkerSummaryMaxBytes = 12 << 10`, `reviseTriageGitDiffSummaryMaxBytes = 24 << 10`, `reviseTriagePriorDecisionsMaxBytes = 8 << 10`.
- Add optional `WorkerSummary`, `GitDiffSummary`, `PriorHumanDecisions` fields to `ReviseTriagePromptInput`.
- In `BuildReviseTriagePrompt`, emit each new fence only when `strings.TrimSpace` is non-empty, capped via `writeUntrustedFence` (which performs tag-injection escaping and UTF-8-safe truncation).
- Add the untrusted-claim rule for `<untrusted_worker_summary>` and the sharpened keep/downgrade rubric.

### Host collection and wiring (`internal/worker/runner/revise_triage_phase.go`)

- `runReviseTriageGate` resolves `SecretRedactorFromContext(ctx)`, collects all three values, scrubs each with `scrubReviseTriageField`, and forwards them to `r.deps.ReviseTriage.Complete`.
- `collectReviseTriageWorkerSummary` combines `runState.lastWorkSummary` with a bounded `summary.md` read from `st.roots.artifactsDir`, deduplicating identical content.
- `collectReviseTriageGitDiff` validates workspace/base/head SHAs, exits early when head equals base, runs:
  1. `git diff --stat` capped at 8 KiB (within the 24 KiB total budget);
  2. `git diff -U3 <base> <head> -- <issue paths>` with remaining budget.
  Any error, non-valid SHA, or missing adapter returns `""` (fail-open).
- Git diff execution uses `exec.CommandContext`, `core.quotepath=false`, `--no-color`, `--no-ext-diff`, stderr capture, and `io.LimitReader(limit+1)` to bound memory.
- `collectReviseTriagePriorHumanDecisions` aggregates `formatBoardDecisionContext(st.boardConversation)`, operator directive + human-approved plan from `st.directive`, and `freshQCHumanDecision`/`freshQCHumanPlan`.

### Worker summary retention (`run_state.go`, `run_phases.go`)

- Add `lastWorkSummary string` to `runState`.
- In `absorbWorkResult`, store trimmed non-empty `workRes.Outcome.Summary` so the latest worker completion summary is available to the triage gate even after later phases.

## Old-Path Parity Table

| Existing behavior/caller | New behavior/guard | Production caller | Test |
| --- | --- | --- | --- |
| `ReviseTriagePromptInput` without new fields renders previous prompt shape | Blank new fields omit their fences; existing rules preserved | `BuildReviseTriagePrompt` in `revise_triage.go:88` (called by `Complete` in `revise_triage_phase.go:84`) | `TestBuildReviseTriagePrompt_OmitsEmptyOptionalContext`, existing `TestBuildReviseTriagePrompt_*` |
| `runReviseTriageGate` calls completer with task goal, criteria, gatekeeper summary, issues | Same fields retained; three scrubbed optional context fields added | `runReviseTriageGate` in `revise_triage_phase.go:70` -> `Complete` at line 84 | `TestReviseTriagePhase_ForwardsHostContextAndPriorDecisions`, `TestReviseTriagePhase_PartialDowngradeKeepsRemainingBlockerIsolated` |
| Gate fail-open on completer errors/invalid assessment/cancellation | Unchanged; git collection failures separately fail open to empty diff | `runReviseTriageGate` in `revise_triage_phase.go:70` | `TestReviseTriagePhase_FailOpenKeepsBlockersAndWarns`, `TestReviseTriagePhase_ParentCancellationWins`, `TestReviseTriagePhase_GitDiffContextFailOpen` |
| `absorbWorkResult` tracks session ID/diary/base session | Additionally keeps latest non-empty worker summary | `absorbWorkResult` in `run_phases.go:88` (`lastWorkSummary` set line 93) | `TestAbsorbWorkResultRetainsLatestWorkerSummary` |
| Secret redaction for session events/logs | New triage fields scrubbed before completion call | `runReviseTriageGate` in `revise_triage_phase.go:94-98` | `TestReviseTriagePhase_RedactsNewContextBeforeComplete` |
| Existing untrusted fence escaping/caps | Reused unchanged for new fields | `writeUntrustedFence` in `revise_triage.go:123` | `TestBuildReviseTriagePrompt_OptionalContextEscapesAndCaps` |

## Verification Gates

- `go test ./internal/worker/runner/... -count=1`
- `go test -race -count=1 ./internal/worker/runner/...`
- `golangci-lint run ./internal/worker/runner/...`
