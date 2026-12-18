# Feature Specification: Issue #106 — Nib Work Promotion and Merge Base Ref Alignment

## Problem Statement

Nib-backed workers publish an attempt-scoped candidate branch
(`sofa/candidate/<run>/<node>/e<epoch>/g<gen>-a<attempt>`). Before downstream nodes can
consume the worker, the Run actor must promote that candidate tip to the shared work ref
(`sofa/work/<run>/<node>`) and durably confirm the promotion. Live runs currently marked
the worker `SUCCEEDED` and dispatched its downstream dependents while only the candidate
branch existed, causing downstream fetches of `sofa/work/...` to fail.

Merge nodes also consume the pinned anti-GC base ref created by the Run actor
(`sofa/base/<run>/<merge-node>`). The merge executor's attempt-scoped Git adapter must
read that exact shared ref rather than rewriting it to
`sofa/base/<run>/<merge-node>/g<gen>-a<attempt>`, which does not exist remotely.

## Acceptance Scenarios

### US1 — Promote nib worker candidate before downstream dispatch

1. A nib worker task succeeds with a candidate branch and commit SHA.
2. The Run actor records a durable promotion intent and publishes that exact commit to the
   managed `sofa/work/<run>/<node>` ref.
3. Only after the shared work ref confirms the promoted SHA may the node become
   `SUCCEEDED` and unblock downstream dependents such as `worker.b`, `merge`, or `preserve`.
4. Repeated reconcile/poll passes are idempotent and converge after restart or lost callback.

### US2 — Fail closed on promotion failure

1. If publishing the shared work ref fails, the node must not become `SUCCEEDED`.
2. Downstream nodes depending on that work ref must not be dispatched.
3. A later reconcile may retry promotion using the durable promotion record without
   duplicating the nib terminal receipt or losing the candidate commit.

### US3 — Merge base ref exactness and merged work publication

1. A merge task dispatched by the Run actor receives `BasedSource` equal to the exact
   `sofa/base/<run>/<merge-node>` anchor created by the Run actor.
2. The merge executor fetches that exact base ref (no `/g<gen>-a<attempt>` suffix).
3. The merge result publishes its merged commit to the managed
   `sofa/work/<run>/<merge-node>` ref that `preserve` and downstream nodes resolve.

### US4 — Backward-compatible CLI/API/state behavior

1. Existing worker candidate publishing, `WorkBranch` outcome fields, merge payload JSON
   fields, REST envelopes, and CLI flags remain backward compatible.
2. Non-nib/legacy worker completion continues to use the existing work-promotion state
   machine without a second promotion or renamed response field.

## Functional Requirements

- **FR-106-01**: Nib terminal adoption for `worker` and expanded `serialized_worker`
  records must persist the terminal outcome and candidate commit while holding the node
  below `SUCCEEDED` until `workPromotionPublished` is true.
- **FR-106-02**: Promotion must use the candidate commit SHA (not the candidate branch name)
  and must be driven through the existing ref-keyed `WorkPromotions` ledger for
  `sofa/work/<run>/<node>`.
- **FR-106-03**: Successful promotion must wake/reconcile so the deferred node transitions
  to `SUCCEEDED` and dispatches dependents in the same converged flow; failed promotion
  must keep both node success and dependent dispatch blocked.
- **FR-106-04**: Merge base/source resolution must keep shared `sofa/base/...` anchors
  attempt-unscoped on both producer and consumer sides while preserving attempt isolation
  for worker candidate/work write destinations as required by existing semantics.
- **FR-106-05**: `merge` completion must promote its merged target commit to the shared
  `sofa/work/<run>/<merge-node>` ref before downstream `preserve`/dependents consume it.
- **FR-106-06**: No response field, CLI flag, or legacy caller contract may be removed or
  renamed by this fix.

## Non-Goals

- No changes to `nib/actor/task/**`, `nib/worker/execute.go`, `nib/server/**`, or
  `internal/server/**` (sibling worker ownership).
- No changes to `wontonsched`, Actor codegen, or TLA+ models.
- No redesign of candidate branch naming or the nib terminal ACK protocol.
