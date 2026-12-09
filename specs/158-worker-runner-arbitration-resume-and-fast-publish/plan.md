# Implementation Plan — Slice 158

**Blueprint**: `docs/stage10/158-worker-runner-arbitration-resume-and-fast-publish.md`
**Spec**: `spec.md`

## 1. Touch points (blueprint file list only)

| Layer | File | Change |
| --- | --- | --- |
| Runner flow | `internal/worker/runner/worker_runner.go` | `artifactDecls` hoisted before the container phase; `approve_e2` recovery hard gate + Step 3 short-circuit; resume setup after the QC-ledger restore (`arbitrationExecuted`, `resumeRound`, resume Work prompt, fresh-QC human notice, ledger `MarkArbitrationExecuted` + persist); `qcRound` seeded from the directive; first Work turn prompt branch; `FormatFreshQCArbitrationNotice` human decision/plan |
| Helpers | `internal/worker/runner/arbitration.go` | `(*ArbitrationResumeDirective).arbitrationResumePlan`, `arbitrationResumeDecision`, `arbitrationSelectedRole`, `arbitrationFreshQCHumanNotice`, `formatArbitrationResumeWorkPrompt`, `(*WorkerRunner).publishApprovedE2` |
| Tests | `internal/worker/runner/arbitration_resume_test.go` (new) | Tier 1 coverage of all four directives plus the anti-re-entry guarantee |

No other file is modified: no `internal/actor/*`, no `internal/planner/*`, no `web/*`, no
`internal/session/*` (the prompt formatters already carry the human decision/plan fields).

## 2. Frozen behavior details

- **Recovery gate.** `directive.Action == approve_e2` is detected immediately after
  `ckptMgr.RecoverLatestAligned`. Any `recErr` (including `checkpoint.ErrNoAlignedCheckpoint`) or
  `recRes.Record.Seq == 0` returns `StatusFailed` before the `switch` that owns the baseSHA
  fallback, so `PrepareWorkspace(baseSHA)` is structurally unreachable for this directive.
- **Fast publish.** The short-circuit sits after the bootstrap timeline validation (so a fenced or
  diverged epoch still fails) and before `newNestingWorkspace`; `publishApprovedE2` scrubs and saves
  the terminal diary, rejects a checkpoint that does not advance past the restored sequence,
  validates and publishes the declared artifacts, and delegates to the existing
  `publishWorkBranch` for squash + `RegisterWorkBranch` + push. `ResultJSON` is the directive's copy.
- **Resume setup.** A non-`approve_e2` directive sets `arbitrationExecuted` (directive presence
  included), `resumeRound = directive.TriggerRound`, the resume Work prompt, and — when
  `fresh_qc_after_arbitration` is on — `forceFreshNextQC`; the ledger is marked
  `MarkArbitrationExecuted(forceFreshNextQC)` and persisted before any session starts.
- **e3 Work prompt.** `formatArbitrationResumeWorkPrompt` renders
  `session.FormatArbitrationReworkPrompt` with the ledger's open blockers (RepairHint is physically
  dropped by that formatter), the adopted plan as the winning expert `RemediationPlan`, and the
  human decision. The resume branch appends only the interleaved timeline, never
  `recoveredQCPrompt`, so a stale hint cannot sneak back in through the recovered-QC notice.
- **e3 fresh QC.** `qcRound = resumeRound` is applied right after the loop's `var` block, so the next
  increment yields `TriggerRound + 1`. The existing `forceFreshNextQC` block supersedes and persists
  the blocker ledger and now also passes `HumanDecision` / `HumanPlan` into
  `session.FormatFreshQCArbitrationNotice`.
- **Single-shot arbitration.** `arbitrationExecuted` being true means the e3 revise path skips the
  `runDuoReviewArbitration` branch entirely and falls through to the ordinary `qc_exhausted`
  fallback/FAILED convergence.

## 3. Red → Green evidence

New failing tests (`internal/worker/runner/arbitration_resume_test.go`, package `runner_test`):

1. `TestWorkerRunnerApproveE2PublishesRestoredE2WithoutAnySession` — restored epoch-2 publish with a
   declared artifact, directive `ResultJSON` preserved, work branch pushed, zero session launches.
2. `TestWorkerRunnerApproveE2StartsNoNodeContainer` — container-mode worker publishes with zero node
   containers and zero nesting storage volumes.
3. `TestWorkerRunnerApproveE2WithoutAlignedCheckpointFails` — `ErrNoAlignedCheckpoint` fail-fast with
   no launches and no push.
4. `TestWorkerRunnerAdoptExpert1ResumesE3WithoutRepairHints` — adopted plan in the e3 Work prompt and
   the stateless fresh QC notice, `RepairHint` absent from both, zero expert launches.
5. `TestWorkerRunnerClarifyAndReworkInjectsHumanFeedback` — `HumanFeedback` in both e3 prompts,
   `RepairHint` in neither.
6. `TestWorkerRunnerArbitrationResumeReworkDoesNotRerunExperts` — e3 revise converges on
   `qc exhausted` with zero expert launches.

Mutation evidence: disabling `approveE2` / the resume-prompt branch makes tests 1–5 fail (sessions
launch, plan/human text missing, `RepairHint` leaks, node container starts).

## 4. Verification

```bash
gofmt -l internal/worker/runner
go vet ./...
go test ./internal/worker/runner/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

No `web/` change, so the frontend gates are not required for this slice.
