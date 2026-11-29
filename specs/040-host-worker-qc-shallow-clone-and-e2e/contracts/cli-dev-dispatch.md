# Contract — CLI `--dev` / `sofa worker` dispatch wiring

Package: `internal/cli`
Files: `internal/cli/server_cmd.go`, `internal/cli/worker_cmd.go`

## Wiring (both commands)

```go
hostEng := sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{
    GitAdapter: gitAdapter,
    BaseEnv:    func() []string { return sandboxruntime.SanitizeHostBaseEnv(os.Environ()) },
})
podmanEng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
    RuntimeBin: runtimeBin,
    GitAdapter: gitAdapter,
})
dispatch := sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{
    Host: hostEng, Container: podmanEng,
})
```

`dispatch` is used for:

1. `WorkerDaemon.Options.SandboxEngine`
2. every per-node `NodeRunnerDepsProvider` sandbox engine (previously podman-only)
3. `ToolExecFactory` (blank container id → `dispatch.Exec` → host)
4. `RunStartDefaults.TargetPlatform`

Session launcher:

```go
SessionLauncher: &runner.DispatchSessionLauncher{
    Host: &runner.HostSessionLauncher{
        Installer: harnessinstaller.NewInstaller(),
        Compiler:  toolruntime.NewCompiler(toolruntime.CompilerOptions{CacheDir: toolCacheDir}),
        ToolCacheDir: toolCacheDir,
        BaseEnv:   func() []string { return sandboxruntime.SanitizeHostBaseEnv(os.Environ()) },
        StartTimeout: 30 * time.Second,
    },
    Container: &runner.ContainerSessionLauncher{
        Installer: harnessinstaller.NewInstaller(),
        ToolCacheDir: toolCacheDir,
        StartTimeout: 30 * time.Second,
    },
}
```

## `detectTargetPlatformBestEffort`

```go
// detectTargetPlatformBestEffort returns the container target platform when the container runtime
// is reachable, and otherwise falls back to the real host platform
// {OS: runtime.GOOS, Arch: normalizeHostArch(runtime.GOARCH)}.
func detectTargetPlatformBestEffort(ctx context.Context, eng *sandboxruntime.PodmanEngine) harnessinstaller.Platform
```

The hard-coded `OS: "linux"` fallback is removed. A host-only plan must not require Podman:
`RunStartDefaults.RequiredArch` is only populated from a successful container detection (or from an
explicit flag), never from the fallback.

## 038 guard preservation

The distributed server (`runDistributedServer`, `!DevMode`) and the non-dev `sofa worker`
(`DevMode: false`) keep rejecting `runtime = "host"` at API, daemon, and worker layers exactly as
`038` shipped. Only the `--dev` path enables host execution.

## Behaviours

| Command | Requirement |
|---------|-------------|
| `sofa server --dev --temp-dir T --runtime-bin podman-not-installed` | starts with no container runtime; host workflows apply end-to-end |
| `sofa worker` with a host-capable plan | parses and executes identically through the dispatch engine |
| mixed `host` work + `podman` QC | work runs on host, QC launches a container (and the reverse) |
| `sofa server` (non-dev) | returns `422 sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode` |

## Frozen error strings

No new user-facing error strings are introduced. 038's existing messages are unchanged:
`sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`.

## Tests

* `internal/cli/server_cmd_test.go`: `detectTargetPlatformBestEffort` returns
  `{OS: "linux"|"windows"|"darwin" (runtime.GOOS), Arch: normalized GOARCH}` when the fake runtime
  bin (`podman-not-installed`) is missing; asserts `OS == runtime.GOOS`.
* `internal/cli/cli_integration_test.go`:
  `TestSofaServerDevHostRuntimeEndToEndIntegration` builds `sofa`, starts
  `sofa server --dev --temp-dir … --runtime-bin podman-not-installed`, applies a host workflow
  against a local bare repo, asserts the artifact is published and `sofa/work/...` is pushed with
  no `.sofa/` path in `git ls-tree -r --name-only sofa/work/...`, then `sofa delete` removes the
  ckpt/work branches.
* The pre-existing Podman E2E test stays untouched and skippable.