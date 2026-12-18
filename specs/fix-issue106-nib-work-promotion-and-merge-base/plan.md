# Implementation Plan: Issue #106

## Constitution Check

- Spec-first artifacts exist before production edits.
- Red tests will precede production behavior changes.
- Real-Git bare-repo integration coverage is added for promotion ordering, fail-closed
  behavior, and exact merge base ref resolution.
- No forbidden sibling-owned paths are modified.

## Root-Cause Investigation

1. **Nib worker success path** — confirm how `applyNibTerminalAdoptionLocked` records
   candidate outcome fields and how `Reconcile` makes a node eligible for promotion and
   downstream dispatch. Determine whether `node.StatusSucceeded` is written before
   `planWorkPromotionsLocked` and whether dependent readiness uses only node status.
2. **Promotion state machine** — confirm `planOneWorkPromotionLocked` rejects non-terminal
   nodes and whether `workPromotionPublished` has an accessible "pending/in-flight"
   representation that can be used to defer success.
3. **Merge base ref** — trace `resolveMergeBaseSource` and `MergeCandidateRequest.BasedSource`
   through `BuildMergeTaskSpec` into `SofaMergeTaskExecutor`, where `attemptScopedGitAdapter`
   currently scopes every managed branch. Determine the narrow branch classes that must
   remain unscoped for reads (shared `sofa/base` anchors and confirmed `sofa/work` inputs).
4. **Merge target publication** — verify `scopedMergeTargetBranch` output and existing
   `WorkPromotions` behavior for `merge` nodes, ensuring the final shared ref is
   `sofa/work/<run>/<merge-node>` rather than an attempt-only ref.

## Old-Path Parity Table

| Old flag / caller / field | Current destination / contract | New destination / contract | Compatibility action |
| --- | --- | --- | --- |
| `applyNibTerminalAdoptionLocked` (`internal/actor/run/nib_terminal_ack.go`) | Sets `node.StatusSucceeded` immediately on nib success | Persist terminal outcome; transition to `SUCCEEDED` only after `workPromotionPublished` confirms the shared `sofa/work/...` ref | Keep same persisted status value and response fields; add pending promotion state/guard without renaming |
| `planOneWorkPromotionLocked` (`internal/actor/run/work_promotion.go`) | Only plans promotion for already-`SUCCEEDED`/after-chain workers | Also plans promotion for nib worker records whose terminal receipt succeeded but whose shared ref is not yet confirmed | Preserve existing legacy behavior and `WorkPromotions` key/ledger schema |
| Downstream dispatch readiness (`internal/actor/run/run_actor.go`) | Treats node `SUCCEEDED` as ready and resolves `WorkBranch` | Must not observe a nib worker as `SUCCEEDED` until promotion is confirmed | Keep upstream resolution semantics; no field rename |
| `resolveMergeBaseSource` → `mergeDispatchPlan.mergeBase` → `EnqueueCandidateReq.BasedSource` | Passes `sofa/base/<run>/<merge-node>` anchor | Keep exact `sofa/base/<run>/<merge-node>` name end-to-end | Preserve JSON field `based_source` and existing callers |
| `attemptScopedGitAdapter` managed-branch rewrite (`internal/worker/runner/sofa_worker_executor.go`) | `scopeBranch` appends `/g<gen>-a<att>` to all `sofa/*` refs, including shared `sofa/base` reads | Leave shared `sofa/base/...` anchors and shared `sofa/work/...` read inputs attempt-unscoped; keep candidate/work writes attempt-scoped where required | Preserve `attemptScope` isolation for candidate outputs and blob keys |
| `ExecuteMergeCandidate` target branch (`internal/worker/runner/merge_primitive.go`) | Merges into attempt-scoped `sofa/work/.../g<gen>-a<att>` target | `scopedMergeTargetBranch` and `attemptScopedGitAdapter.scopeBranchWrite` publish the merged commit directly to canonical shared `sofa/work/<run>/<merge-node>` with ledger CAS | Keep merge payload fields and result `target_branch` compatibility |

## Design

### Verified root causes (exact coordinates)

