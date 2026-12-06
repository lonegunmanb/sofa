# Tasks: `fix-issue20-merge-base-anchor`

**Input**: `spec.md`, `plan.md`

## Phase 1 — RED (test first, must fail before any production edit)

- [x] T001 Add `TestRunActor_NonEmptyMergeWaitsForAsyncAnchorBeforeEnqueueing` to
      `internal/actor/run/task_dispatcher_async_test.go` with a `worker.a -> merge.integrate` plan,
      production `DefaultTaskDispatcher`, and a held `sofa/base/.../merge.integrate` anchor push.
- [x] T002 Assert no candidate is enqueued while `BaseAnchorPublished == false` (fails before the
      production change).
- [x] T003 After the hold is released and `OnGitTaskResult` latches publication, assert
      `MergeActor.EnqueueCandidate` is called with `BasedSource == sofa/base/<run>/merge.integrate`.

## Phase 2 — GREEN (minimal production change)

- [x] T004 `internal/actor/run/run_actor.go`: move
      `if a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished { return nil }` to immediately
      after `ensureBaseAnchorLocked` in `reconcileMergeNodeLocked`, before the 0-candidate branch,
      and remove the now-redundant copy inside that branch.

## Phase 3 — VERIFICATION

- [x] T005 `gofmt -l internal/actor/run` and `go vet ./...`.
- [x] T006 `go test ./internal/actor/run/ -count=1` (targeted regression suite).
- [x] T007 `go run ./scripts/check-go-quality.go`.
