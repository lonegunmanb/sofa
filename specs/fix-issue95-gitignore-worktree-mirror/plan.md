# Implementation Plan: Respect `.gitignore` During Isolated Worktree Mirroring

**Feature**: `fix-issue95-gitignore-worktree-mirror`

**Constitution Check**:
- Pure Go Tier 1 unit tests (no external git processes) for all matcher and mirror behavior.
- No changes to `nib/**`, `plugins/**`, HCL/golden integration, or actor topology.
- Root `.golangci.yml` hard gates respected: functions kept below 80 lines and cognitive complexity below 30, errors wrapped with `%w`.

## Technical Approach

### 1. Pure-Go `.gitignore` matcher (`internal/git/mirror_gitignore.go`)

- Parse each `.gitignore` file lazily from `srcRoot.Open` with an 8 MiB read cap (reusing `maxGitignoreBytes`). Treat missing or non-regular files as no rules; never run git in the source worktree.
- Parse lines into `mirrorIgnoreRule` records: strip `\r` and unescaped trailing spaces, skip blank/comment lines, record negation (`!`), dir-only (trailing `/`), anchoring (leading `/` or any remaining `/`), and pre-split path segments.
- Match segments using a DP that gives standard `**` semantics: leading/middle `**` matches zero or more segments; a trailing `**` after a prefix requires one or more segments (so `abc/**` does not match `abc`). Translate `[!...]` character classes to Go `path.Match`'s `[^...]` form, and let `path.Match` handle `*`, `?`, escapes, and ranges per segment.
- Unanchored patterns match the basename at any depth; anchored patterns match relative to the `.gitignore` directory. Deeper `.gitignore` files are evaluated after shallower ones; later matching lines win.
- `isIgnored` checks strict ancestor directories first: if an ancestor is ignored, all descendants are ignored (unless protected), implementing Git's "cannot re-include below an excluded directory" rule.

### 2. Tracked-path protection

- Add `(*CLIAdapter).mirrorTrackedPaths(ctx, dstAbs)`: when `dstAbs/.git` exists, run `git -c core.quotepath=false ls-files --cached -z` in the trusted destination and populate a protected set with each tracked path and all its ancestor directories. If the destination is not a git repository, return an empty set.
- `mirrorIgnoreMatcher.shouldSkip` returns `false` for any protected path, so ignored tracked files and their ancestor directories are always walked, mirrored, and eligible for deletion pruning.

### 3. Mirror and prune integration (`internal/git/isolated_workspace.go`)

- Build the matcher once in `SyncWorktreeFiles` from `srcRoot` and the tracked set from `dstAbs`.
- In `mirrorSourceWorktree`, after `skipMirrorRoot`, consult `shouldSkip(p, d.IsDir())`; when skipping a directory return `fs.SkipDir`, when skipping a file return `nil`. Skipped entries are not added to `present`.
- In `pruneMirrorDestination`, after `skipMirrorRoot`, consult the same matcher before appending stale entries; ignored untracked directories return `fs.SkipDir` and are preserved without walking. Protected paths are never skipped.
- `ValidateWorkspaceLimits` uses `git status --porcelain=v1 -z -uall` without `--ignored` and does not walk the source worktree, so it already excludes ignored directories and needs no production change.

## Files Touched

- `internal/git/mirror_gitignore.go` (new): parser, matcher, tracked-path collection.
- `internal/git/mirror_gitignore_test.go` (new): pattern, nested, negation, tracked protection, pruning, and symlink/FIFO tests.
- `internal/git/isolated_workspace.go`: wire matcher into `SyncWorktreeFiles`, `mirrorSourceWorktree`, and `pruneMirrorDestination`.
- `internal/git/isolated_workspace_test.go`: supply a no-op git hook for the pure-filesystem `.git` preservation test so it does not require a valid git repository.
- `specs/fix-issue95-gitignore-worktree-mirror/{spec,plan,tasks}.md`.

## Risks & Mitigations

- **Tracked-file hiding**: Protected set includes ancestors; covered by tests where a modified `.gitignore` ignores tracked files and directories.
- **Wrong `**` semantics**: Trailing `**` requires one or more segments; table-driven tests mirror real Git behavior.
- **Prune walking ignored trees**: Matcher runs before stale collection and returns `fs.SkipDir`; tested with ignored directories containing symlinks/FIFOs.
- **Invalid or huge `.gitignore`**: Read cap and malformed-pattern handling avoid unbounded memory; `path.Match` errors are treated as non-matches.
- **Non-git destinations in unit tests**: A missing `.git` yields an empty tracked set; the existing pure-filesystem test uses a no-op hook for its synthetic `.git` directory.
