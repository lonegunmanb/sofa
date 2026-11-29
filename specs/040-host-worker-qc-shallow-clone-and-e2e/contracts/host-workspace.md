# Contract — Host workspace (`.sofa` exclusion, shallow clone, worktree sync)

Package: `internal/git`
File: `internal/git/host_workspace.go` (new), `internal/git/pathmatch.go` (extended)

## API

```go
// SofaExcludePattern is the standalone line written into <workspace>/.git/info/exclude so that
// .sofa/** can never be staged by git add -A (or even git add -f .sofa/...).
const SofaExcludePattern = "/.sofa/"

// EnsureSofaExclude idempotently ensures <workspaceDir>/.git/info/exclude contains
// SofaExcludePattern as a standalone line. Existing lines are preserved, CRLF is normalised to LF,
// duplicate patterns are not added, and a symlinked .git, .git/info, or .git/info/exclude is
// rejected. The file is written atomically (temp file + rename) with mode 0644. .gitignore is
// never touched.
func (a *CLIAdapter) EnsureSofaExclude(ctx context.Context, workspaceDir string) error

// CloneShallowSnapshot creates a depth-1, non-local clone of srcWorkspaceDir at destDir.
//
// It runs: git clone --depth=1 --no-local file://<abs-src> <destDir>
// and then asserts <destDir>/.git/shallow exists. destDir must not exist or must be an empty
// directory. --no-local guarantees no object hardlinks into the source repository.
func (a *CLIAdapter) CloneShallowSnapshot(ctx context.Context, srcWorkspaceDir, destDir string) error

// SyncWorktreeChanges copies the uncommitted add/modify/delete set reported by
// StatusPaths(ctx, srcDir) into destDir. Paths whose first segment is ".git" or ".sofa" are
// skipped, so .sofa is never copied. Modified/added/untracked regular files are copied with the
// source permission bits; deletions remove the path inside destDir with strict containment.
func (a *CLIAdapter) SyncWorktreeChanges(ctx context.Context, srcDir, destDir string) error
```

The runner-side seam (declared in `internal/worker/runner`, not in `internal/git`, so that
`git.Adapter` and every existing fake stay source-compatible):

```go
type hostWorkspaceGit interface {
    EnsureSofaExclude(ctx context.Context, workspaceDir string) error
    CloneShallowSnapshot(ctx context.Context, srcWorkspaceDir, destDir string) error
    SyncWorktreeChanges(ctx context.Context, srcDir, destDir string) error
}
```

## Forbidden-prefix gate

```go
// FindUnauthorizedPathsWithForbidden is FindUnauthorizedPaths plus a hard deny-list: any changed
// path (or rename OldPath) whose first "/"-segment matches one of forbiddenPrefixes is always
// unauthorized, even when it matches writableGlobs such as "**".
// A forbidden prefix is compared after trimming a trailing "/" (e.g. ".sofa/" ~ ".sofa").
func FindUnauthorizedPathsWithForbidden(changed []ChangedPath, writableGlobs []string, forbiddenPrefixes []string) []string

// FindUnauthorizedPaths is FindUnauthorizedPathsWithForbidden(changed, writableGlobs, nil).
func FindUnauthorizedPaths(changed []ChangedPath, writableGlobs []string) []string
```

`writableGlobs == nil` still means "allow all", but a forbidden prefix always wins. An empty
non-nil `writableGlobs` still means "forbid all".

The runner passes `[]string{".sofa/"}` in host mode to every status gate:
post-freeze, `ValidateWorkspaceForHandoff`, and `rollbackUnauthorizedIfPresent`.

## Frozen error strings

| Situation | Error |
|-----------|-------|
| symlinked `.git` | `sofa exclude: ".git" "<abs path>" must not be a symlink` |
| symlinked `.git/info` | `sofa exclude: ".git/info" "<abs path>" must not be a symlink` |
| symlinked `.git/info/exclude` | `sofa exclude: ".git/info/exclude" "<abs path>" must not be a symlink` |
| dest exists and non-empty | `git shallow clone: destination "<dest>" must not exist or must be empty` |
| clone did not produce `.git/shallow` | `git shallow clone: "<dest>" is not a shallow clone (missing .git/shallow); --depth=1 was not honoured` |
| source path is a symlink | `git worktree sync: source path "<rel>" is a symlink` |
| path escapes dest/src | `git worktree sync: path "<rel>" escapes the workspace` |
| source workspace missing | `git worktree sync: source workspace "<abs dir>" does not exist` |

Paths are formatted with `%q`; tests must build expectations with `strconv.Quote(path)` so Windows
backslashes are escaped identically.

## Platform notes

* `fileURLForPath` returns `file:///` + `filepath.ToSlash(abs)` with the leading separator
  preserved, i.e. `file:///home/u/ws` on Unix and `file:///C:/ws` on Windows (drive colons are
  legal in the path component of a `file:` URL).
* `--no-local` is mandatory: without it git hardlinks `.git/objects` from a local-path source, and
  a later source mutation could corrupt the clone.
* Git-visible paths inside the functions use `/`; filesystem operations use `filepath`.