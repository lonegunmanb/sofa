# Implementation Plan — Issue #106

## Constitution Check

- **Spec-First**: this directory defines the slice before production changes.
- **TDD**: focused failing tests are added for promotion gating, negative promotion failure, idempotency,
  and merge base ref parity before the fix.
- **Pure core / real dependencies**: promotion state transitions remain pure Go tests; end-to-end Git
  behavior is verified against a real bare local Git repository.
- **Runtime enforcement**: promotion is enforced by `RunActor` state before `SUCCEEDED`, not by prompts.
- **Surgical scope**: no changes to `nib/actor/task/**`, `nib/worker/execute.go`, `nib/server/**`, or
  `internal/server/**`.

## Old-Path Parity Table

| Old flag / caller / field | Current behavior | New destination |
| --- | --- | --- |
| `nibTerminalAdoption` (Status/OutcomeDigest/ArtifactRefs only) | Marks node `SUCCEEDED` without candidate branch/SHA, bypassing work promotion | Carries `Generation`/`Attempt`; `applyNibTerminalAdoptionLocked` derives the attempt-scoped `sofa/candidate/<run>/<node>/g<gen>-a<att>/e<epoch>` ref via `gitx.CandidateBranchName` + `runner.AttemptScopedBranch`, sets `CandidateBranch`, `WorkBranch`, `CommitSHA=""`, `WorkPromotionPending=true`, and keeps the node `RUNNING` |
| `applyNibTerminalAdoptionLocked` | Sets `rec.Status = SUCCEEDED` immediately on `TaskStatusSucceeded` | Defers `SUCCEEDED` until `finalizeWorkPromotionPendingLocked` confirms the shared `sofa/work/...` ref at `CommitSHA`; `Attempt==0`/diverge/empty-repo keep immediate legacy success |
| `GitOpResolveWorkCandidate` (new) | Candidate branch was never resolved before promotion | `DefaultTaskDispatcher.runGitOp` calls `ResolveBranchSHA`; success records `CommitSHA`, failure stays retryable/non-fatal and keeps the node non-`SUCCEEDED` |
| `RunActor.planWorkPromotionsLocked` | Promotes only after `SUCCEEDED` | Includes `WorkPromotionPending` nodes, resolves candidate SHA first, reconciles uncertain in-flight promotions with a remote-tip probe before any replacement push, launches `GitOpPublishWorkPromotion` (or synchronous legacy action), and gates node finalization/downstream dispatch on `workPromotionPublished` |
| `publishReconcilePromotions` synchronous path (`TaskDispatcher == nil`) | Candidate-resolution and promotion errors call `failReconcileRun`, latching `RunStatusFailed` and unregistering the reconcile reminder; remote-tip probes after failed pushes send empty `AuthConfig` | `handleSyncWorkPromotionFailure` treats transient Git/auth failures as retryable: preserves node `WorkPromotionPending` + `RUNNING` and run `RUNNING`, schedules a later reconcile reminder/wake, and dispatches no gated consumers. Definite launch-time pre-push failures (missing adapter or credential resolution for a push) clear only the matching `InFlightSHA`; uncertain push, reconcile credential-resolution, or remote-tip probe failures preserve it and `LastError` so the next pass reconciles the remote tip before retrying. Synchronous `workPromotionReconcileAction` carries the target repo's source `tokenRef`/`sshKeyRef`; `publishWorkPromotions` resolves them outside the planning lock and passes the resolved `AuthConfig` to `BranchContainsSHA`, keeping plaintext credentials out of actor state and logs so private repos recover after transient push failures |
| `handleGitTaskError` asynchronous promotion/reconcile failures | Dropped `InFlightSHA` and relaunched a promotion with the last cached lease | Preserves the matching ref-scoped `InFlightSHA` and records `LastError` only when `promo.InFlightSHA == op.BaseSHA`; the next pass probes the remote tip, confirms the desired commit when present, or leases the observed tip before retrying |
| `sofa/base/<run>/<node>` anchor (`ensureBaseAnchorLocked`) | Published without generation/attempt suffix | Preserved as authoritative base ref; `nib_task_bridge` passes this exact ref and `attemptScope.scopeBranch`/`scopeBranchWrite` exclude `sofa/base/` via `isDurableBaseAnchor` |
| Merge attempt target branch (`sofa/work/<run>/<merge>/g<gen>-a<att>`) | Collides with the shared `sofa/work/<run>/<merge>` ref (Git D/F lock) | `scopedMergeTargetBranch` writes `sofa/candidate/<run>/<merge>/g<gen>-a<att>/e<epoch>` when `AttemptScope` is set; `mergeDigestFor` fallback matches; RunActor recognizes it via `mergeBranchNeedsPromotionToShared` and promotes the final integrated commit to shared `sofa/work/<run>/<merge>` before merge `SUCCEEDED` |
| `candidateBranchForSource` / merge source selection | Uses `rec.CandidateBranch` or derives `sofa/candidate/...` | Preserved; gated by confirmed promotion where required by downstream semantics |
| Legacy `NodeActor` outcome path (`applyNodeOutcomeFields`) | Unchanged | Unchanged (backward compatibility) |

