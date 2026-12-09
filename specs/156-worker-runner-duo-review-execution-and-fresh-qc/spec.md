# Feature Specification — Slice 156: WorkerRunner duo-review execution and fresh QC

**Feature directory**: `specs/156-worker-runner-duo-review-execution-and-fresh-qc/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/156-worker-runner-duo-review-execution-and-fresh-qc.md` §1–§3 (verbatim authority)
**Upstream**: `docs/stage10/README.md`, `docs/stage10/qc-duo-review-arbitration-design.md` §2, §4, §5, §6
**Depends on**: slices 153, 154, 155 (all completed)
**Follow-up slices**: 157 (`DecisionKindArbitration` persistence), 158 (arbitration resume publishing)

## 1. Summary

This slice gives `WorkerRunner.Run` the execution half of the Stage 10 `duo_review` protocol:

- configure and mount the `expert1` / `expert2` role trees when `qc.arbitrator` is present;
- force the legacy Worker↔QC negotiation loop off whenever an arbitrator is configured;
- run both read-only experts concurrently exactly once per execution, after a fully passing
  Gatekeeper batch and at `trigger_after_round`;
- route the deterministic `session.EvaluateDuoReview` outcome into scene 1 (`proceed_e3`),
  scene 2 (`pass_override` / `confirm_override_human`) and scene 3 (`escalate_split_human`);
- pause for a human with the complete `ArbitrationDecision` DTO (both opinions, failed criteria,
  QC summary, trigger round, split reason and the current e2 `ResultJSON`);
- after a scene-1 rework, supersede every old blocker and run a stateless fresh QC round with the
  spec, the latest passing Gatekeeper summary and the `BaseSHA..HEAD` diff capped at 64 KiB.

Zero new Actors. `internal/actor/*`, `web/*`, `MergeActor`, `ProcessRegistryActor`,
`MCPEventJournalActor` and `wontonsched` are untouched. A node with no `qc.arbitrator` keeps its
existing QC/negotiation behavior byte-for-byte.

## 2. User stories

### US1 — Experts are isolated, concurrent and role-scoped

**As** a `duo_review` arbitrator **I want** `expert1` and `expert2` to audit independently at the
same time **so that** neither expert can observe or influence the other.

**Acceptance**
- When `qc.arbitrator` is configured, startup creates `expert1`/`expert2` session-store, tools,
  skills and tool-IPC directories and passes them to `startNodeContainerForEpoch`; container
  tool-IPC directories are `0711`.
- Host mode clones the Work workspace into distinct
  `<execRoot>/expert1-workspace-r<n>` and `<execRoot>/expert2-workspace-r<n>` directories; the
  ordinary QC clone name `qc-workspace-r<n>` is unchanged.
- Both experts are launched inside one `errgroup`; guard capture, `reapNodeContainerProcesses` and
  tamper verification run exactly once outside `errgroup.Wait`, so a finishing expert can never
  kill its sibling or race on `.git/index`.
- Any expert workspace write fails the node: container mode uses the new `verifyStrict()`, host mode
  uses the existing double baseline. Ordinary QC keeps its warn-and-restore behavior.

### US2 — Arbitration runs once and never alongside negotiation

**As** the control plane **I want** one deterministic arbitration decision per execution **so
that** experts cannot be relaunched by later QC rounds or an epoch resume.

**Acceptance**
- `max_qc_negotiation_rounds` is ignored when an arbitrator is configured.
- Arbitration is entered only when the QC verdict is `revise`, the current round equals
  `trigger_after_round`, all Gatekeepers in the batch passed, and neither the in-memory flag nor
  the restored `QCLedger.ArbitrationExecuted()` says it already ran.
- `ArbitrationExecuted` and `PendingFreshQC` are restored from the persisted ledger at startup and
  persisted immediately after every decision.

### US3 — Scene routing is durable

**As** the node board **I want** each arbitration action to produce its specified outcome **so
that** the human and resume slices can act on it.

**Acceptance**
- `pass_override` persists `MarkArbitrationExecuted(false)`, skips e3 and publishes `SUCCEEDED`.
- `proceed_e3` persists `MarkArbitrationExecuted(fresh)`, replaces the rework prompt with
  `session.FormatArbitrationReworkPrompt` (no QC `RepairHint`, both expert plans), and continues
  with a fresh-QC flag.
- `confirm_override_human` and `escalate_split_human` persist the ledger, write the pause
  checkpoint and return `StatusWaitingHuman` with `ArbitrationDecision` containing the trigger
  round, route reason, split reason, failed criteria, QC summary, both expert opinions and the e2
  `ResultJSON`.

### US4 — Fresh QC is stateless and self-contained

**As** the post-arbitration auditor **I want** a clean session with the final diff **so that**
stale blocker IDs can never deadlock `SubmitVerdict("pass")`.

**Acceptance**
- Before the first post-arbitration QC round, `SupersedeAllOpenIssues("superseded_by_arbitration",
  round)` runs and the ledger snapshot is persisted.
- The fresh round uses an empty `SessionID`/`ResumeSessionID` and replaces the round prompt with
  `FormatFreshQCArbitrationNotice` containing the spec, criteria, latest passing Gatekeeper
  summary, `BaseSHA..HEAD` diff and a 64 KiB truncation notice.
- A passing fresh QC converges to `StatusSucceeded`; the existing QC publish path is unchanged.

## 3. Scope and non-goals

**In scope**: `internal/worker/runner/types.go`, `host_qc.go`, new `arbitration.go`,
`worker_runner.go`, new tests.

**Out of scope**: Actor decision persistence/UI (157), resume publishing (158), HCL/schema changes
(152–153), sandbox mount primitives (155), any `web/` change.