- `internal/actor/run/nib_terminal_ack.go:389` `adoptNibTerminalReceipt` / `:458`
  `applyNibTerminalAdoptionLocked`: on `model.TaskStatusSucceeded` it sets
  `rec.Status = node.StatusSucceeded` immediately. It never latches `CandidateBranch`,
  `CommitSHA`, or `WorkPromotionPending`, and never records the attempt-scoped candidate ref
  `sofa/candidate/<run>/<node>/g<gen>-a<att>/e<epoch>`.
- `internal/actor/run/work_promotion.go:128` `planWorkPromotionsLocked` only iterates
  `rec.Kind == "worker"`; `:152` `planOneWorkPromotionLocked` requires
  `rec.Status == node.StatusSucceeded || (Running && AfterChainArmed)` and a valid
  `rec.CommitSHA`. It runs before terminal checks at `run_actor.go:3672`.
- `internal/worker/runner/sofa_worker_executor.go:70` `attemptScope.scopeBranch` scopes all
  managed `sofa/*` branches. `attemptScopedGitAdapter` at `:1034` calls it for
  `ResolveBranchSHA`, `PrepareWorkspace`, `BranchContainsSHA`, `RebaseCandidate`,
  `IntegrateCandidate`, `IntegrateCandidateAt`. `merge_primitive.go:165`
  (`initializeMergeTarget`) calls `PrepareWorkspace` with `BasedSource` =
  `sofa/base/<run>/<merge-node>`, so it is rewritten to
  `sofa/base/.../g<gen>-a<att>` and fetch fails.
- `internal/worker/runner/merge_primitive.go:81` `scopedMergeTargetBranch` calls
  `scopeBranchWrite` on `sofa/work/<run>/<merge-node>`, so the merge writes an
  attempt-scoped target ref instead of the shared work ref. `RunActor` only promotes
  `rec.Kind == "worker"` today, so merge's merged commit must also be promoted through the
  shared `WorkPromotions` ledger.
- `internal/worker/runner/worker_runner.go:207` publishes the candidate branch
  (`git.CandidateBranchName` = `sofa/candidate/<run>/<node>/e<epoch>`, then attempt-scoped by
  `attemptScopedGitAdapter` to `.../g<gen>-a<att>/e<epoch>`), returning
  `NodeOutcome{WorkBranch: candidate, CommitSHA: publishSHA}`. Terminal receipt only carries
  `Status`, `OutcomeDigest`, `ArtifactRefs`, `FinishedAt`; `GetTaskResp` also carries
  `Attempt`, `Generation`, `CheckpointBlobKey`.
- `nib/actor/task/domain/bind.go:57` makes `Attempt` 1-based (first bind = 1).

### Concrete implementation plan

1. Export attempt-branch helper from `internal/worker/runner` (e.g.
   `AttemptScopedBranch(branch string, generation, attempt uint64) string` wrapping
   `newAttemptScope(generation, attempt).scopeBranch(branch)`).
2. Add persisted `WorkPromotionPending bool` (JSON `work_promotion_pending,omitempty`) to
   `nodeStateRecord` in `internal/actor/run/run_actor.go`.
3. In `nibTerminalAdoption` add `CandidateBranch`; in `adoptNibTerminalReceipt` derive:
   `epoch := rec.CurrentEpoch (default 1)`, `base := gitx.CandidateBranchName(runBranchNamespaces, runID, rec.CanonicalAddress, epoch)`,
   `attempt := resp.Attempt (default 1)`, `candidate := runner.AttemptScopedBranch(base, receipt.Generation, attempt)`.
   Only for work-promoting kinds (`worker`, expanded `serialized_worker` instance) with a
   managed `sofa/work/...` target and non-empty `RepoURL`; otherwise keep immediate Succeeded.
4. In `applyNibTerminalAdoptionLocked` on success with a derived candidate: set
   `rec.CandidateBranch = candidate`, ensure `rec.WorkBranch = shared work ref`,
   `rec.WorkPromotionPending = true`, keep `rec.Status = node.StatusRunning` (not Succeeded).
