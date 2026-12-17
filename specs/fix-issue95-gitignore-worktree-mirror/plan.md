# Implementation Plan: Respect `.gitignore` During Isolated Worktree Mirroring

**Feature**: `fix-issue95-gitignore-worktree-mirror`

**Constitution Check**:
- Pure Go Tier 1 unit tests (no external git processes) for all matcher and mirror behavior.
- No changes to `nib/**`, `plugins/**`, HCL/golden integration, or actor topology.
- Root `.golangci.yml` hard gates respected: functions kept below 80 lines and cognitive complexity below 30, errors wrapped with `%w`.

## Technical Approach

### 1. Pure-Go `.gitignore` matcher (`internal/git/mirror_gitignore.go`)

- Parse each `.gitignore` file lazily from `srcRoot` with an 8 MiB read cap (reusing `maxGitignoreBytes`). Call `srcRoot.Lstat` before opening and load rules only from regular files; after opening, verify the opened file is still the same regular inode (`os.SameFile`). On Unix, open with `O_NONBLOCK` so a FIFO swapped in after `Lstat` cannot block the mirror; on Windows, use `os.Root.Open`. Treat missing or non-regular files (including FIFOs and symlinks) as no rules; never run git in the source worktree.
- Strip a leading UTF-8 BOM from each ignore file before parsing.
- Parse lines into `mirrorIgnoreRule` records: strip `\r` and unescaped trailing spaces, skip blank/comment lines, record negation (`!`), dir-only (trailing `/`), anchoring (leading `/` or any remaining `/`), and pre-split path segments.
- Match segments using a DP that gives standard `**` semantics: leading/middle `**` matches zero or more segments; a trailing `**` after a prefix requires one or more segments (so `abc/**` does not match `abc`). Translate bracket classes to Go `path.Match` syntax: convert leading `!` to `^`, escape a leading literal `]` and standalone/literal hyphens (including edge hyphens such as `[a-z0-9_-]` and `[-a-z]`), and preserve valid `lo-hi` ranges. Let `path.Match` handle `*`, `?`, escapes, and ranges per segment.
- Unanchored patterns match the basename at any depth; anchored patterns match relative to the `.gitignore` directory. Deeper `.gitignore` files are evaluated after shallower ones; later matching lines win.
- `isIgnored` checks strict ancestor directories first: if an ancestor is ignored, all descendants are ignored (unless protected), implementing Git's "cannot re-include below an excluded directory" rule.

### 2. Tracked-path protection and baseline

- Add `(*CLIAdapter).mirrorTrackedPaths(ctx, dstAbs)`: when `dstAbs/.git` exists, run `git -c core.quotepath=false ls-files --cached -z` in the trusted destination and return a `mirrorTrackedIndex` that keeps tracked file paths separate from the protected set of tracked paths plus all ancestor directories. If the destination is not a git repository, return empty sets.
- `mirrorIgnoreMatcher.shouldSkip` returns `false` for any protected path, so ignored tracked files and their ancestor directories are always walked, mirrored, and eligible for deletion pruning. Tracked-path protection is independent of limit accounting.

### 3. Mirror and prune integration (`internal/git/isolated_workspace.go`)

