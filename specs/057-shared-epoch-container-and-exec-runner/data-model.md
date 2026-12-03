# Data Model: Single Shared Epoch Node Container

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

## `NodeContainerSpec` (`internal/sandbox/runtime/spec.go`)

| Field | Type | Notes |
|-------|------|-------|
| `Sandbox` | `workerspec.SandboxConfig` | image, runtime, resources, `container_nesting` |
| `HostOS` | `string` | `runtime.GOOS` of the host; decides socket-mount vs TCP |
| `ContainerName` | `string` | deterministic per node/epoch, also the reap target |
| `HostWorkspaceDir` | `string` | host clone mounted at `/workspace` |
| `WritablePaths` | `[]string` | same semantics as `SessionMountLayout.WritablePaths` |
| `BundleDir` | `string` | `/.sofa/bundle:ro` |
| `ImportsDir` | `string` | `/.sofa/imports:ro` |
| `ArtifactsDir` | `string` | `/.sofa/artifacts:rw` |
| `WorkToolsDir` / `QCToolsDir` | `string` | `/.sofa/tools/{work,qc}:ro` |
| `WorkSkillsDir` / `QCSkillsDir` | `string` | `/.sofa/skills/{work,qc}:ro` |
| `WorkSessionStoreDir` / `QCSessionStoreDir` | `string` | `/.sofa/session-store/{work,qc}:rw` |
| `WorkHarnessDir` / `QCHarnessDir` | `string` | `/.sofa/harness/{work,qc}:ro` |
| `PluginSocketDir` | `string` | `<execRoot>/plugin-sock`, mounted at `/.sofa/plugin` (Linux only) |
| `PublishPluginPort` | `bool` | publish `-p 127.0.0.1::19500` (non-Linux) |
| `Entrypoint` | `string` | `/bin/sh` |
| `NestingStorageVolume` | `string` | optional pre-created nesting volume |

Derived: `ContainerPluginDir = "/.sofa/plugin"`, `ContainerPluginPort = 19500`,
`NodeContainerBlockingScript = "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"`.

## `NodeContainerHandle`

| Field | Type | Notes |
|-------|------|-------|
| `ContainerName` | `string` | echoed back for `exec`/reap/stop |
| `HostPluginPort` | `int` | discovered host port on non-Linux (`0` on Linux UDS) |
| `SidecarContainerName` | `string` | optional nesting sidecar owning the network namespace |

## `RoleMounts` on `SessionMountLayout`

`RoleMounts []BindMount` is appended by `buildRunArgs` after `SystemMounts()` and before the
workspace mounts. `StartNodeContainer` fills it with the eight role bind mounts
(`harness/skills/tools/session-store` × `{work,qc}`) exactly in that order.

## `ExecRunnerSpec` (`internal/harness/runtime/exec_runner.go`)

| Field | Type | Notes |
|-------|------|-------|
| `RuntimeBin` | `string` | container runtime binary |
| `HostOS` | `string` | translation mode |
| `ContainerName` | `string` | exec target; also `Runner.ID()` |
| `Entrypoint` | `string` | e.g. `/.sofa/harness/work/sofa-harness-copilot` |
| `WorkingDir` | `string` | optional `exec -w` |
| `PluginSocketDir` | `string` | host dir backing `/.sofa/plugin` |
| `HostPluginPort` | `int` | discovered port on non-Linux |

`ExecClientConfig(spec, opts)` produces a `plugin.ClientConfig` derived from
`baseClientConfig` with `Cmd`/`RunnerFunc` replaced by the exec runner factory.

## `NodeContainerTarget` (worker runner → session launcher)

| Field | Type | Notes |
|-------|------|-------|
| `ContainerName` | `string` | shared epoch container |
| `HostOS` | `string` | passed through to `ExecRunnerSpec` |
| `PluginSocketDir` | `string` | `<execRoot>/plugin-sock` |
| `HostPluginPort` | `int` | from the handle |
| `RuntimeBin` | `string` | from the sandbox runtime |

## Container-private state (not modelled on the host)

| Path in container | Purpose | Lifecycle |
|-------------------|---------|-----------|
| `/tmp`, `GOCACHE`, `/go/pkg/mod`, `/root/.cache` | toolchain caches | survive all rounds within one epoch |
| `/.sofa/plugin/<sock>` | per-round go-plugin socket | created per round, reused directory |

## Tamper snapshot model

`containerQCGuard` = ordered, deduplicated list of guarded roots:

1. `<workWorkspaceDir>` (reported as `workspace`)
2. `<artifactsDir>` (reported as `artifacts`)
3. `<importsDir>` (reported as `imports`)

Baseline: `map[root]hostWorkspaceSnapshot` produced by `snapshotHostWorkspace` (SHA-256,
mode bits, symlink target per relative path). Verification: `verifyHostWorkspaceUnchanged`
+ `firstHostSnapshotOffender`, wrapped by

```
worker runner: qc workspace tampered during read-only QC round <n>: <label>: <path>
```
