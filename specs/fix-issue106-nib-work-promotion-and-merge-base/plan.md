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

### 1. Gate nib worker success on confirmed shared work promotion

- Reuse `workPromotionRecord` as the durable source of truth. When terminal adoption
  receives a success for a worker whose commit is a valid SHA and whose target is a managed
  `sofa/work/...` ref, record the outcome fields (commit, work branch, artifacts) and keep
  the node in a non-succeeded state until promotion is confirmed.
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
