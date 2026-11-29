# Contract — Host session launcher & per-sandbox dispatch

Package: `internal/worker/runner`
File: `internal/worker/runner/host_launcher.go` (new)

## API

```go
// HostSessionLauncher starts a harness plugin as a host subprocess and stages go_tools into a host
// directory. It implements SessionLauncher.
type HostSessionLauncher struct {
    Installer      *harnessinstaller.Installer
    Compiler       *toolruntime.Compiler
    ToolCacheDir   string
    BaseEnv        func() []string
    StartTimeout   time.Duration
}

func (l *HostSessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error)

// DispatchSessionLauncher routes a launch to the host or container launcher based on
// req.Sandbox.Runtime.
type DispatchSessionLauncher struct {
    Host      SessionLauncher
    Container SessionLauncher
}

func (d *DispatchSessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error)

// hostPlatform returns the validated platform of the current process.
func hostPlatform() (harnessinstaller.Platform, error)

// normalizeHostArch maps runtime.GOARCH to a golang.org/x/sys-friendly arch, defaulting to amd64.
func normalizeHostArch(arch string) string
```

`hostSessionHandle` implements `SessionHandle`:

```go
type hostSessionHandle struct {
    opener *harnessruntime.GRPCClientOpener
    client *harnessruntime.GRPCClientOpener // same pointer; kept for clarity
}

func (h *hostSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *hostSessionHandle) ContainerID() string           { return "" }
func (h *hostSessionHandle) Close() error                  { return h.opener.Close() }
```

## `Launch` behaviour (host)

1. `platform, err := hostPlatform()` — fail if invalid.
2. `prepared, err := l.Installer.Prepare(ctx, req.Harness, platform, req.ResolveOpts)`.
3. `compiled, err := l.Compiler.Compile(ctx, req.GoTools, toolruntime.CompileOptions{
       TargetOS: platform.OS, TargetArch: platform.Arch })`.
4. `toolruntime.StageToolsDir(ctx, req.MountLayout.ToolsDir, compiled)` — the host tools dir is an
   absolute host path; `.exe` suffix is applied by `executableSuffix(platform.OS)`.
5. `opener, err := harnessruntime.NewHostSubprocessOpener(prepared.HostPath,
       req.MountLayout.HostWorkspaceDir, l.baseEnv(), harnessruntime.OpenerOptions{
       StartTimeout: l.StartTimeout})`.
6. Return `&hostSessionHandle{opener: opener}`.

`BaseEnv` defaults to `func() []string { return sandboxruntime.SanitizeHostBaseEnv(os.Environ()) }`
when nil. `StartTimeout` defaults to `30 * time.Second` when zero.

## Dispatch behaviour

| `req.Sandbox.Runtime` | Selected launcher |
|-----------------------|-------------------|
| `sandboxspec.HostRuntime` (`"host"`) | `d.Host` |
| anything else (including empty → container default) | `d.Container` |

* A nil `d.Host` when the host branch is taken →
  `worker runner: no session launcher configured for sandbox runtime "host"`.
* A nil `d.Container` when the container branch is taken →
  `worker runner: no session launcher configured for sandbox runtime "<runtime>"`.
* An unknown non-empty runtime (`neq "host"`, `neq "podman"`, …) →
  `worker runner: cannot launch <phase> session for unsupported sandbox runtime "<runtime>"`,
  where `<phase>` is `req.Phase` (`"work"` / `"qc"`).

`DispatchSessionLauncher` must **never** silently fall back from `host` to a container launcher:
that would break the container-free guarantee.

## `WorkerRunner` wiring

* `WorkerRunner.sessionLauncher()` keeps `ContainerSessionLauncher{Installer:
  harnessinstaller.NewInstaller()}` as the default when `WorkerRunnerDeps.SessionLauncher` is nil,
  so every existing container test is unchanged.
* The CLI passes `&runner.DispatchSessionLauncher{Host: &runner.HostSessionLauncher{...},
  Container: &runner.ContainerSessionLauncher{...}}`.
* `toolExecForContainer("")` must be usable in host mode: when the phase sandbox is host the CLI's
  `ToolExecFactory` returns `dispatch.Exec` bound to the blank container id, so host tool execution
  goes through `sandboxruntime.HostEngine.Exec` and the runner never calls `os/exec` directly.

## `hostPlatform`

```go
func hostPlatform() (harnessinstaller.Platform, error) {
    p := harnessinstaller.Platform{OS: runtime.GOOS, Arch: normalizeHostArch(runtime.GOARCH)}
    if err := p.Validate(); err != nil {
        return harnessinstaller.Platform{}, err
    }
    return p, nil
}
```

`normalizeHostArch` table: `amd64`, `arm64`, `386`, `arm` pass through; `riscv64` passes through;
any other value → `amd64` (deterministic, mirrors `detectTargetPlatformBestEffort`).

## Frozen error strings

| Situation | Error |
|-----------|-------|
| nil host launcher | `worker runner: no session launcher configured for sandbox runtime "host"` |
| nil container launcher | `worker runner: no session launcher configured for sandbox runtime "<runtime>"` |
| unknown runtime | `worker runner: cannot launch <phase> session for unsupported sandbox runtime "<runtime>"` |
| host platform invalid | wrapped `harnessinstaller.Platform.Validate` error |

## Prohibitions

* No direct `os/exec` in this file. The plugin process is started by
  `harnessruntime.NewHostSubprocessOpener` (039), and go_tool compilation goes through
  `toolruntime.Compiler`.
* No writes under `plugins/**`; `Installer.Prepare` uses the caller-supplied `ResolveOptions`.