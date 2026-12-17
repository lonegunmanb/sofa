# Feature Specification: Respect `.gitignore` During Isolated Worktree Mirroring

**Feature Branch**: `fix-issue95-gitignore-worktree-mirror`

**Created**: 2026-12-17

**Status**: Draft

**Input**: GitHub Issue #95 (`git: respect .gitignore during mirrorSourceWorktree to skip ignored directories and container symlinks`).

## Problem Statement

`SyncWorktreeFiles` mirrors the untrusted `work-workspace` into the trusted `trusted-repo` by walking every source entry. It only skips top-level `.git` and `.sofa`; `.gitignore`d untracked directories such as `web/node_modules`, `.venv`, `target/`, and build outputs are walked and copied. On a Windows host with Linux Podman containers, Linux symlinks inside those directories (for example `web/node_modules/.bin/css-beautify`) appear as irregular entries and fail the mirror walk. Walking ignored trees also wastes I/O and can mirror container-only build artifacts into the trusted repository.

## Requirements

1. **Pure-Go hierarchical `.gitignore` parsing**: Read `.gitignore` files through `srcRoot` as plain text, using `srcRoot.Lstat` before opening and loading rules only from regular files; never invoke `git` inside the untrusted `work-workspace`. Non-regular entries (including FIFOs, directories, and symlinks such as `.gitignore -> rules`) are not loaded as ignore rules and must not block the mirror. Strip a leading UTF-8 BOM from every ignore file. Support `*`, `?`, `[...]` (including `[!...]` and literal edge hyphens such as `[a-z0-9_-]`), leading `/` anchoring, trailing `/` directory-only matching, `**`, comments `#`, negation `!`, escaped `#`/`!`, and nested `.gitignore` precedence (deeper files override shallower files; later lines override earlier lines).
2. **Tracked-path protection**: Read tracked paths from the trusted destination repository (`dstWorktree`) via `git ls-files --cached -z`. Protect every tracked path and every ancestor directory of a tracked path so a container-modified `.gitignore` can never hide edits to or deletions of tracked files. A non-git destination has no tracked paths.
3. **Consistent skip behavior and pruning**: Apply the same matcher in `mirrorSourceWorktree` and `pruneMirrorDestination`, skipping ignored untracked directories with `fs.SkipDir` before descending into symlinks or irregular entries. Pruning removes stale children bottom-up and preserves stale ancestor directories that still contain skipped ignored descendants, instead of recursively deleting them with `RemoveAll`.
4. **Gitignore directory semantics**: A directory excluded by a rule excludes its descendants (Git's "cannot re-include below an excluded directory" rule), while negation of a non-excluded directory (for example `logs/*` plus `!logs/keep/`) works. Unanchored patterns match basenames at any depth; patterns with a slash match relative to the `.gitignore` directory. A trailing `/**` matches descendants, not the directory itself.
5. **Git-free mirror preflight**: Before copying any file, enforce the existing `MaxStagedFileBytes` and `MaxStagedFiles` limits by walking the untrusted source through `srcRoot` with the same ignore and tracked-path decisions as the mirror. Matching `ValidateWorkspaceLimits`, both limits apply only to untracked paths and actual tracked changes (modifications and deletions); tracked entries identical to the trusted destination checkout are excluded from both limits and error samples. Unchanged detection compares type, Git-relevant executable mode, and content against the trusted destination without running `git` in the untrusted source, while tracked-path protection remains independent so ignored tracked edits and deletions still mirror. `ValidateWorkspaceLimits` remains available for trusted workspaces and continues to use `git status` without `--ignored`.

## User Scenarios & Testing

### User Story 1 - Skip ignored build output safely (Priority: P1)

As a worker runner, I need mirroring to skip `.gitignore`d directories so container-created dependency trees and symlinks never break or pollute the trusted repo.

**Acceptance Scenarios**:
1. Given `node_modules/` in root `.gitignore` and a Linux symlink inside `node_modules/.bin`, when `SyncWorktreeFiles` runs, then the symlink is never visited or copied and mirroring succeeds.
2. Given an ignored directory containing an irregular filesystem entry, when the source worktree is mirrored, then the walk skips the directory and does not fail.
3. Given a symlinked `.gitignore` that points at a local rules file, when mirroring, then the symlink is not followed for ignore rules and ordinary source files named by the target rules are still mirrored.
4. Given a FIFO named `.gitignore`, when mirroring, then the read does not block and the entry is handled through ordinary unsupported-entry mirroring rather than being opened as a rules file.
5. Given a source `.gitignore` with a UTF-8 BOM and `node_modules/` on line 1 plus `cache-[a-z0-9_-]/` on line 2, when mirroring, then `web/node_modules` and matching cache directories are skipped.

### User Story 2 - Honor nested `.gitignore` and negation (Priority: P1)

As a repository author, I need nested `.gitignore` files and negation rules to behave like Git so legitimate untracked files are still mirrored.

**Acceptance Scenarios**:
1. Given root `*.log` and `sub/.gitignore` containing `!important.log`, when mirroring, then `sub/important.log` is mirrored while `sub/other.log` is skipped.
2. Given `build/*` and `!build/keep.txt`, then `build/keep.txt` is mirrored and other build output is skipped.
3. Given an ignored parent directory `ignored/` and `!ignored/keep.txt`, then `ignored` is skipped entirely, matching Git.

### User Story 3 - Never hide tracked edits or deletions (Priority: P0)

As a security reviewer, I need a container-modified `.gitignore` to never prevent tracked edits or deletions from reaching the trusted repository.

**Acceptance Scenarios**:
1. Given a tracked `dir/tracked.txt` and a modified `.gitignore` containing `*.txt` and `dir/`, when source modifies `dir/tracked.txt`, then the edit is mirrored to the trusted repo.
2. Given the same modified `.gitignore` and a deleted tracked file, when mirroring and pruning run, then the tracked file is removed from the trusted repo.
3. Tracked paths come only from the trusted destination repo; no `git` command or mirror preflight runs in the untrusted source worktree.

### User Story 4 - Consistent destination pruning (Priority: P2)

As a worker runner, I need destination pruning to skip ignored untracked directories and still remove stale non-ignored paths and deleted tracked paths.

**Acceptance Scenarios**:
1. Given stale non-ignored files/directories in the destination, then pruning removes them.
2. Given an ignored untracked directory in the destination, then pruning skips it with `fs.SkipDir` and preserves it without walking its contents.
3. Given a stale parent directory that is absent from the source but contains an ignored subtree, then pruning removes stale siblings and deleted tracked siblings while preserving the ignored subtree and its ancestor directory.
4. Given a deleted tracked path matched by a modified `.gitignore`, then pruning removes it from the destination.

## Success Criteria

- Unit tests cover pattern syntax (including UTF-8 BOMs and literal edge hyphens in bracket classes), nested `.gitignore` precedence, negation, tracked-path protection for edits and deletions, pruning (including stale parents with ignored descendants), ignored directories containing symlinks/irregular entries, non-regular `.gitignore` files, and the absence of source-side Git calls.
- The pre-copy size and count limits remain enforced without running Git in the untrusted source, apply only to untracked or changed paths, and allow a small edit alongside 5,000 unchanged tracked files or an unchanged tracked file over 50 MiB while still rejecting genuinely excessive or oversized changes before any destination write.
- `go run ./scripts/check-go-quality.go` passes for all changes in `internal/git`.
- Only `internal/git/**` and `specs/fix-issue95-gitignore-worktree-mirror/**` are modified.
