# Implementation Plan: Windows host tool to record Git executable mode (Issue #25)

**Feature Directory**: `specs/fix-issue25-windows-git-chmod/`

**Approach**: extend the existing host-tool + host-Git boundaries rather than adding a new process or
letting the Agent touch `.git`. The session package owns the gate and the path fence; the git package
owns index mutation; the worker runner is the only place that knows whether a host workspace exists.

## Design

### 1. `internal/git` — index mode as the durable source of truth

- `ExecutableModeSetter` interface in `adapter.go` with a compile-time assertion for `*CLIAdapter`.
- `SetExecutableMode(ctx, workspaceDir, paths, executable bool) error`:
  - `normalizeWorkspaceRelPaths` → strict validation (`validateStrictWorkspaceRelPath`) and
    de-duplication; rejects non-canonical input instead of cleaning it;
  - `git add -- <paths>` then `git update-index --chmod=+x|-x -- <paths>`.
- `validateStrictWorkspaceRelPath` layers on the pre-existing `validateWorkspaceRelPath` (NUL,
  backslash, absolute/drive path, `.git` first segment, `..` escape) with `:` rejection, exact
  canonical form, and a case-insensitive `.git` check on every segment. `RevertPaths` keeps using the
  lenient validator so restore behavior is unchanged.
- `stageAllPreservingExecutableModes`: list `100755` paths from `ls-files --stage -z` **before**
  `add -A`, list `ls-files --cached -z` **after**, and re-apply `update-index --chmod=+x` to the
  intersection. Deleted paths drop out naturally because they no longer appear in the cached list.
- Replace `add -A` with this helper in `CommitQCBoundary` and `CommitAllAndPush` so nothing between the
  tool call and the commit can reset the mode.

### 2. `internal/session` — gate, fence, tool

- `isReadOnlyQCSessionRole(role)` — case-insensitive `qc`.
- `normalizeGitChmodPath` / `validateGitChmodPaths` / `gitChmodPathWritable` / `pathWithinRoot` in
  `gates.go`: canonicalization, `.git`/`..`/`:`/backslash/NUL rejection, `writable_paths` parity with
  `git.FindUnauthorizedPaths`, `Lstat` non-symlink + regular-file check, `EvalSymlinks` containment.
- `git_chmod.go`:
  - `ToolSofaGitChmod = "sofa_git_chmod"`;
  - schema with `paths` (array, `minItems: 1`) and `executable` (boolean, `default: true`);
  - `gitChmodHandler` decodes with `decodeStrictJSONObject`, defaults `executable` to true via
    `*bool`, re-checks the QC and Windows gates, validates paths, then calls the setter;
  - `gitChmodMountable` requires setter + host workspace + non-QC + Windows; `gitChmodHostOS`
    prefers the injected `HostOS` for tests.
- `WorkProtocolOptions` gains `HostWorkspaceDir`, `SessionRole`, `HostOS`, `GitExecutableMode`;
  `WorkProtocolTools` mounts the spec/handler only when `gitChmodMountable`.
- `WorkSessionConfig` gains the same fields and `RunWorkPhase` forwards them.

### 3. `internal/worker/runner` — host-only wiring

- `hostGitWorkspaceDir` is set from the verdict/host workspace **only** when `p.HostMode`, so container
  sessions never hand container-internal paths to host Git.
- `gitExecutableModeSetterFor(adapter git.Adapter)` type-asserts `session.GitExecutableModeSetter`;
  fake and container adapters silently disable the tool instead of failing the run.

## Testing (Red → Green → Refactor)

Tier 1 (no external processes):

1. `internal/git/cli_exec_mode_test.go` — command shapes for `+x`/`-x`, fenced-path rejection before
   Git, `add -A` replacement ordering, and deleted-path filtering (via `runGitHook`).
2. `internal/session/git_chmod_test.go` — mount matrix (Windows/Work, QC, Linux, missing setter,
   missing host dir), default `+x`, explicit `-x`, fence table, `writable_paths` semantics, unknown
   argument rejection, host Git failure projection.

Tier 2 (`//go:build integration`, real Git):

3. `internal/git/cli_exec_mode_integration_test.go` — `SetExecutableMode` yields `100755`/`100644` in
   `ls-files --stage`, and both `CommitQCBoundary` and `CommitAllAndPush` keep `100755` in
   `ls-tree HEAD`.

## Risk / rollback

- `add -A` replacement is behavior-preserving for non-executable files; on POSIX it re-applies modes
  that would otherwise be lost. If a host Git lacks `update-index`, only the mode restore fails and the
  commit path surfaces the error.
- The tool is unreachable unless all gates pass, so Linux/macOS Work sessions and every QC session are
  byte-for-byte unchanged.
