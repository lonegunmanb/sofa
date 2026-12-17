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
- [x] T010 Review `ValidateWorkspaceLimits` behavior (initial design left it unchanged; superseded by T020 after QC-003).

## Phase 3: Verification & Summary

- [x] T011 Run focused `go test ./internal/git/...` and confirm green, including the new matcher tests.
- [x] T012 Run `go run ./scripts/check-go-quality.go` and fix all findings.
- [x] T013 Review the final diff for scope isolation, mark all tasks complete, and write `/.sofa/artifacts/summary.md`.

## Phase 4: QC Rework (QC-001 through QC-004)

- [x] T014 Add failing regression tests for stale-parent pruning with ignored descendants and deleted tracked siblings (QC-001).
- [x] T015 Add failing regression tests for symlinked and FIFO `.gitignore` entries (QC-002).
- [x] T016 Add failing regression tests asserting `SyncWorktreeFiles` makes no Git call in the untrusted source and keeps pre-copy limits (QC-003).
- [x] T017 Add failing regression tests for UTF-8 BOM ignore files and literal edge hyphens in bracket classes (QC-004).
- [x] T018 Preserve skipped paths and ancestors during pruning and remove stale entries bottom-up with `Remove` instead of `RemoveAll` (QC-001).
- [x] T019 Check `srcRoot.Lstat` before opening `.gitignore`, verify the opened regular inode, and use non-blocking Unix opens (QC-002).
- [x] T020 Replace the source-side `ValidateWorkspaceLimits` call with `validateMirrorSourceLimits` walking `srcRoot` with the mirror's ignore and tracked-path decisions (QC-003).
- [x] T021 Strip the UTF-8 BOM per ignore file and translate literal/edge hyphens and leading `]` in bracket classes (QC-004).
- [x] T022 Run `go test ./internal/git/...`, `-race`, focused integration tests, Windows/macOS cross-compilation, and `go run ./scripts/check-go-quality.go` (all green).

## Phase 5: QC Rework (QC-005)

- [x] T023 Add success regressions proving a small edit reaches the destination alongside 5,000 byte-identical unchanged tracked files and alongside an unchanged tracked file over 50 MiB.
- [x] T024 Add rejection regressions for a genuinely modified oversized tracked file and for more than 5,000 changed tracked paths, asserting the destination remains untouched before mirroring writes.
- [x] T025 Split tracked files from protected ancestors in `mirrorTrackedIndex` and compare tracked source entries against the trusted destination checkout (type, Git-relevant executable mode, and streamed content) so unchanged tracked entries are excluded from both limits and error samples while tracked protection stays independent of limit accounting.
- [x] T026 Run targeted `go test ./internal/git`, `go test -race ./internal/git`, focused integration tests, Windows/macOS cross-compilation, and `golangci-lint run ./internal/git` (all green).
