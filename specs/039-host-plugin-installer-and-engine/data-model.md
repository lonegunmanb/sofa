# Data Model: `039-host-plugin-installer-and-engine`

No persisted schema changes (no HCL blocks, no state files). All entities below are Go values in
`internal/`.

## `installer.Platform`

| Field | Type | Rules |
| --- | --- | --- |
| `OS` | `string` | MUST be `linux`, `darwin`, or `windows`. |
| `Arch` | `string` | MUST be `amd64` or `arm64`. |

- `Key() string` → `<OS>_<Arch>` (unchanged).
- `Validate() error` → nil for the six supported combinations; error text names the allowed values
  (`linux`, `darwin`, `windows` / `amd64`, `arm64`).

## `installer.PreparedPlugin`

| Field | Type | Rules |
| --- | --- | --- |
| `Name` | `string` | Plugin name (`copilot`, `antigravity`, …). |
| `HostDir` | `string` | Absolute directory containing the entrypoint. |
| `HostPath` | `string` | **NEW.** Absolute, `filepath.Clean`ed path of the resolved entrypoint (`…/sofa-harness-<name>` or `.exe`/`.cmd` on Windows). Regular file; never a symlink. |
| `ContainerPath` | `string` | `"/.sofa/harness/" + filepath.Base(HostPath)`. |

Invariants:

- `HostPath` is always inside `HostDir` and always `filepath.IsAbs`.
- Non-Windows entrypoints are `0755`; Windows entrypoints are not chmod-ed.
- Windows candidate order: `sofa-harness-<name>.exe`, then `.cmd`, then bare name.
- Non-Windows candidate: bare name only.
- The same candidate list governs local resolution, verified cache hits, and fresh remote extraction.

## `runtime.SanitizeHostBaseEnv(environ []string) []string`

Pure function. Keeps order; drops any entry whose key matches the strip list case-insensitively.

| Dropped key | Note |
| --- | --- |
| `APP_API_TOKEN` | API credential. |
| `SOFA_API_TOKEN` | API credential. |
| `SOFA_HARNESS_PLUGIN` | Plugin selector. |
| `PLUGIN_*` | Any key with the `PLUGIN_` prefix. |
| `GIT_DIR` | Git repo redirection. |
| `GIT_WORK_TREE` | Git repo redirection. |
| `GIT_INDEX_FILE` | Git index redirection. |
| `GIT_TERMINAL_PROMPT` | Git terminal prompt. |

Never dropped: `PATH`, `SYSTEMROOT`, `USERPROFILE`, `HOME`. Entries without `=` are preserved. `nil` input
yields an empty non-nil slice.

## `runtime.OpenerOptions` (unchanged) and `NewHostSubprocessOpener`

`NewHostSubprocessOpener(binPath, workDir string, baseEnv []string, opts OpenerOptions) (*GRPCClientOpener, error)`

- Rejects empty `binPath`.
- `exec.Command(binPath)`; `cmd.Dir = workDir` when non-empty; `cmd.Env = SanitizeHostBaseEnv(baseEnv)`
  (`baseEnv == nil` → sanitized `os.Environ()`).
- `baseClientConfig(opts)` with `SkipHostEnv: true`, `AutoMTLS: true`; existing start + ping + dispense.

## `sandboxruntime.HostEngineOptions`

| Field | Type | Default |
| --- | --- | --- |
| `GitAdapter` | `git.Adapter` | required for clean-tree gatekeepers (error if nil and `RequireCleanTree`) |
| `BaseEnv` | `func() []string` | `os.Environ` |
| `DefaultTimeout` | `time.Duration` | `0` (no extra bound) |

## `sandboxruntime.HostEngine`

Implements `Engine` unchanged.

- `DetectPlatform(ctx) (Platform, error)` → `Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}`, after
  `Validate()`.
- `Exec(ctx, containerName, workDir, command, env, stdin) (ExecResult, error)`:
  - ignores `containerName`;
  - merges `env` over `SanitizeHostBaseEnv(BaseEnv())` (case-insensitive key match, deterministic order);
  - runs in `workDir` (must be an absolute host path);
  - returns stdout/stderr/exit code; non-zero exit → `(result, nil)`.
- `RunGatekeepers(ctx, spec, gatekeepers) (*GatekeeperFailure, error)`: Podman-parity semantics (see
  `research.md`), with `cwd = ResolveHostWorkingDir(spec.HostWorkspaceDir, gk.WorkingDir)` (default `.`),
  `RelocateBundleCommandArgsForHost`, `ExpectExitCode`, per-gatekeeper `Timeout`, `RequireCleanTree`
  snapshot/restore through the existing `captureWorkspaceSnapshot`/`reconcileAndRestore`.

## `sandboxruntime.ResolveHostWorkingDir(hostWorkspaceDir, value string) (string, error)`

Rejects: empty `hostWorkspaceDir`, `\` separators, absolute paths, drive prefixes (`C:`), `..` escapes outside
the workspace. Empty `value` → `hostWorkspaceDir`. Otherwise
`filepath.Join(hostWorkspaceDir, filepath.FromSlash(cleaned))`.

## `sandboxruntime.RelocateBundleCommandArgsForHost(args []string, bundleDir, hostWorkspaceDir string) []string`

Same selection predicate as `RelocateBundleCommandArgs`; rewrite is
`filepath.Join(bundleDir, filepath.FromSlash(rel))` instead of `/.sofa/bundle/<rel>`.

## `sandboxruntime.DispatchEngineOptions` / `DispatchEngine`

| Field | Type |
| --- | --- |
| `Host` | `*HostEngine` |
| `Container` | `*PodmanEngine` |

- `DetectPlatform` → `Host.DetectPlatform` (host policy: host-only development never requires a container
  runtime).
- `Exec` → `Host` when `strings.TrimSpace(containerName) == ""`, else `Container`.
- `RunGatekeepers` → `Host` when `spec.Sandbox.Runtime == sandboxspec.HostRuntime`, else `Container`.
- Nil sub-engines are defaulted in `NewDispatchEngine`.

## `toolruntime.CompilerOptions` (unchanged fields) and Windows naming

`TargetOS == "windows"` ⇒

- compiled binary file name `tool.exe` (already implemented);
- `CompiledTool.ContainerPath == "/.sofa/tools/<toolID>.exe"` (**new**);
- `StageToolsDir` destination `<destToolsDir>/<toolID>.exe` (**new**).

## `toolruntime.ExecutorOptions` (appended)

| Field | Type | Meaning |
| --- | --- | --- |
| `HostMode` | `bool` | Resolve tools on the host (no container exec). |
| `HostToolsDir` | `string` | Absolute host directory containing staged `<toolID>[.exe]`. |

Host-mode `go_tool`: command `<HostToolsDir>/<toolID>[.exe]`, workdir `WorkspaceDir`, env = sanitized host base
env + static env + `env_refs` (redaction unchanged).
Host-mode `external_tool`: workdir `ResolveHostWorkingDir(WorkspaceDir, Spec.WorkingDir)`, program relocated via
`RelocateBundleCommandArgsForHost`.
