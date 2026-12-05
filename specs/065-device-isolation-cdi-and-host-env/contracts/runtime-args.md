# Contract: Runtime args & host env injection

Frozen by slice `065`. See `docs/stage6/065-device-isolation-cdi-and-host-env.md`.

## 1. Container runtimes — CDI per-device flags

Given `layout.AllocatedDevices` (or `spec.AllocatedDevices` for the sidecar), the arg builder
appends, in allocation order and immediately before the image positional argument:

```
--device
nvidia.com/gpu=<ID>
```

one pair per device whose `Vendor == "nvidia"` and `Type == "gpu"`.

Guarantees:

1. `AllocatedDevices` empty/`nil` ⇒ **zero** added arguments (byte-identical to `HEAD`).
2. `apple`/`gpu` (or any other vendor/type) ⇒ **zero** added arguments.
3. `ID` validated against `^[A-Za-z0-9_.:-]+$` *before* emission. On failure the builder returns
   an error and emits no `--device` flag at all — no silent skip, no quoting, no shell escaping.
4. Argument is a single argv element (`nvidia.com/gpu=<ID>`); it is never assembled into a shell
   string.
5. No scheduler reserve is ever turned into `--cpus` / `--memory`; those flags remain driven only
   by an explicitly configured `sandbox.resources` (existing two-arg spelling preserved).

Both surfaces obey it independently:

* `runtime.BuildRunArgs(layout, sidecarName)` — node container.
* `runtime.BuildSidecarRunArgs(layout, sidecarName, sockVol, tmpVol)` — nesting sidecar (QC
  parity).

### 1.1 Privileged nesting fail-closed rule

`--device` is an allowlist only when the container's device view is otherwise empty. A
`--privileged` sidecar inherits the host device nodes wholesale (`ContainerNestingSpec.Privileged`,
default `true`), so CDI selectors cannot constrain what the nested engine sees:

| Sidecar configuration                | Allocation present | Behaviour                                            |
|--------------------------------------|--------------------|------------------------------------------------------|
| `privileged = true` (default)        | yes                | **Error**, no argv emitted (fail closed)             |
| `privileged = true` (default)        | no                 | Unchanged argv (`--privileged`, zero `--device` CDI) |
| non-privileged (`--security-opt …`)  | yes                | One `--device nvidia.com/gpu=<ID>` per device        |
| non-privileged (`--security-opt …`)  | no                 | Unchanged argv (`--device /dev/fuse` only)           |

The rejection is explicit and actionable ("container nesting cannot isolate accelerator devices
when sandbox.container_nesting.privileged is true … set privileged = false or remove the device
lease") rather than a silent, unenforceable isolation claim.

## 2. Linux host runtime — `CUDA_VISIBLE_DEVICES`

```go
func HostDeviceEnv(devices []spec.AllocatedDevice, hostOS string) map[string]string
func WithHostDeviceEnv(base []string, devices []spec.AllocatedDevice, hostOS string) []string
```

| Input                                        | Result                                              |
|----------------------------------------------|-----------------------------------------------------|
| `hostOS != "linux"`                          | `nil` / `base` returned unchanged                   |
| linux, ≥1 `nvidia`/`gpu` device               | `{"CUDA_VISIBLE_DEVICES": "id1,id2"}` (order kept)  |
| linux, no `nvidia`/`gpu` device (incl. apple) | `{"CUDA_VISIBLE_DEVICES": ""}` — key **is** present |

`WithHostDeviceEnv` replaces any inherited `CUDA_VISIBLE_DEVICES` entry **case-insensitively**
and preserves every unrelated entry in `base` verbatim. The result contains exactly one
`CUDA_VISIBLE_DEVICES` entry.

Applied at:

* `worker/runner.HostSessionLauncher.Launch` — on the sanitized base env handed to the plugin
  subprocess opener.
* `sandbox/runtime.HostEngine.RunGatekeepers` — on the sanitized base env.
* Every host-mode tool exec in `worker/runner` — the lease overlay is applied *after* the exec
  implementation is selected (`resolveToolExec`), so a configured `ToolExecFactory` that returns a
  `PodmanContainerExec` with a blank container id (the production wiring in `internal/cli`) still
  dispatches through `HostEngine.Exec` with the overlay; container exec is never modified.

### 2.1 One-shot container paths

`--device` emission applies to every ephemeral container, not just the node container:

| Path                        | Carrier                                                                |
|-----------------------------|------------------------------------------------------------------------|
| node container              | `NodeContainerSpec.AllocatedDevices` → `SessionMountLayout`            |
| merge gatekeepers           | `MergeCandidateRequest.AllocatedDevices` → `GatekeeperRunSpec`         |
| action `tool` one-shot      | `OneShotContainerRunner.AllocatedDevices` → `SessionMountLayout`       |
| trap `probe` one-shot       | same runner as above                                                   |

Action/probe/trap requests are produced outside the daemon and carry no lease, so the daemon
resolves the allocation from the authoritative producer: the epoch-keyed live slot lease
`runID/nodeAddr/e<epoch>` in `ProcessRegistryActor` (`ListProcesses`). Precedence is
`explicit request field (merge only)` → `matching live lease` → `none`. There is deliberately no
historical or cross-node fallback: a released epoch, another node's lease or another run's lease all
resolve to no devices, so a one-shot can only ever inherit a grant issued to its own execution. The
resolution is identical on every worker, so an action dispatched to a worker that does not own the
lease still receives the correct grant.

Reading the lease view is an optional `daemon.LeaseLister` capability, and **every production
registry adapter must provide it** — `daprControlPlaneAdapter` (installed by both `sofa worker` and
`sofa server`) and `daemon.stubRegistryClient` do, each with a `var _ daemon.LeaseLister`
compile-time guard. When the capability is absent, the read fails, or the response is nil, the
one-shot runs with **no** devices (never an over-grant) and `Options.Warnf` reports the reason
together with the `run/node` and epoch, so a grantless launch is never mistaken for an empty
allocation.

Host (`runtime = "host"`) one-shots are scoped by `CUDA_VISIBLE_DEVICES` rather than by `--device`.
`HostEngine.WithAllocatedDevices` marks the engine as lease-scoped and `Exec` applies the overlay
last — after base-env sanitisation and after the caller's env map — so the action/tool handler's
PATH/HOME allowlist cannot strip it and a tool `env_ref` cannot widen it.

## 3. Rejection contract

| Condition                          | Behaviour                                       |
|------------------------------------|-------------------------------------------------|
| ID contains `=`, `"`, `'`, `;`, `/`, space | `BuildRunArgs` / `BuildSidecarRunArgs` error, no flag |
| ID empty                           | error (same validation)                         |
| Unknown vendor/type                | ignored (no error) — inventory may carry others |