5. Resolve the candidate tip before adoption: `resolveNibWorkerWorkCandidate` computes the
   attempt-scoped candidate ref from `(RunID, CanonicalAddress, CurrentEpoch, Generation,
   Attempt)` and resolves its exact tip via `GitAdapter.ResolveBranchSHA` outside the actor lock
   before pinning, persisting, or ACKing the terminal receipt. `seedNibWorkPromotionLocked`
   writes the desired SHA into the durable `WorkPromotions` record.
   - In `planWorkPromotionsLocked`, after a confirmed publish, clear `WorkPromotionPending` and
     set `rec.Status = node.StatusSucceeded`.
   - `nibTerminalCheckStatus` stops polling once a terminal receipt is adopted+acked while
     `WorkPromotionPending` is true.
6. Merge base ref: make `attemptScopedGitAdapter` leave shared `sofa/base/...` refs unscoped
   on reads (`ResolveBranchSHA`, `PrepareWorkspace`, `BranchContainsSHA`, `RebaseCandidate`,
   `IntegrateCandidate`, `IntegrateCandidateAt`). Shared confirmed `sofa/work/...` inputs
   should also be readable unscoped when consumed; candidate refs stay attempt-scoped.
7. Merge publication: `ExecuteMergeCandidate` targets shared `sofa/work/<run>/<merge-node>`;
   `attemptScopedGitAdapter.scopeBranchWrite` preserves shared `sofa/work/...` writes, so the
   merged commit lands directly on the shared ref with ledger CAS before preserve/downstream
   dispatch. Keep merge payload field names and result fields unchanged.
8. Tests: focused unit tests in `internal/actor/run` (promotion gate + failure + rerun) and
   `internal/worker/runner` (sofa/base read unscoped, candidate write scoped), plus real bare
   local Git integration tests in `tests/integration` for chained `worker.a -> worker.b`
   ordering/failure and multi-worker merge base exact ref.

### 1. Gate nib worker success on confirmed shared work promotion

- Reuse `workPromotionRecord` as the durable source of truth. When terminal adoption
  receives a success for a worker whose commit is a valid SHA and whose target is a managed
  `sofa/work/...` ref, record the outcome fields (commit, work branch, artifacts) and keep
  the node in a non-succeeded state until promotion is confirmed.
- Terminal receipt carries only status/digest/artifacts. Resolve the attempt-scoped candidate
  branch (`sofa/candidate/.../g<gen>-a<att>/e<epoch>`) from the task generation/attempt and
  the remote tip SHA via the Git adapter (or outcome checkpoint) so the promotion target commit
  is the exact squashed candidate tip, including after pause/resume generation changes.
- `planWorkPromotionsLocked` runs before readiness/dispatch planning (or is invoked from the
  terminal adoption/reconcile pass) so the promotion intent is launched for a pending
  succeeded worker. After the shared ref is confirmed, fold the promotion and promote the
  node to `SUCCEEDED`, then continue normal dependent dispatch.
- If `AnchorBranchAtCommit` fails, the promotion record retains `LastError`/in-flight state
  and the node stays pending; no dependent dispatch can occur.

### 2. Preserve exact merge base ref

- Keep the producer (`RunActor`) emitting the unscoped `sofa/base/<run>/<merge-node>` ref.
- In the worker-side attempt-scoped Git adapter, selectively avoid scoping `sofa/base/...`
  refs on read operations (`ResolveBranchSHA`, `PrepareWorkspace`, `BranchContainsSHA`,
  `IntegrateCandidate` base reads) because shared anchors are attempt-independent.
- Ensure shared `sofa/work/...` reads resolve to the confirmed promoted ref, while
  candidate branches remain attempt-scoped.

### 3. Merge target promotion

- Ensure the merge node's merged commit is recorded with target ref
  `sofa/work/<run>/<merge-node>` and flows through the same `WorkPromotions` state machine
  before downstream consumers such as `preserve` run.

## Verification Strategy

1. Unit tests around terminal adoption and promotion gating (pending -> promotion -> success;
   failure stays pending; idempotent rerun/epoch).
