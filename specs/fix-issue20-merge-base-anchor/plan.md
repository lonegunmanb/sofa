# Implementation Plan: Gate non-empty merge dispatch on `BaseAnchorPublished`

**Spec**: `specs/fix-issue20-merge-base-anchor/spec.md`

## Approach

Red → Green → Refactor, single production change.

1. **Red** — add
   `TestRunActor_NonEmptyMergeWaitsForAsyncAnchorBeforeEnqueueing` to
   `internal/actor/run/task_dispatcher_async_test.go`. The fixture uses the production
   `DefaultTaskDispatcher` (`bindLocalDispatcher`) with `fakeGitAdapter.anchorHold` blocking the
   merge node's anchor push. A `worker.a -> merge.integrate` plan is started; the worker is completed
   through `OnNodeEvent`, the merge pass runs while its `PublishAnchor` is in flight, and the test
   asserts `fakeMergeController.enqueueCallCount() == 0`. Releasing the hold must let
   `OnGitTaskResult` latch `BaseAnchorPublished`, after which a pass enqueues the candidate with
   `BasedSource == git.BaseBranchName(runID, "merge.integrate")`.
2. **Green** — move the dispatcher gate from the 0-candidate branch to immediately after
   `ensureBaseAnchorLocked` in `reconcileMergeNodeLocked`, mirroring the worker path.
3. **Refactor/verify** — no further refactor expected; run the targeted tests, then
   `go run ./scripts/check-go-quality.go`.

## Files

* `internal/actor/run/run_actor.go` — move one guard (4 lines of code, comment preserved).
* `internal/actor/run/task_dispatcher_async_test.go` — new regression test.

## Risks & Mitigations

* *Regression for synchronous runs*: the moved guard is still conditioned on
  `a.opts.TaskDispatcher != nil`, so synchronous runs (which anchor inline) are unaffected.
* *Double suspend*: the gate runs after `ensureBaseAnchorLocked` has already queued the pending
  operation, exactly like the worker path, so no extra task is queued and the in-flight lease is
  reused.
