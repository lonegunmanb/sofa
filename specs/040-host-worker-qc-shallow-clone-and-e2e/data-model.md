# Data Model — 040 Host workspace & QC isolation

## 1. Host workspace layout

For a host phase the phase root is the existing `execRoot` (`<TempRoot>/<attempt>`); the workspace
is the same `execRoot/workspace` directory that `PrepareWorkspace` populated. Host-only additions:

```
<workspaceDir>/                     # git working tree (host absolute path)
  .git/info/exclude                 # contains the standalone line "/.sofa/"
  .sofa/artifacts/<rel>             # 0700 dir; worker artifact root (== workerspec.HostArtifactsRoot)
  .sofa/imports/<rel>               # 0700 dir; imported artifact root (== workerspec.HostImportsRoot)
```

Container mode keeps the frozen layout (`/.sofa/artifacts`, `/.sofa/imports`,
`/.sofa/session-store`, `DefaultContainerWorkingDir`) and the out-of-workspace `execRoot/artifacts`
`execRoot/imports` directories.

## 2. Session configuration per phase

| Field | Host phase | Container phase |
|-------|-----------|-----------------|
| `MountLayout.WorkingDir` | *(unused; `HostWorkspaceDir` is authoritative)* | `DefaultContainerWorkingDir` |
| `MountLayout.HostWorkspaceDir` | `<workspaceDir>` (absolute) | `<workspaceDir>` |
| `MountLayout.ImportsDir` | `<workspaceDir>/.sofa/imports` | `<execRoot>/imports` |
| `MountLayout.ArtifactsDir` | `<workspaceDir>/.sofa/artifacts` | `<execRoot>/artifacts` |
| `SessionConfig.WorkingDirectory` | `<workspaceDir>` (absolute) | `DefaultContainerWorkingDir` |
| `SessionConfig.SessionStoreDirectory` | `<workStoreDir>` / `<qcStoreDir>` (absolute) | `/.sofa/session-store` |
| `MountLayout.SessionStoreDir` | same absolute host dir | `/.sofa/session-store` |
| `MountLayout.ToolsDir` | `<workToolsDir>` / `<qcToolsDir>` (host dir) | `/.sofa/tools` |

`artifactsDir` / `importsDir` passed to `ckptMgr.SaveCheckpoint` are the same values as
`MountLayout.{Artifacts,Imports}Dir` for the phase.

## 3. Per-phase platform

```go
type Platform = harnessinstaller.Platform // {OS, Arch}
```

* host phase → `hostPlatform()` = `{OS: runtime.GOOS, Arch: normalizeArch(runtime.GOARCH)}`,
  validated by `Platform.Validate()`. `normalizeArch` maps `arm64`→`arm64`, `amd64`→`amd64`,
  `386`→`386`, `arm`→`arm`; anything else falls back to `amd64` (mirrors
  `detectTargetPlatformBestEffort`).
* container phase → `(*WorkerRunner).resolveTargetPlatform(ctx)` (unchanged).

## 4. Error taxonomy (frozen strings)

### `internal/git/host_workspace.go`

| Code | String |
|------|--------|
| exclude symlink | `sofa exclude: %s %q must not be a symlink` (`%s` ∈ `".git"`, `".git/info"`, `".git/info/exclude"`) |
| clone destination | `git shallow clone: destination %q must not exist or must be empty` |
| clone not shallow | `git shallow clone: %q is not a shallow clone (missing .git/shallow); --depth=1 was not honoured` |
| sync symlink | `git worktree sync: source path %q is a symlink` |
| sync escape | `git worktree sync: path %q escapes the workspace` |
| source missing | `git worktree sync: source workspace %q does not exist` |

### `internal/tool/runtime/executor.go` (host mode only)

| Code | String |
|------|--------|
| absolute outside roots | `quote path %q is not inside the host bundle or a host skill directory` |
| container prefix in host mode | `quote path %q uses a container path, which is invalid in host mode` |

Container-mode strings are unchanged.

### `internal/worker/runner`

| Code | String |
|------|--------|
| non-host adapter | `worker runner: host sandbox requires a git adapter with host workspace support` |
| QC tamper (clone) | `worker runner: qc workspace tampered during read-only QC round %d: %s` |
| QC tamper (published Work state) | `worker runner: qc mutated the work workspace during read-only QC round %d: %s: %s` |
| unknown runtime dispatch | `worker runner: cannot launch %s session for unsupported sandbox runtime %q` |
| missing sub-launcher | `worker runner: no session launcher configured for sandbox runtime %q` |

