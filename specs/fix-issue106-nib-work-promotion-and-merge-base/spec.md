# Issue #106 — Nib Work Promotion Before Success and Merge Base Ref Alignment

**Feature Directory**: `specs/fix-issue106-nib-work-promotion-and-merge-base/`
**Status**: Implemented

## Problem

Two live nib-mode failures break chained and merged runs:

1. A nib-backed `worker.*` task publishes only `sofa/candidate/<run>/<node>/g<gen>-a<att>` and reports
   terminal success through nib's `TerminalReceipt`. The receipt has no work-branch or commit-SHA
   fields, and `applyNibTerminalAdoptionLocked` marked the node `SUCCEEDED` immediately. Downstream
   `worker.*` / merge consumers therefore attempted to resolve `sofa/work/<run>/<node>` before that
   ref had been promoted from the candidate branch.
2. A nib-backed `merge.*` task was dispatched with a scoped base ref
   `sofa/base/<run>/<node>/g<gen>-a<att>`, while `RunActor` publishes the durable anti-GC anchor only at
   `sofa/base/<run>/<node>`. The worker then failed with `git fetch ... couldn't find remote ref`.

## Requirements

### R1 — Candidate promotion gate before terminal success

- A nib-backed `worker` (and each `serialized_worker` slice) reports its candidate branch and candidate
  commit through the durable terminal outcome path:
  - candidate branch is the attempt-scoped `sofa/candidate/...` ref;
  - candidate commit is the squash commit pushed by the worker;
  - the value survives pause/resume and generation/attempt changes (e.g. `g2-a1/e2`).
- `applyNibTerminalAdoptionLocked` records the candidate branch/commit and promotion intent but MUST NOT
  mark the node `SUCCEEDED` while its shared `sofa/work/<run>/<node>` ref is not yet confirmed at that
  commit.
- A durable promotion gate (reusing the `(repo, target ref)` `WorkPromotions` state machine) promotes
  `sofa/candidate/...` to `sofa/work/...` before the node becomes `SUCCEEDED` / before downstream
  dependents (`worker.b`, `merge`, `preserve`) are dispatched.
- If promotion fails, the node remains non-`SUCCEEDED` and no downstream dependent is dispatched; the
  actor retries/reconciles promotion without falsely completing the node.
- Promotion is idempotent across reruns and restarts: a confirmed `PromotedSHA == CommitSHA` is never
  pushed twice; an in-flight/lost push is reconciled against the remote tip before retry.

### R2 — Exact merge base ref parity

- `RunActor` publishes `sofa/base/<run>/<node>` (no `/g<gen>-a<att>` suffix) as the durable anti-GC
  anchor for a merge node's initial base.
- The nib merge dispatcher and the merge executor MUST agree on that exact ref: the merge task prepares
  its initial target workspace by fetching the published `sofa/base/<run>/<node>` ref, never a
  generation/attempt-scoped variant.
- Candidate branches supplied to merge remain exact `sofa/candidate/...` refs and are verified against
  their approved commit SHA before integration.
- Attempt-scoped merge target writes live outside `sofa/work/` (in
  `sofa/candidate/<run>/<node>/g<gen>-a<att>/e<epoch>`) so they never collide with the shared
  `sofa/work/<run>/<node>` ref (Git D/F lock).
- On success, the merge executor's final integrated commit is promoted to shared
  `sofa/work/<run>/<node>` before the merge node becomes `SUCCEEDED`, so downstream
  `preserve`/workers can consume it. Legacy unscoped merge targets keep immediate success.

### R3 — Backward compatibility and isolation

- Existing legacy NodeActor worker/merge paths and existing `sofa/work` / `sofa/base` naming remain
  unchanged for non-nib mode.
- Concurrent runs and nodes must not share promotion state; promotion keys are scoped by repo URL and
  exact target ref. Existing JSON response fields and CLI flags are unchanged.

## Acceptance Scenarios

1. **Chained worker promotion**: With a real bare local Git repository, `worker.a` (nib terminal
   adoption, candidate `sofa/candidate/.../g2-a1/e2`) is promoted to `sofa/work/<run>/worker.a` before
   `worker.b` resolves that ref and starts. `worker.b` sees the exact candidate commit.
2. **Promotion failure gate (negative)**: If the promotion push fails, `worker.a` does not become
   `SUCCEEDED` and `worker.b` is not dispatched.
3. **Rerun / idempotency**: Re-running terminal adoption/reconcile with the same candidate commit does
   not issue a second promotion push; a lost callback reconciles the remote tip and converges.
4. **Merge base parity**: A nib `merge.*` node consuming multiple nib worker branches receives and
   fetches exactly `sofa/base/<run>/<node>` (no `/g<gen>-a<att>` suffix), constructs the merged result,
   and publishes a valid `sofa/work/<run>/<node>` branch.
5. **Backward compatibility**: Existing non-nib merge/worker tests and response fields remain green.

## Out of Scope

- `nib/actor/task/**`, `nib/worker/execute.go`, `nib/server/**`, and `internal/server/**` (owned by a
  parallel sibling change).
- Unrelated scheduler, UI, or Stage 7/8/9 features.
