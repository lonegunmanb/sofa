# Feature Specification — Slice 158: WorkerRunner arbitration resume and fast publish

**Feature directory**: `specs/158-worker-runner-arbitration-resume-and-fast-publish/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/158-worker-runner-arbitration-resume-and-fast-publish.md` §1–§3 (verbatim authority)
**Upstream**: `docs/stage10/README.md`, `docs/stage10/qc-duo-review-arbitration-design.md` §6.2
**Depends on**: slices 156, 157 (completed)
**Follow-up slice**: 159 (Vue 3 three-party divergence UI)

## 1. Summary

This slice consumes the durable `NodeExecutionRequest.ArbitrationDirective` produced by slice 157
inside `WorkerRunner.Run`, so a human arbitration ruling becomes executable node progress:

- **Branch A — `approve_e2` (lightweight fast publish).** The restored e2 workspace is published
  verbatim: terminal checkpoint, immutable artifact publication, `work_branch` push, and the exact
  e2 `ResultJSON` returned with `StatusSucceeded`. When `RecoverLatestAligned` fails (including
  `checkpoint.ErrNoAlignedCheckpoint`) or the restored checkpoint sequence is zero, the run fails
  immediately instead of falling back to `PrepareWorkspace(baseSHA)`, which would publish an empty
  tree as approved work.
- **Branch B — `adopt_expert1` / `adopt_expert2`.** The node resumes directly at the e3 round:
  `arbitrationExecuted` is latched (so a later crash or pause can never relaunch the experts),
  `qcRound` is seeded to `TriggerRound`, the e3 Work prompt is built by
  `session.FormatArbitrationReworkPrompt` (RepairHint physically dropped, unmet criteria kept,
  human-selected plan injected), all open blockers are superseded and snapshotted before the fresh
  QC round, and the human ruling plus the adopted plan are injected into the stateless fresh QC
  notice.
- **Branch C — `clarify_and_rework`.** Same as branch B, with `HumanFeedback` carried into both the
  e3 Work prompt (as authoritative human guidance) and the fresh QC notice (as the human-approved
  plan), so the auditor judges the work against the clarification instead of its own reading.
- If e3 is still rejected, arbitration is not re-triggered: the node converges through the existing
  `qc_exhausted` fallback or a `FAILED` `qc exhausted` outcome.

Zero new Actors. `MergeActor`, `ProcessRegistryActor`, `MCPEventJournalActor`, `wontonsched`,
`internal/actor/*`, `internal/planner/*` and `web/*` are untouched. A node without an arbitrator is
unaffected.

## 2. User stories

### US1 — Approving e2 publishes the approved work with zero LLM calls

**As** the operator **I want** `approve_e2` to publish the frozen e2 tree **so that** accepting an
expert override never costs another container start or model turn.

**Acceptance**
- The restored e2 workspace is checkpointed, its declared artifacts validated and published, and the
  `work_branch` pushed; the outcome carries `StatusSucceeded`, `WorkBranch`, `CommitSHA`, the
  published artifacts and `ResultJSON` byte-identical to `directive.ResultJSON`.
- No Work, QC or expert session is launched, and in container mode neither the shared node container
  nor the nesting storage volume is created — the short-circuit happens before
  `newNestingWorkspace`, `artSvc.StageImports` and `startNodeContainerForEpoch`.
- `artifactDecls := sortedArtifactDecls(req.Worker.Artifacts)` is initialized before the short-circuit
  so the fast path can publish artifacts.

### US2 — `approve_e2` fails hard without a restorable e2 checkpoint

**As** the control plane **I want** a missing e2 checkpoint to fail the node **so that** an empty
`baseSHA` checkout can never be published as human-approved work.

**Acceptance**
- `RecoverLatestAligned` returning any error (`checkpoint.ErrNoAlignedCheckpoint` included) or
  `restoredCheckpointSeq == 0` yields `StatusFailed` with a message naming the restorable e2
  checkpoint requirement.
- Nothing is launched, nothing is pushed, and no `PrepareWorkspace` fallback runs.

### US3 — Adopting an expert plan resumes at e3 without stale QC hints

**As** the human reviewer **I want** the adopted plan to drive the rework **so that** the node does
not replay the QC remediation advice the arbitration already settled.

**Acceptance**
- The first Work turn uses the arbitration rework prompt plus the interleaved timeline; it contains
  the selected plan and the authoritative human decision, and never the persisted `RepairHint`.
- The next QC round is `TriggerRound + 1` (e3) and is a stateless session (`ResumeSessionID` empty)
  whose override prompt contains the human decision, the adopted plan and the instruction to accept
  work that follows it.
- Both experts are never launched again, including on the e3 revise path, which converges through
  `qc_exhausted`.

### US4 — Clarification reaches both the rework and the fresh audit

**As** the human reviewer **I want** my clarification to be authoritative **so that** the worker
implements it and the fresh auditor accepts it.

**Acceptance**
- `HumanFeedback` appears in the e3 Work prompt under the authoritative human decision section.
- The same text appears in the fresh QC notice as the human-approved plan.
- The persisted `RepairHint` appears in neither prompt.

## 3. Non-goals

- No change to `session.FormatArbitrationReworkPrompt` / `FormatFreshQCArbitrationNotice` (slice 154).
- No change to `NodeActor` directive persistence/validation (slice 157).
- No Vue changes (slice 159), no new Actor, no scheduler change, no new REST route.
