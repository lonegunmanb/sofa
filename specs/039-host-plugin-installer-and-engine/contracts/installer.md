# Contract: Harness plugin installer (`internal/harness/installer`)

## `Platform.Validate() error`

- Accepts `OS ∈ {linux, darwin, windows}` and `Arch ∈ {amd64, arm64}`.
- Error text MUST name the allowed values:
  - OS: `linux`, `darwin`, `windows`
  - Arch: `amd64`, `arm64`
- `Key()` remains `OS + "_" + Arch`.

## `PreparedPlugin`

```
type PreparedPlugin struct {
    Name          string
    HostDir       string
    HostPath      string // NEW: absolute, cleaned, regular file
    ContainerPath string
}
```

## Entrypoint candidates

```
Windows:       sofa-harness-<name>.exe, sofa-harness-<name>.cmd, sofa-harness-<name>
Non-Windows:   sofa-harness-<name>
```

Every candidate MUST be `Lstat`-checked and accepted only when it is a regular file (symlinks and directories
are rejected with an error containing `must be a regular file (not a directory or symlink)`).

## `prepareLocalPlugin`

- Bases (in order): `PluginDir`, `SOFA_PLUGIN_DIR`, `<WorkingDir>/.sofa/plugins`,
  `<UserHomeDir>/.sofa/plugins`.
- Per base, two shapes: `<base>/sofa-harness-<name>/<platformKey>/<candidate>` then
  `<base>/sofa-harness-<name>/<candidate>`.
- First acceptable candidate wins; non-Windows candidates are `chmod 0755`; Windows candidates are not
  chmod-ed.
- Returns `HostDir = filepath.Dir(hit)`, `HostPath = hit`,
  `ContainerPath = "/.sofa/harness/" + filepath.Base(hit)`.

## `prepareRemotePlugin`

- Requires a lock entry and `lockedEntry.Assets[platformKey]`.
- Cache dir: `<absCacheRoot>/<hostSegment>/<owner>/<repo>/<version>/<platformKey>`.
- Cache hit: `.verified.sha256` matches the asset SHA **and** an acceptable candidate (same list/order) exists as
  a regular non-symlink file. On hit, return `HostPath` = resolved candidate and
  `ContainerPath = "/.sofa/harness/" + filepath.Base(HostPath)`; non-Windows hits are chmod-ed `0755`.
- Cache miss: download, verify SHA, safe-extract, then require an acceptable candidate in the staging dir
  (same list/order), write `.verified.sha256`, atomically rename. `.exe`/`.cmd`-only archives MUST verify and
  install.
- Symlinked entries anywhere in the resolved path invalidate the hit / fail extraction.

## Errors

- Missing entrypoint in every base → error naming the plugin and the searched bases (existing text preserved).
- Missing asset for the platform key → existing error text preserved.
