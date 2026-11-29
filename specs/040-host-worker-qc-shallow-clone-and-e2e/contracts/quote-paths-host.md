# Contract — Host-mode `QuotePaths` verification

Package: `internal/tool/runtime`
Files: `internal/tool/runtime/executor.go`, `internal/tool/runtime/executor_test.go`

## API delta

```go
type ExecutorOptions struct {
    // ... existing fields unchanged ...
    HostMode     bool
    HostToolsDir string
    // SkillDirs is the set of absolute host directories that may contain skills (the bundle
    // skill dirs plus any absolute <StageRootDir>/dir-NN staged by disabled_skills handling).
    // Only consulted when HostMode is true; absolute alias paths contained in one of these
    // directories are accepted by QuotePaths verification.
    SkillDirs []string
}

func (e *Executor) resolveQuoteRootAndRel(rawPath string) (rootDir, relPath string, err error)
```

`resolveQuoteRootAndRel` keeps its unexported signature; only its `HostMode` behaviour changes.

## Host-mode resolution table (`HostMode == true`)

| Input | Result |
|-------|--------|
| `<WorkspaceDir>/...` (absolute, contained) | `root = WorkspaceDir`, `rel` = contained relative path |
| absolute path contained in `BundleDir` | `root = BundleDir`, `rel` = contained relative path |
| absolute path contained in a `SkillDirs` entry | `root = that skill dir`, `rel` = contained relative path |
| absolute path anywhere else | **rejected** |
| `.sofa/imports/<rel>` | `root = ImportsDir`, `rel = <rel>` |
| `.sofa/artifacts/<rel>` | `root = WorkspaceDir`, `rel = .sofa/artifacts/<rel>` |
| `config/…`, `modules/…`, `external_skills/…`, any other relative path | `root = WorkspaceDir`, `rel` as given |
| `..`, `../x`, `.git/...`, absolute with `..` | **rejected** |

**Design note (documented decision):** `.sofa/artifacts/<rel>` is resolved as a
*workspace-relative* path, i.e. to `<WorkspaceDir>/.sofa/artifacts/<rel>`. In the host layout
`artifactsDir` is exactly `<workspaceDir>/.sofa/artifacts`, so an extra `ExecutorOptions` field
would introduce a second source of truth for the same directory. `ImportsDir` remains an explicit
option because the host layout also equals `<workspace>/.sofa/imports`, but keeping the option
preserves the container-mode call sites unchanged.

## Container-mode resolution table (`HostMode == false`) — UNCHANGED

| Input | Result |
|-------|--------|
| `/.sofa/imports/<rel>` | `root = ImportsDir` |
| `/.sofa/bundle/<rel>` | `root = BundleDir` |
| `/workspace/<rel>` | `root = WorkspaceDir` |
| other absolute path | `quote path "<p>" is outside /workspace, /.sofa/imports, and /.sofa/bundle` |
| relative path | `root = WorkspaceDir` |

`SkillDirs` is ignored when `HostMode == false`, so container-mode tests are byte-identical.

## Frozen error strings (host mode only)

| Situation | Error |
|-----------|-------|
| absolute path not contained in any host root | `quote path "<p>" is not inside the host bundle or a host skill directory` |
| container-only prefix used in host mode | `quote path "<p>" uses a container path, which is invalid in host mode` |

The container-shaped prefixes that are meaningless on the host are `/workspace/`, `/.sofa/imports/`,
and `/.sofa/bundle/`. Any absolute input under those prefixes in host mode yields the
"container path" error.

## Shared rejections (both modes, unchanged)

* `\` separator → `quote path "<p>" must use '/' separators`
* empty → `quote path must not be empty`
* `.`/empty/`..`-prefixed/absolute relative candidate → `invalid quote relative path "<p>"`
* `.git` or `..` segment → `quote path "<p>" references forbidden segment "<seg>"`

Symlinks and directories are rejected later by `verifySingleQuote` via `os.Root.Lstat`, unchanged.