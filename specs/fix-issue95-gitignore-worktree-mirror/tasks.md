# Tasks: Respect `.gitignore` During Isolated Worktree Mirroring

**Input**: Design documents from `specs/fix-issue95-gitignore-worktree-mirror/`

## Phase 1: Specification & Red Tests

- [x] T001 Write `spec.md` and `plan.md` covering `.gitignore` parsing, tracked protection, pruning, and scope constraints.
- [x] T002 Add failing table-driven tests for `*`, `?`, `[...]`/`[!...]`, leading `/`, trailing `/`, `**`, comments, escapes, and negation.
- [x] T003 Add failing mirror tests for nested `.gitignore` precedence, negation, and parent-directory exclusion.
- [x] T004 Add failing tests proving tracked edits and deletions survive a container-modified `.gitignore`, and that `ls-files` only runs on the trusted destination.
- [x] T005 Add failing pruning tests for stale non-ignored paths, ignored untracked directories, and deleted tracked paths matched by `.gitignore`.
- [x] T006 Add failing tests for ignored directories containing escaping symlinks and irregular entries.

## Phase 2: Implementation

- [x] T007 Implement pure-Go `.gitignore` parsing and hierarchical matching in `internal/git/mirror_gitignore.go`.
- [x] T008 Implement trusted-destination tracked-path collection with ancestor protection.
- [x] T009 Wire the matcher into `SyncWorktreeFiles`, `mirrorSourceWorktree`, and `pruneMirrorDestination` with `fs.SkipDir` for ignored untracked directories.
- [x] T010 Verify `ValidateWorkspaceLimits` does not walk the source worktree and requires no production change.

## Phase 3: Verification & Summary

- [x] T011 Run focused `go test ./internal/git/...` and confirm green, including the new matcher tests.
- [x] T012 Run `go run ./scripts/check-go-quality.go` and fix all findings.
- [x] T013 Review the final diff for scope isolation, mark all tasks complete, and write `/.sofa/artifacts/summary.md`.
