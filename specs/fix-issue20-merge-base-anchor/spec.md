# Bug Fix Specification: Gate non-empty merge dispatch on `TaskDispatcher` `BaseAnchorPublished`

**Feature Branch**: `fix-issue20-merge-base-anchor`

**Created**: 2026-12-06

**Status**: Ready for implementation

**Input**: GitHub Issue #20 — `fix(run): gate non-empty merge dispatch on TaskDispatcher BaseAnchorPublished`.

## Bug Report

When a Run uses the async `TaskDispatcher` (slice 111) every slow Git side effect — including the
mandatory `sofa/base/<run>/<node>` anti-GC anchor publication — leaves the actor turn. The RunActor
must therefore suspend a node until `GitOpPublishAnchor` is confirmed (`BaseAnchorPublished ==
true`). The worker dispatch path already enforces that gate; the merge dispatch path only enforces it
for the 0-candidate pass-through arm.

A merge node with a non-empty `ExpectedSources` therefore streams candidates to `MergeActor` while
its own base anchor is still unpublished. `MergeActor` clones/fetches `sofa/base/...`, which does not
exist on `origin` yet, and the merge fails with:

```
fatal: couldn't find remote ref refs/heads/sofa/base/...
```

## Root Cause

`internal/actor/run/run_actor.go` (`reconcileMergeNodeLocked`):

1. `ensureBaseAnchorLocked(...)` is called; in dispatcher mode it enqueues an asynchronous
   `GitOpPublishAnchor` and leaves `rec.BaseAnchorPublished == false` until `OnGitTaskResult`
   confirms the push succeeded.
2. The guard `if a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished { return nil }` exists
   **only** inside the `if rec.SourcesKnown && len(rec.ExpectedSources) == 0` branch.
3. For non-empty `ExpectedSources` execution falls through to `dispatchBaseSource(rec,
   rec.BasedSource)` (which returns `rec.BaseAnchorRef` — `sofa/base/...`) and immediately appends an
   `enqueueMergeAction` for `MergeActor`, before that ref exists on `origin`.

## Required Behavior

* While the merge node's `GitOpPublishAnchor` is outstanding, the reconcile pass MUST persist the
  pending Git operation and return without enqueuing any candidate.
* After `OnGitTaskResult` latches `BaseAnchorPublished == true` and the next pass runs, candidates
  MUST be enqueued with `BasedSource == sofa/base/<run>/<merge node>`.
* Synchronous (no `TaskDispatcher`) behaviour MUST be unchanged.

## Scope

Strictly limited to the merge dispatch gate and its regression unit test; no other subsystem is
touched.