2. Unit tests for attempt-scoped branch selection (`sofa/base` read unscoped; candidate
   write scoped; legacy fields preserved).
3. Real bare local Git integration tests:
   - chained `worker.a -> worker.b` over nib terminal adoption confirms `sofa/work` promotion
     before `worker.b` dispatch, and promotion failure blocks both;
   - merge consuming multiple workers fetches exact `sofa/base/...` (no `/g-a` suffix) and
     publishes merged work branch usable by downstream `preserve`.
4. Run `go test -race -count=1 ./internal/actor/run ./internal/worker/runner` and package
   golangci-lint before completion.

## Confirmed Root Causes & Mechanics

### Nib worker terminal adoption

- `GetTaskResp.Attempt` carries the attempt that produced the terminal receipt, and the worker
  candidate ref is deterministic from `(RunID, NodeAddress, CurrentEpoch, Generation, Attempt)`:
  `sofa/candidate/<run>/<node>/g<gen>-a<attempt>/e<epoch>` (produced by
  `git.CandidateBranchName` through `attemptScope.scopeBranch`).
- Nib production workers do not deliver `sofa.worker.outcome` to `RunActor` (the event sink is
  optional and unset), so terminal adoption receives only status, digest and artifact refs.
  `adoptNibTerminalReceipt` therefore resolves the candidate ref tip through
  `resolveNibWorkerWorkCandidate` (outside the actor lock, using `ResolveBranchSHA`) before ACK,
  then persists `CandidateBranch`, `CommitSHA` and the shared `WorkBranch`.
- `applyNibTerminalAdoptionLocked` currently sets `StatusSucceeded` immediately. Instead, a
  succeeded promotion-gated worker remains non-succeeded (`WorkPromotionPending=true`) while the
  existing ref-keyed `WorkPromotions` ledger publishes `CommitSHA` to `WorkBranch`.
- `planWorkPromotionsLocked` must advance `WorkPromotionPending` records (plus existing succeeded
  and after-chain records). Once `workPromotionPublished` is true, a planner step promotes the
  record to `StatusSucceeded`, clears the pending flag, and lets normal readiness gate downstream
  dispatch in the same pass.
- Promotion failure must not fail the whole Run or mark the node succeeded: keep the ledger
  durable, record the failure, and re-plan on a later reconcile.

### Merge base and target refs

- `RunActor` creates `sofa/base/<run>/<merge-node>` as the merge candidate `BasedSource`.
  `attemptScopedGitAdapter` currently rewrites every managed `sofa/*` read via
  `attemptScope.scopeBranch`, producing the nonexistent `/g<gen>-a<att>` suffix.
- Shared read refs under `sofa/base/` (Run-owned anti-GC anchors) and already promoted
  `sofa/work/` refs are attempt-independent and must never be rewritten by read operations.
  Worker candidate refs (`sofa/candidate/...`) remain attempt-scoped and writes stay scoped
  where required.
- `ExecuteMergeCandidate` computes the merge output as `sofa/work/<run>/<merge-node>` and
  `scopedMergeTargetBranch` returns that canonical shared ref. Because
  `attemptScopedGitAdapter.scopeBranchWrite` preserves shared `sofa/work/...` refs, the merge
  push targets the shared branch directly (the merge executor owns that ref and uses
  expected-old-SHA CAS on push), while candidate sources remain attempt-scoped.

## Exact Edit Checklist (handoff coordinates)

### Production changes

1. `internal/worker/runner/sofa_worker_executor.go`
   - Add exported `AttemptScopedBranch(branch string, generation, attempt uint64) string` (calls
     `newAttemptScope(generation, attempt).scopeBranch(branch)`) so `internal/actor/run` does not
     duplicate branch naming.
   - Add `isSharedSofaBranch(branch string) bool`: after trimming `refs/heads/`, return true for
     `sofa/base/...` and `sofa/work/...`.
   - In `attemptScope.scopeBranch` (`:70`) and `scopeBranchWrite` (`:92`), return shared `sofa/base`
     / `sofa/work` branches unchanged (read and write); keep `sofa/candidate/...` and `sofa/ckpt/...`
     attempt-scoped and keep the cross-attempt write rejection for candidate/checkpoint branches.
