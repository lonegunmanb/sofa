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
| `ExecuteMergeCandidate` target branch (`internal/worker/runner/merge_primitive.go`) | Merges into attempt-scoped `sofa/work/.../g<gen>-a<att>` target | Publish merged commit through RunActor work promotion to shared `sofa/work/<run>/<merge-node>` | Keep merge payload fields and result `target_branch` compatibility |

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
5. Add `GitOpResolveCandidate` kind in `internal/actor/run/task_dispatcher.go`:
   - `runGitOp` resolves `req.Ref` (candidate branch) via `ResolveBranchSHA` into
     `out.ResolvedSHA` (same branch as `GitOpResolveRef`).
   - `applyGitTaskSuccessLocked`: set `rec.CommitSHA = ResolvedSHA`, `res.mutated`.
   - `planOneWorkPromotionLocked`: consider `rec.WorkPromotionPending` as `workDone`; when
     pending and `CommitSHA == ""`, queue `GitOpResolveCandidate` for `rec.CandidateBranch`
     (or sync action), return; when `CommitSHA` set, existing launch/reconcile flow.
   - After promotion confirmed (`workPromotionPublished(st, rec)`), set
     `rec.Status = node.StatusSucceeded`, `rec.WorkPromotionPending = false`,
     `rec.ErrorMessage = ""`, and wake reconcile. Call finalizer after
     `applyGitTaskSuccessLocked` publish/reconcile and in `foldWorkPromotionSuccess` /
     `foldWorkPromotionReconcile`.
   - `nibTerminalCheckStatus`: do not keep polling after a terminal receipt is adopted+acked
     while `WorkPromotionPending` is true.
6. Merge base ref: make `attemptScopedGitAdapter` leave shared `sofa/base/...` refs unscoped
   on reads (`ResolveBranchSHA`, `PrepareWorkspace`, `BranchContainsSHA`, `RebaseCandidate`,
   `IntegrateCandidate`, `IntegrateCandidateAt`). Shared confirmed `sofa/work/...` inputs
   should also be readable unscoped when consumed; candidate refs stay attempt-scoped.
7. Merge publication: ensure merge result (target ref `sofa/work/<run>/<merge-node>` and
   merged SHA) is promoted to shared `sofa/work/...` via `WorkPromotions` before preserve /
   downstream dispatch; keep merge payload field names and result fields unchanged.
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
