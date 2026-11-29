# Contract: `HostEngine` and `DispatchEngine` (`internal/sandbox/runtime`)

## Invariants

- The `Engine` interface (`DetectPlatform`, `Exec`, `RunGatekeepers`) is unchanged.
- `sandboxspec.HostRuntime == "host"` is the only signal that selects host execution for gatekeepers.
- No new container/network requirement is introduced for host execution.

## `HostEngineOptions`

| Field | Type | Default |
| --- | --- | --- |
| `GitAdapter` | `git.Adapter` | nil (clean-tree gatekeepers error) |
| `BaseEnv` | `func() []string` | `os.Environ` |
| `DefaultTimeout` | `time.Duration` | `0` |

## `HostEngine.DetectPlatform(ctx) (Platform, error)`

Returns `Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}` after `Validate()`.

## `HostEngine.Exec(ctx, containerName, workDir, command, env, stdin) (ExecResult, error)`

- `ctx == nil` → `context.Background()`.
- `containerName` ignored.
- Empty `command` → error (`host engine requires a non-empty command`).
- `workDir` MUST be an absolute host directory.
- Entries of `env` (`KEY=VALUE`) are merged over `SanitizeHostBaseEnv(BaseEnv())`; an overlay key replaces the
  base entry case-insensitively; overlay keys are applied in sorted order for determinism.
- `stdin` piped when non-nil.
- Non-zero exit → `(ExecResult, nil)`. Caller cancellation → `(ExecResult, ctx.Err())`. Spawn failure →
  `(ExecResult, error)`.
- `DefaultTimeout` applies only when `ctx` has no deadline.

## `HostEngine.RunGatekeepers(ctx, spec, gatekeepers) (*GatekeeperFailure, error)`

Mirrors `PodmanEngine.RunGatekeepers` exactly:

1. nil `ctx` → `context.Background()`.
2. Zero gatekeepers → `(nil, nil)` before validation.
3. `spec.Sandbox.Validate()`; non-empty `spec.HostWorkspaceDir`.
4. Per gatekeeper: non-empty `Command`; `time.ParseDuration(gk.Timeout)` and `> 0`.
5. `ResolveHostWorkingDir(spec.HostWorkspaceDir, gk.WorkingDir)` (default `.`), rejecting `\`, absolute paths,
   drive prefixes, and `..` escapes.
6. `RelocateBundleCommandArgsForHost(gk.Command, spec.BundleDir, spec.HostWorkspaceDir)`.
7. `RequireCleanTree` → `captureWorkspaceSnapshot` before, `reconcileAndRestore` + `cleanup` after (existing
   helpers reused verbatim).
8. `ExpectExitCode` mismatch → failure. `context.DeadlineExceeded` from the per-gatekeeper timeout while the
   parent ctx is live → `TimedOut: true`.
9. Parent cancellation → `(nil, ctx.Err())` after restore.
10. Spawn failure with a negative exit code → `(nil, wrapped error)` after restore.
11. Failure payload: `GatekeeperFailure{Name, Command, ExitCode, ExpectedExitCode, TimedOut, DirtyFiles,
    Stdout, Stderr}` with a nil returned error.
12. Success → `(nil, nil)`.

`HostOS` is informational and not used for dispatch.

## `ResolveHostWorkingDir(hostWorkspaceDir, value string) (string, error)`

Rejects empty `hostWorkspaceDir`, backslashes, absolute paths, drive prefixes, `..` escapes. Empty `value` →
`hostWorkspaceDir`. Else `filepath.Join(hostWorkspaceDir, filepath.FromSlash(cleaned))`.

## `RelocateBundleCommandArgsForHost(args []string, bundleDir, hostWorkspaceDir string) []string`

Same candidate predicate as `RelocateBundleCommandArgs` (relative, no `\`, no drive prefix, no `..`, cleaned
starts with `config/` or `modules/`, exists under `bundleDir`, absent under `hostWorkspaceDir`), rewriting to
`filepath.Join(bundleDir, filepath.FromSlash(rel))`.

`RelocateBundleCommandArgs` behavior is unchanged: `/.sofa/bundle/<rel>`.

## `DispatchEngineOptions` / `DispatchEngine`

| Method | Policy |
| --- | --- |
| `DetectPlatform` | host platform (`Host.DetectPlatform`) |
| `Exec` | `strings.TrimSpace(containerName) == ""` → host; else container |
| `RunGatekeepers` | `spec.Sandbox.Runtime == sandboxspec.HostRuntime` → host; else container |

- `NewDispatchEngine` defaults nil `Host`/`Container`.
- Container path is byte-identical to calling `PodmanEngine` directly.