2. `internal/worker/runner/merge_primitive.go`
   - `scopedMergeTargetBranch` (`:81`) must return the canonical shared
     `git.WorkBranchName(req.RunID, req.MergeNodeAddr)` without attempt scoping.
   - `mergeDigestFor` (`sofa_merge_executor.go:282`) must digest the canonical shared target branch
     (do not call `scope.scopeBranch(targetBranch)` for the merge target). Keep candidate branch
     scoping idempotent (`scopeBranch` leaves already `g<gen>-a<att>` unchanged).
3. `internal/actor/run/nib_terminal_ack.go`
   - `nibTerminalAdoption` (`:130`) add `CandidateBranch`, `CommitSHA`, `WorkBranch`.
   - `adoptNibTerminalReceipt` (`:389`): for `receipt.Status == succeeded` and worker-like record
     (`rec.Kind == "worker"` or expanded `"serialized_worker"`) with non-empty `rec.RepoURL`:
     resolve `Attempt` from `resp.Attempt` (fallback 1), compute
     `base := gitx.CandidateBranchName(runBranchNamespaces, a.ID(), rec.CanonicalAddress, epoch)`
     (epoch = `rec.CurrentEpoch`, fallback 1), then
     `candidate := runner.AttemptScopedBranch(base, check.generation, attempt)`.
     Resolve the exact candidate tip via `a.opts.GitAdapter.ResolveBranchSHA(ctx, repoURL, candidate,
     auth)` (auth via `sourceCredentialRefsForRepo` + `resolveWorkPromotionAuth`), always reading
     the remote tip rather than trusting stale local fields.
     Return error before pin/persist/ACK if Git is unavailable, errors, or tip is empty (fail closed).
     Pass resolved `CandidateBranch`, `CommitSHA`, and shared `WorkBranch` in the adoption struct.
   - `applyNibTerminalAdoptionLocked` (`:458`): on `TaskStatusSucceeded`, if promotion is required
     (worker-like + valid commit + `sofa/work/` target), set `rec.CandidateBranch`, `rec.CommitSHA`,
     `rec.WorkBranch`, `rec.WorkPromotionPending = true`, seed the durable
     `st.WorkPromotions[workPromotionKey(repo, work)]` record with `DesiredSHA`, and leave
     `rec.Status` non-succeeded (keep current status). Otherwise keep existing immediate
     `StatusSucceeded` behavior (preserves `TestNibTerminalAckActorPersistsBeforeAck`, whose node has
     no repo URL).
   - `nibTerminalCheckStatus` (`:245`): if `rec.WorkPromotionPending` and
     `rec.TerminalAdoptedGen == nibNodeGeneration(rec)` and `!rec.TerminalAckPending`, return false so
     promotion wait does not poll `GetTask` forever.
   - Clear `WorkPromotionPending` wherever terminal/generation state is reset (`advanceNibTaskGenerationForRework`,
     `resetNibTaskForReauthorize`, `prepareNibWorkerIdentity` in `run_actor.go:5980`).