## 5. QC isolation structures

```go
// internal/worker/runner/host_qc.go
type hostQCWorkspace struct {
    Round          int
    WorkspaceDir   string // <execRoot>/qc-workspace-r<n>
    ImportsDir     string // <WorkspaceDir>/.sofa/imports
    ArtifactsDir   string // <WorkspaceDir>/.sofa/artifacts
    Snapshot       *hostWorkspaceSnapshot // clone baseline, captured before any gatekeeper
    SourceBaseline *hostQCSourceBaseline  // published Work state, captured before the clone
}

type hostQCSourceRoot struct {
    Label    string // "workspace" | "artifacts" | "imports" (fixed order)
    Dir      string
    Snapshot *hostWorkspaceSnapshot
}

type hostQCSourceBaseline struct{ Roots []hostQCSourceRoot }

// hostWorkspaceSnapshot is a deterministic digest of one directory tree.
type hostWorkspaceSnapshot struct{ Entries map[string]hostSnapshotEntry }

type hostSnapshotKind uint8 // hostEntryFile | hostEntryDir | hostEntrySymlink | hostEntryOther

type hostSnapshotEntry struct {
    Kind   hostSnapshotKind
    SHA256 string      // files: content digest; symlinks: digest of the link target string
    Target string      // symlinks: raw link target
    Mode   os.FileMode // permission bits (Perm) for files/dirs/others
}
```

### Snapshot rules

1. `filepath.WalkDir` the root; keys are POSIX `/` relative paths.
2. Only the **root** `.git` directory is skipped. A nested `.git` (for example
   `.sofa/artifacts/pkg/.git`) is snapshotted like any other directory.
3. Regular file → `hostEntryFile`, `SHA256(content)`, `Perm()`.
   Directory → `hostEntryDir`, `Perm()` (so creation/deletion and `chmod` are visible).
   Symlink → `hostEntrySymlink`, raw target string + its digest; never dereferenced.
   Anything else (fifo, socket, device) → `hostEntryOther`, `Perm()`.
4. `firstHostSnapshotOffender(before, after)` collects added, removed and modified keys and returns
   the lexicographically smallest one, so reports are deterministic.
5. The clone baseline reports
   `worker runner: qc workspace tampered during read-only QC round %d: %s`.
   The Work-state baseline reports
   `worker runner: qc mutated the work workspace during read-only QC round %d: %s: %s`
   with the root label first and the relative path second.

### Why two baselines

`git clone` checks tracked symlinks out verbatim, and a host QC clone is a sibling of the main
workspace under `<execRoot>` (`qc-workspace-r<n>` vs `workspace`), so a link such as
`../workspace/allowed/feature.txt` resolves back into the published workspace. The clone snapshot
records only the link *target*, which does not change, so clone verification alone cannot see a
write performed through it. The Work-state baseline closes that hole: `verifySourceUnchanged`
re-snapshots the workspace and the artifact/import source directories and fails the round before
any checkpoint or publication.

### Clone naming

`filepath.Join(execRoot, fmt.Sprintf("qc-workspace-r%d", round))` — the integration test asserts
`.git/shallow` inside exactly this directory.

## 6. `SyncWorktreeChanges` copy semantics

1. `StatusPaths(ctx, srcDir)` → `[]ChangedPath{Path, OldPath, Untracked}`.
2. Skip any path whose first `/`-segment is `.git` or `.sofa`.
3. For a plain changed/untracked path: if `<src>/<p>` exists and is a regular file → copy content to
   `<dest>/<p>` (create parents `0755`), then `os.Chmod(<dest>/<p>, srcMode.Perm())`.
4. If it does not exist (deleted): remove `<dest>/<p>` via `os.Root` containment and prune empty
   parents.
5. Renames apply step 4 for `OldPath` then step 3 for `Path`.
6. Directories reported by `status -uall` never occur for untracked files (`-uall` lists files), but
   a directory source path is copied non-recursively only if it is a regular file, otherwise the
   error `git worktree sync: path %q escapes the workspace` / symlink error applies.

`.sofa` is never copied, and `.git` is never copied.

## 7. Backward compatibility

`git.FindUnauthorizedPaths` keeps its exact signature and semantics
(`FindUnauthorizedPathsWithForbidden(changed, globs, nil)`). `git.Adapter` is unchanged.
`ExecutorOptions` only gains an optional `SkillDirs` field. `sessionSkillsInput` only gains an
optional `HostMode` field. `WorkerRunnerDeps` keeps its field set.