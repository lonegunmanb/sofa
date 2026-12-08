# Feature Specification: Windows host tool to record Git executable mode (Issue #25)

**Feature Directory**: `specs/fix-issue25-windows-git-chmod/`

**Status**: Implemented by this slice

**Issue**: GitHub Issue #25 — `feat(session,git): add Windows host tool to record Git executable mode (100755) without exposing .git`

## Problem

On Windows hosts the filesystem cannot express the POSIX executable bit, so an Agent that creates a
shell script (`scripts/run.sh`, `cmd/tool`, hooks) can never make Git record mode `100755`. The only
durable mechanism is the Git index mode (`git update-index --chmod=+x`), which requires running Git on
the **host**. Letting the Agent shell into `.git` to do this by hand is unacceptable: `.git/` holds
credentials, hooks and objects, and the Agent must never be able to read or write it.

Additionally, both commit paths (`CommitQCBoundary`, `CommitAllAndPush`) stage with `git add -A`. On a
POSIX host that resets an index-recorded `100755` back to `100644`, because the worktree mode is what
`add` reads; on Windows the bit only ever lives in the index. So a mode recorded by the new tool would
silently disappear at the next checkpoint commit.

## Scope

In scope:

- `internal/session/git_chmod.go` (new) — `sofa_git_chmod` host tool: schema, mount gate, handler.
- `internal/session/gates.go` — path fence and read-only QC role predicate.
- `internal/session/protocol_tools.go`, `internal/session/runner.go` — option/wiring plumbing.
- `internal/worker/runner/worker_runner.go`, `internal/worker/runner/host_workspace.go` — host
  workspace + setter injection (host mode only).
- `internal/git/cli.go`, `internal/git/adapter.go` — `SetExecutableMode`, strict path validation,
  mode-preserving staging in both commit paths, `ExecutableModeSetter`.
- Tests: `internal/session/git_chmod_test.go`, `internal/git/cli_exec_mode_test.go` (Tier 1) and
  `internal/git/cli_exec_mode_integration_test.go` (`//go:build integration`, Tier 2).

Out of scope: container-mode wiring (a container filesystem cannot reach host Git), `.git/` access
from the Agent, changes to suspended Stage 7 Track A IM types, and any file outside the list above.

## Requirements

### R1 — Registration and gating

- The tool is mounted as `sofa_git_chmod` **only** when all hold:
  1. the session is a Work session (`session_role` is not `qc`);
  2. the host platform is Windows (`runtime.GOOS == "windows"`, overridable through an injected
     `HostOS func() string` for deterministic unit tests);
  3. a host workspace directory is configured (worker runner supplies it only in `HostMode`);
  4. an `ExecutableModeSetter` is wired.
- In a read-only QC session the tool is never mounted, and the handler independently rejects the call
  if invoked anyway (defence in depth).
- Arguments: `paths []string` (required, `minItems: 1`) and `executable bool` default `true`
  (decoded as `*bool` so an absent field means executable).

### R2 — Path fence

Every path must:

- be non-empty, contain no NUL and no backslash (only `/` separators);
- be workspace-relative (no leading `/`, no drive prefix, no `:` at all — Windows stream names);
- have no empty, `.` or `..` segment and already be canonical (`path.Clean(raw) == raw`);
- contain no `.git` segment, case-insensitively (so `.git/config` and `pkg/.git/config` both fail);
- resolve to an existing regular file inside the workspace whose `Lstat` is not a symlink and whose
  `EvalSymlinks` target stays within the resolved workspace root;
- satisfy `writable_paths` (`nil` allows all, explicit empty forbids all, otherwise a glob match).

Rejected paths never reach Git: validation happens before any `git` subprocess.

### R3 — Host Git execution

`SetExecutableMode(ctx, workspaceDir, paths, executable)`:

1. re-validates and de-duplicates the paths with the same strict rules;
2. stages them with `git add -- <paths>`;
3. records the mode with `git update-index --chmod=+x|-x -- <paths>`, so Git materializes `100755`
   (or `100644`) even when the host filesystem has no executable bit.

Both `CommitQCBoundary` and `CommitAllAndPush` replace `git add -A` with a mode-preserving stage: they
read the index's `100755` paths first, run `add -A`, then re-apply `--chmod=+x` to those paths that are
still tracked, so `git ls-tree HEAD` keeps `100755` after a boundary or checkpoint commit.

## Acceptance Scenarios

1. **Windows Work session records +x** — the tool mounts, is called with
   `{"paths":["scripts/run.sh"]}`, and the host Git index records `100755`.
2. **Explicit non-executable** — `{"paths":["scripts/run.sh"],"executable":false}` records `100644`.
3. **QC session** — the tool is not mounted and a direct invocation is rejected.
4. **Non-Windows host** — the tool is not mounted (`linux`, `darwin`).
5. **Fenced paths** — `../escape.sh`, `/etc/passwd`, `C:/Windows/system32/calc.exe`, `.git/config`,
   `pkg/.git/config`, `scripts\run.sh`, `./scripts/run.sh`, `scripts/../run.sh`, `scripts//run.sh`,
   `a/../../b`, empty string, a symlink, a directory, and a missing file are all rejected with no Git
   call.
6. **`writable_paths`** — a path outside the configured globs is rejected; an explicitly empty list
   rejects every path.
7. **Mode preservation** — after `CommitQCBoundary` and `CommitAllAndPush`,
   `git ls-tree HEAD` still reports `100755` for the recorded path (Tier 2 real-Git test).
8. **Unknown argument** — a JSON object with an unknown field is rejected instead of silently
   ignored.

## Verification

- `go build ./...`
- `go test ./internal/git/... ./internal/session/... ./internal/worker/runner/... -count=1`
- `go test -tags integration ./internal/git/ -run 'ExecutableMode|CommitsPreserve' -count=1`
- `go run ./scripts/check-go-quality.go`