- Build the matcher once in `SyncWorktreeFiles` from `srcRoot` and the tracked set from `dstAbs`.
- Enforce the pre-copy size and count limits with `validateMirrorSourceLimits(ctx, srcRoot, dstRoot, ignorer)` before creating/writing the destination. It walks the untrusted source through `srcRoot`, applies the same `shouldSkipMirrorEntry` decisions (ignore rules plus tracked-path protection), and counts only untracked paths and actual tracked changes (modified or deleted tracked paths). Tracked entries are compared with the trusted destination checkout using `dstRoot` (entry type, Git-relevant executable mode, and streamed content equality); unchanged tracked entries are excluded from both the count and `MaxStagedFileBytes` checks and from error samples. Untracked and changed regular files are checked against `MaxStagedFileBytes` and the total checked count against `MaxStagedFiles` before any destination write, returning `*WorkspaceLimitError` without invoking Git in the source.
- In `mirrorSourceWorktree`, after `skipMirrorRoot`, consult `shouldSkip(p, d.IsDir())`; when skipping a directory return `fs.SkipDir`, when skipping a file return `nil`. Skipped entries are not added to `present`.
- In `pruneMirrorDestination`, after `skipMirrorRoot`, consult the same matcher before appending stale entries; ignored untracked directories return `fs.SkipDir`, and every skipped path plus all of its ancestor directories is recorded in a `preserved` set. Stale entries are reversed and removed individually with `dstRoot.Remove` (never `RemoveAll`), skipping preserved paths, so a stale parent that still contains an ignored subtree is retained while stale siblings and deleted tracked siblings are removed.
- Keep `ValidateWorkspaceLimits` unchanged for trusted workspaces; `SyncWorktreeFiles` no longer calls it because that would run `git status` in the untrusted source.

## Files Touched

- `internal/git/mirror_gitignore.go` (new): BOM-aware parser, bracket translator, matcher, regular-file reader, tracked-path collection.
- `internal/git/mirror_open_unix.go` (new): non-blocking Unix open for `.gitignore` reads.
- `internal/git/mirror_open_windows.go` (new): Windows `.gitignore` open helper.
- `internal/git/mirror_gitignore_test.go` (new): pattern, BOM, bracket edge cases, nested precedence, negation, tracked protection, Git-free preflight, stale-parent pruning, and symlink tests.
- `internal/git/mirror_gitignore_unix_test.go` (new): ignored-directory FIFO and non-blocking FIFO `.gitignore` tests.
- `internal/git/isolated_workspace.go`: wire matcher and Git-free preflight into `SyncWorktreeFiles`, `mirrorSourceWorktree`, and `pruneMirrorDestination`.
- `specs/fix-issue95-gitignore-worktree-mirror/{spec,plan,tasks}.md`.

## Risks & Mitigations

- **Tracked-file hiding**: Protected set includes ancestors; covered by tests where a modified `.gitignore` ignores tracked files and directories.
- **Wrong `**` semantics**: Trailing `**` requires one or more segments; table-driven tests mirror real Git behavior.
- **Prune walking ignored trees**: Matcher runs before stale collection and returns `fs.SkipDir`; skipped paths and their ancestors are recorded in `preserved`, and stale entries are removed bottom-up with `Remove` rather than `RemoveAll`; tested with a stale parent holding both an ignored subtree and stale/deleted tracked siblings.
- **Non-regular `.gitignore`**: `Lstat` precedes open, opened inode is verified with `os.SameFile`, and Unix opens use `O_NONBLOCK`; symlinked `.gitignore` files are not followed for rules, FIFOs do not block, and unsupported entries keep ordinary mirror error handling.
- **Source-side Git execution**: The preflight walks `srcRoot` directly and never calls `runGit` in the untrusted source; only `ls-files` runs in the trusted destination.
- **Unchanged tracked files blocking edits**: The preflight compares tracked entries against the trusted destination checkout and excludes unchanged tracked entries from both limits and error samples, so a small edit still succeeds with 5,000 unchanged tracked files or an existing tracked file over 50 MiB, while a genuinely modified oversized tracked file or more than 5,000 changes is rejected before writing.
- **Invalid, BOM-prefixed, or huge `.gitignore`**: UTF-8 BOM is stripped per file, read cap and malformed-pattern handling avoid unbounded memory, bracket edge hyphens are translated before `path.Match`, and `path.Match` errors are treated as non-matches.
- **Non-git destinations in unit tests**: A missing `.git` yields an empty tracked set; the existing pure-filesystem test uses a no-op hook for its synthetic `.git` directory.
