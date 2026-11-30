# Contracts: isolated trusted-repo workspace

Blueprint: `docs/stage5/044-container-nesting-trusted-repo-and-runner.md` §3.1–§3.3.

Two narrow interfaces carry the whole slice. Neither widens an existing one: `git.Adapter` and
`sandboxruntime.Engine` are unchanged.

## 1. `internal/git` — `*CLIAdapter` methods

Each is declared as a method on the concrete `*CLIAdapter`. Consumers depend on their own narrow interface
(`runner.nestingRepoGit`), never on `git.Adapter`.

```go
// CloneLocalIsolated performs `git clone --no-local --no-hardlinks <fileURL> <dstDir>`
// preserving the FULL current-branch history, then applies isolatedRepoInitCommands()
// (incl. core.autocrlf=false).
//
// Postconditions:
//   - dstDir/.git is not shallow;
//   - dstDir/.git/objects contains no info/alternates file;
//   - no object file in dstDir/.git/objects shares an inode with srcRepoDir/.git/objects.
//
// The check is fail-closed: a clone that cannot prove independence is rejected and removed.
// Cleanup only applies to a destination this call created; a pre-existing caller directory is
// left untouched. The primary error is preserved and any cleanup error is joined to it.
func (a *CLIAdapter) CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) error

// SyncWorktreeFiles mirrors srcWorktree into dstWorktree exactly:
//   - new and modified regular files are copied, executable bits preserved;
//   - files and directories present in dstWorktree but absent from srcWorktree are deleted;
//   - top-level `.git` and `.sofa` are never mirrored or deleted;
//   - destination entry types are reconciled before descending (reconcileDestinationEntry):
//     an existing destination symlink or file is unlinked instead of followed, so a tracked
//     `alias -> .git` can never redirect writes into excluded metadata, and file<->directory<->
//     symlink transitions succeed in both directions;
//   - source symlinks are recreated as links; a target that escapes the source worktree (or is
//     unresolvable) is an error naming the link before any destination mutation of that path;
//     a contained ABSOLUTE target is rebased to the equivalent relative link so the link still
//     resolves inside a container mount;
//   - both trees are opened as os.Root handles, so no path outside either root is touched.
func (a *CLIAdapter) SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error

// FastForwardWorktree advances repoDir to srcRepoDir's current HEAD using
// `git fetch --no-tags <fileURL> HEAD`, `git reset --hard FETCH_HEAD`, `git clean -fd`.
func (a *CLIAdapter) FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error

// ResetHardClean discards all working-tree and untracked changes in repoDir
// (`git reset --hard` + `git clean -fd`; tracked and untracked-but-not-ignored files only).
func (a *CLIAdapter) ResetHardClean(ctx context.Context, repoDir string) error
```

Error contract: every failure wraps the underlying git/filesystem error and is returned as-is; callers must treat any
error as "this copy is untrustworthy" and rebuild it.

## 2. `internal/worker/runner` — nesting router

```go
// nestingRepoGit is the narrow slice of the git adapter the nesting router needs.
type nestingRepoGit interface {
    CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) error
    SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error
    FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error
    ResetHardClean(ctx context.Context, repoDir string) error
    // EnsureSofaExclude makes the copy ignore /.sofa/ so `git clean -fd` cannot delete it.
    // Pre-existing Stage-4 helper (internal/git/host_workspace.go) — reused, not introduced by 044.
    EnsureSofaExclude(ctx context.Context, repoDir string) error
}

// SessionLaunchRequest gains one field; it is the only new exported API of this slice.
type SessionLaunchRequest struct {
    // ...existing fields...
    NestingStorageVolume string
}
```

### Directory contract (nesting active)

| Directory | Owner | Container-visible | Content |
| --- | --- | --- | --- |
| `<execRoot>/trusted-repo` | host only | **never** | Authoritative history; all `StatusPaths` / `RevertPaths` / `SaveCheckpoint` / publish calls target it. |
| `<execRoot>/work-workspace` | Work containers | yes, as `/workspace` | Disposable `CloneLocalIsolated` of the trusted repo; shared with the 043 sidecar; rebuilt on corruption. |
| `<execRoot>/qc-workspace-r<n>` | gatekeepers + QC session | yes | Per-round clean copy + uncommitted Work deltas; removed when the round ends. A failed removal is **not** discarded: it is emitted as `EventSessionWarning` and joined into the node error (`remove QC round workspace %q: ...`), which the daemon reports as `err_message`. |

When nesting is **inactive** none of these exist: the single `<execRoot>/workspace` is used for every phase, no volume is
created, and no clone or sync call is made.

Every isolated clone (initial `work-workspace`, each rebuild, each `qc-workspace-r<n>`) receives `.git/info/exclude`
entries for `.sofa` via `EnsureSofaExclude`. Without them `git clean -fd` inside the copy deletes `.sofa/artifacts`
and `.sofa/imports`.

When nesting is active and the Work sandbox is a **host** sandbox (reachable when only the QC sandbox sets
`container_nesting`), the host `.sofa/artifacts` and `.sofa/imports` roots are placed under `work-workspace`, not under
`trusted-repo`, so the workdir-relative paths host prompts and host tooling use still resolve.

### Volume contract

| Property | Guarantee |
| --- | --- |
| Name | `sofa-work-store-` + `hex(sha256(RunID \x00 NodeAddr \x00 Epoch))[:12]` — identical for every Work attempt of one node attempt, so rework rounds reuse image storage. |
| Created by | `VolumeManager.CreateVolume` on the node-level `SandboxEngine`, only when `workSandbox.ContainerNesting != nil`. |
| Removed by | Exactly one top-level `defer` under `context.WithTimeout(context.Background(), 10*time.Second)`, on success, failure, timeout and interrupt. |
| Work attempts | `SessionLaunchRequest.NestingStorageVolume` = the name. |
| Gatekeepers | `GatekeeperRunSpec.NestingStorageVolume` is explicitly `""`. |
| QC sessions | `SessionMountLayout.NestingStorageVolume` is explicitly `""`. |
| Production engine | `*sandboxruntime.DispatchEngine` (wired by `cmd`/`internal/cli`) forwards `CreateVolume`/`RemoveVolume` to its container sub-engine, so it satisfies `VolumeManager` without widening `sandboxruntime.Engine`. |
| Engine without `VolumeManager` | Fail closed with `sandbox engine %T cannot own the named volume required by container_nesting`. |
| Removal failure | Joined into the node result error (`errors.Join`) even when `OnEvent` is nil — never silently discarded. |

### Verdict contract

A security verdict is valid only if it was computed from the trusted repo after the work tree was mirrored into it:

1. `SyncWorktreeFiles(work-workspace, trusted-repo)` — must succeed;
2. `StatusPaths(trusted-repo)` then `FindUnauthorizedPaths(status, writablePaths)`;
3. authorized → `SaveCheckpoint` / `CommitAllAndPush` on the trusted repo, then `FastForwardWorktree` (or `Rebuild`) the
   work copy;
4. unauthorized → `RevertPaths` + `ResetToTrusted` (both directories) and fail closed.

No verdict may read `work-workspace/.git`, and no step may consult an LLM output.