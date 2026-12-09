# Implementation Plan — Slice 155

**Blueprint**: `docs/stage10/155-sandbox-multi-role-mounts-and-concurrent-ports.md`
**Spec**: `spec.md`

## 1. Touch points (the blueprint's file list, verbatim ownership)

| Layer | File | Change |
| --- | --- | --- |
| Sandbox spec | `internal/sandbox/runtime/spec.go` | `NodeExpert1Role`/`NodeExpert2Role`, `NodeExpert1ToolIPCDir`/`NodeExpert2ToolIPCDir`, `ContainerExpert1PluginPort=19501`/`ContainerExpert2PluginPort=19502`, `GatekeeperRunResult`, `GatekeeperRunSpec.Results`, `NodeContainerSpec` `Expert1*`/`Expert2*` + `ExtraPluginPorts`, `NodeContainerHandle.ExtraHostPluginPorts`, `SessionMountLayout.ExtraPluginPorts` rendering |
| Container engine | `internal/sandbox/runtime/podman.go` | `BuildNodeContainerMounts` (formerly `nodeContainerRoleMounts`) appends expert mounts; `NodeContainerLayout` validates/forwards extra ports; `StartNodeContainer` resolves extra host ports via `e.Port` + `parseHostPort`; successful gatekeepers append `GatekeeperRunResult` tails |
| Nesting | `internal/sandbox/runtime/sidecar.go` | Shared-netns sidecar publishes every `ExtraPluginPorts` entry |
| Host engine | `internal/sandbox/runtime/host.go` | Successful gatekeepers append `GatekeeperRunResult` tails |
| Harness exec | `internal/harness/runtime/exec_runner.go` (+ `container_runner.go` handshake call site) | `ExecRunnerSpec.ContainerPluginPort` (default 19500), port-aware `buildContainerHandshakeEnv`, port-aware `PluginToHost`/`HostToPlugin` |
| Worker runner | `internal/worker/runner/types.go`, `node_container.go` | `NodeContainerTarget.ExtraHostPluginPorts` + `PluginPortForRole`, role-aware `Role(phase)`, launcher role/port propagation, expert harness+role dir preparation, `ExtraPluginPorts: [19501,19502]` on TCP plugin transports |
| Tests | `internal/sandbox/runtime/podman_test.go`, `internal/sandbox/runtime/host_test.go`, `internal/harness/runtime/exec_runner_test.go`, `internal/worker/runner/node_container_test.go`, `internal/worker/runner/host_launcher_test.go` | Tier-1 red tests listed below |

`internal/actor/*`, `internal/session/*`, `web/*` and `WorkerRunner.Run` are untouched.

## 2. Frozen details

- Mount table (§3.1 of the blueprint), per expert role:
  `harness:ro`, `skills:ro`, `tools:ro`, `session-store:rw`, `tool-ipc:rw`; an empty source adds no
  mount.
- `ExtraPluginPorts` are only rendered when the layout publishes the plugin port, and only on the
  owner of the network namespace: primary container for plain/isolated-kernel runtimes, sidecar for
  shared-network-namespace nesting.
- `PluginPortForRole` is a pure method with the blueprint's exact tuples.
- Gatekeeper tails keep the trailing `8 << 10` bytes of `stdout` then `stderr`.

## 3. Red → Green evidence

Red tests first:

- `TestPodmanEngineStartNodeContainerExpertRoleMounts` (10 new mounts, no expert config ⇒ no new
  mounts, `Expert2*` symmetric).
- `TestPodmanEngineStartNodeContainerExpertPluginPorts` (regular container + sidecar publication,
  `ExtraHostPluginPorts` resolution, invalid port rejection).
- `TestPodmanEngineRunGatekeepersCapturesPassOutputTails` (tail bound, no append on failure).
- `TestHostEngineRunGatekeepersCapturesPassOutputTails`.
- `TestExecRunnerContainerPluginPort` (handshake env + `PluginToHost`/`HostToPlugin` for 19501/19502
  and default 19500).
- `TestNodeContainerTargetRoleAndPluginPortForRole` (`Role` + `PluginPortForRole` table).
- `TestContainerSessionLauncherRoutesExpertRolePorts` (entrypoint + ports observed through the exec
  opener seam).

Then the Green implementation, followed by `gofmt`, `go vet ./...`, the three targeted package
suites, the full `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go`.

## 4. Risks and mitigations

- **Byte-identical non-arbitrated argv**: expert mounts are appended from empty-filtered sources and
  `ExtraPluginPorts` stays `nil`, so the existing golden tests in `podman_test.go` must pass without
  edits.
- **Port ownership**: nerdctl port allocation is already serialized around `StartNodeContainer`; the
  extra `Port()` probes run inside the same critical section, so two concurrent starts cannot claim
  the same ephemeral host port.
- **Handshake compatibility**: `ContainerPluginPort` defaults to `19500`, therefore
  `container_runner.go` and every existing `ExecRunnerSpec` caller keep the current env exactly.