4. `internal/actor/run/work_promotion.go`
   - `planWorkPromotionsLocked` (`:127`): iterate all records (or worker-like records) where
     `rec.Kind == "worker" || rec.Kind == "serialized_worker"` (slice instances are Kind `"worker"`).
   - `planOneWorkPromotionLocked` (`:148`): treat `rec.WorkPromotionPending` as `workDone`.
   - After `planOneWorkPromotionLocked`, if `rec.WorkPromotionPending` and
     `workPromotionPublished(st, rec)`, set `rec.WorkPromotionPending = false`,
     `rec.Status = node.StatusSucceeded`, `rec.ErrorMessage = ""`, `res.mutated = true`, and update
     dynamic/serialized parent aggregate if applicable.
   - `publishWorkPromotions` (`:290`): per-action `AnchorBranchAtCommit` failure must record
     `promo.LastError`, clear `promo.InFlightSHA` when it matches, set `reconcileWake`, and NOT call
     `failReconcileRun` (so node stays non-succeeded, downstream stays blocked, later reconcile
     retries). Keep fatal errors (missing adapter/auth failure) as errors.
   - In async `OnGitTaskResult` path (find in `internal/actor/run/task_dispatcher.go` / `run_actor.go`),
     on `GitOpPublishWorkPromotion` error clear `InFlightSHA`, record `LastError`, and wake reconcile
     without marking the node/run succeeded.
   - In `reconcilePlanScopeLocked` / readiness (`run_actor.go:10699` `isLocalDepSucceeded`,
     `:11256` `publicationReleasedForDownstream`, `after_chain.go:995`) downstream already checks
     `rec.Status == StatusSucceeded && workPromotionPublished(st, rec)`; keep the pending record
     non-succeeded until promoted.
   - `nibWorkerNeedsStop` (`run_actor.go:11350`): return false when `rec.WorkPromotionPending` so
     pause does not try to cancel a finished nib task.
   - `launchWorkPromotionLocked`: take `expectedOldSHA` only from `promo.PromotedSHA`, never from
     the ledger's pre-push registration intent (`existing.BaseSHA`). A failed push leaves the
     ledger entry at the desired commit even though the remote ref does not exist yet; using it as
     the lease makes every retry fail with a stale/mismatched `--force-with-lease`. The reconciled
     remote tip in `promo.PromotedSHA` remains the sole lease source.

### Tests to add first (red)

1. `internal/actor/run/nib_work_promotion_unit_test.go` / `nib_work_promotion_integration_test.go`:
   - Unit test `adoptNibTerminalReceipt` for a nib worker with `RepoURL`/candidate branch in fake Git
     adapter: after reconcile, node must be non-succeeded while promotion is queued, `CommitSHA`,
     `CandidateBranch` (with `g<gen>-a<att>`), `WorkBranch` shared, and ledger `DesiredSHA` set;
     dependent node must not start until `GitOpPublishWorkPromotion` result confirms; after confirm,
     node becomes succeeded and dependent starts.
   - Failure test: promotion push fails/`ErrorMessage` set -> node not succeeded, dependent not
     dispatched; second reconcile retries promotion; then confirm -> succeeds.
   - Idempotency/generation test: pause/resume/rework with generation 2 attempt 1 epoch 2 resolves
     `sofa/candidate/.../g2-a1/e2` and promotes exact tip; repeated reconcile does not duplicate.
2. `internal/worker/runner/sofa_worker_executor_scope_test.go` (package `runner`):
   - Shared `sofa/base/...` and `sofa/work/...` are preserved by `scopeBranch` and
     `scopeBranchWrite`; candidate `sofa/candidate/...` and `sofa/ckpt/...` remain scoped; stale
     candidate write still rejected.
   - `scopedMergeTargetBranch` returns shared `sofa/work/<run>/<merge-node>`.
3. `//go:build integration` tests in `internal/actor/run` and `internal/worker/runner`:
   - Real bare-repo nib-worker chain `worker.a -> worker.b`: a pushed candidate branch is adopted via
     nib terminal receipt, `RunActor` promotes to shared `sofa/work/...` before `worker.b` resolves
     it; negative subcase where promotion fails leaves `worker.a` non-succeeded and `worker.b`
     undispatched.
   - Real bare-repo merge: two worker candidates + `sofa/base/<run>/<merge-node>` anchor consumed by
     `runner.ExecuteMergeCandidate` with `AttemptScope{generation, attempt}`; verify exact base ref
     fetch (no `/g-a`), and merged commit lands on `sofa/work/<run>/<merge-node>`.

### Latest verified baseline

- `go test -race -count=1 ./internal/actor/run ./internal/worker/runner` -> PASS
- `golangci-lint run ./internal/actor/run/... ./internal/worker/runner/...` -> 0 issues
- `go test -tags=integration ./internal/actor/run -run 'TestNibWorkPromotionChainIntegration' -count=1` -> PASS
- `go test -tags=integration ./internal/worker/runner -run 'TestSofaMergeBareRepoFetchesSharedBaseAndPublishesSharedWork' -count=1` -> PASS