## Technical Approach

1. **Determine how nib worker outcome branch/SHA reaches `RunActor`**
   - Inspect `SofaWorkerExecutor.settleRun` (`sofa.worker.outcome` event + digest) and the nib event/task
     persistence that `RunActor` can read without modifying sibling-owned `nib/actor/task/**`.
   - If a durable checkpoint/event read surface already exists, decode `(work_branch, commit_sha)` from
     the terminal outcome during terminal adoption (before ACK).
   - Otherwise encode/derive the exact candidate ref and commit via the existing durable outcome/checkpoint
     surface reachable from `RunActor` and the merge/worker executor.
2. **Nib promotion gate in `internal/actor/run`**
   - On terminal `SUCCEEDED` receipt, record candidate branch and candidate SHA on the node and enqueue
     the `sofa/work/<run>/<node>` promotion through `WorkPromotions`.
   - Keep the node non-`SUCCEEDED` (for example `RUNNING`/promotion-pending) until the remote promotion
     is confirmed; only then expose `SUCCEEDED` to DAG/downstream gates.
   - Preserve failure handling: failed promotion leaves the node un-succeeded and retryable.
   - Ensure reconcile ordering plans promotions before downstream dispatch and honors
     `workPromotionPublished`.
3. **Merge base ref parity in `internal/worker/runner` and `internal/actor/run`**
   - Ensure merge task initial base ref is `sofa/base/<run>/<node>` (exact published anchor).
   - Ensure `attemptScope` does not suffix `sofa/base/<run>/<node>` with `/g<gen>-a<att>`; attempt-scoped
     writes still apply to candidates/work refs.
   - Move attempt-scoped merge target writes out of `sofa/work/` into the candidate namespace
     (`sofa/candidate/<run>/<node>/g<gen>-a<att>/e<epoch>`) so the shared `sofa/work/<run>/<node>` ref
     can be promoted without a Git directory/file lock conflict.
   - Verify merge result promotion to shared `sofa/work/<run>/<node>` before merge `SUCCEEDED` and
     before downstream `preserve` consumption.
4. **Tests**
   - Add real bare-repo integration tests in `tests/integration/` (and focused unit tests in
     `internal/actor/run` / `internal/worker/runner`) covering the acceptance scenarios.

## Risks / Mitigations

- **Sibling-owned files**: do not modify `nib/actor/task/**`, `nib/worker/execute.go`, `nib/server/**`, or
  `internal/server/**`; use existing read APIs/checkpoints/events or scope changes to `internal/...` and
  `tests/integration/**`.
- **Lost promotion callbacks**: retain the existing ref-keyed `WorkPromotions` reconcile path.
- **Pause/resume generation changes**: key durable promotion intent by repo/ref and store the exact
  candidate SHA; never discard it on generation bumps.
- **Backward compatibility**: legacy worker outcomes already reporting `sofa/work/...` remain on the old
  immediate-success path.

## Complexity Tracking

No constitution violations. The change is confined to Issue #106's two live defects.
