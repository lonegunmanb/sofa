# Spec: Slice 138 — Harness TCP Bridge and Launcher Wiring

**Feature**: `specs/138-harness-tcp-bridge-and-launcher-wiring/`
**Blueprint**: `docs/stage9/138-harness-tcp-bridge-and-launcher-wiring.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §2–§4
**Depends on**: `137` (`ResolveContainerBackend`, `RequiresTCPPluginTransport`,
`NormalizePublishedLoopbackAddr`)

## 1. Problem statement

Slice 137 taught `internal/sandbox/runtime` to resolve one `ContainerBackend` per sandbox runtime,
but the four container launch entry points outside `PodmanEngine` still treat `sandbox.runtime` as
an executable name and still assume a Podman-only Linux unix socket:

- `internal/harness/runtime/newContainerRunner` uses `sandbox.runtime` as the CLI binary, so a
  `katacontainer` or `gvisor` sandbox tries to execute a binary that does not exist, and the plugin
  channel is always a bind-mounted `/.sofa/plugin` unix socket — impossible to forward across a Kata
  virtiofs mount or a gVisor Sentry boundary.
- `newExecContainerRunner` picks its transport from `HostOS` alone, so an isolated kernel on Linux
  can never switch to `127.0.0.1:<port>` TCP, and its `PluginToHost` rejects the real
  `"0.0.0.0:19500"` handshake address that `pkg/harnessplugin/plugin.go:180` and the Python
  `handshake.py:450` emit.
- `ContainerRunner.Kill` always passes `rm -f -t 2`, which `docker` and `nerdctl` reject, and the
  port lookup uses `CombinedOutput`, so a WSL2 `wsl.exe` proxy warning corrupts the published port.
- `internal/worker/runner` rejects `katacontainer`/`gvisor` at dispatch and hands the raw runtime
  name to the exec launcher; `internal/worker/daemon`'s `OneShotContainerRunner` runs an `action
  "tool"` with a non-existent CLI and loses all output for gVisor.
- `internal/cli` pins `--runtime-bin` to the Cobra default `"podman"` (and re-applies the same
  fallback twice more), which overwrites the runtime-driven dispatch and silently disables every
  runtime other than Podman.

## 2. User stories

- **US1 — Every launcher routes through the resolved backend**: as an operator, a
  `katacontainer`/`gvisor` sandbox launched by the per-session container runner, the shared node
  container exec runner, or the daemon one-shot tool runner invokes `nerdctl` with the correct OCI
  runtime selector instead of a missing binary.
- **US2 — Loopback TCP plugin channel across isolated kernels**: as an agent session on Linux
  `katacontainer`/`gvisor`, go-plugin reaches the harness over `127.0.0.1:<HostPluginPort>` with
  `AutoMTLS`, even though the handshake advertises `0.0.0.0:19500` or `[::1]:19500`.
- **US3 — gVisor stream fidelity everywhere**: as a tool/gatekeeper author, a gVisor one-shot tool
  container returns the real `stdout`/`stderr`/exit code because it runs `run -d` + `exec -i` and
  is removed with `rm -f -v`.
- **US4 — No WSL2 stderr poisoning**: as a Windows/WSL2 operator, `<runtime> port` output parsing
  reads `stdout` only, so proxy warnings never become a bogus host port.
- **US5 — Dynamic runtime dispatch survives the CLI**: as an operator who omits `--runtime-bin`,
  each task's `sandbox.runtime` selects its own CLI instead of being forced to `podman`.
- **US6 — Zero regression**: Podman teardown keeps `rm -f -v -t 2`, Linux Podman/Docker/nerdctl
  agent sessions keep the UDS mount, and every existing in-memory test stays green.

## 3. Functional requirements

- **FR-001** `ExecRunnerSpec` gains `UseTCPPlugin bool` and `tcpMode()` reports
  `UseTCPPlugin || HostOS != "linux"`; `normalize()` requires `PluginSocketDir` only when
  `!tcpMode()` and `HostPluginPort` only when `tcpMode()`.
- **FR-002** `buildContainerHandshakeEnv(env, useTCP bool)` is shared by both runners: `!useTCP`
  keeps (and rewrites) `PLUGIN_UNIX_SOCKET_DIR`; `useTCP` strips it and pins
  `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT` to `19500`.
- **FR-003** `ExecContainerRunner` stores `useTCP` and uses it (not `hostOS`) for both address
  translations; `PluginToHost` accepts `127.0.0.1`, `0.0.0.0`, `::`, `::1`, and `""` on port
  `19500` and maps them to `127.0.0.1:<HostPluginPort>`.
- **FR-004** `newContainerRunner` resolves the CLI through
  `ResolveContainerBackend(baseLayout.Sandbox.Runtime, override)` where `override` is the explicit
  runtime bin unless it merely repeats the sandbox runtime name.
- **FR-005** `newContainerRunner` computes `useTCP := RequiresTCPPluginTransport(hostOS,
  sandbox.Runtime)`; `!useTCP` sets `PluginSocketDir = tmpDir` + `PublishPluginPort = false`,
  otherwise `PluginSocketDir = ""` + `PublishPluginPort = true`.
- **FR-006** For `backend.RequiresDetachedExec` (gVisor) `newContainerRunner` builds a detached
  blocking keeper layout (`-d`, `SharedNodeContainer`, `/bin/sh -c NodeContainerBlockingScript`,
  no handshake env) plus a deterministic `exec -i -w <workdir> [-e K=V ...] <container>
  <entrypoint> <args...>` argv.
- **FR-007** `ContainerRunner.Start` starts the keeper synchronously under a `30s` context, then
  starts the plugin process with pipes; every pipe/start failure removes the keeper under a `5s`
  context. `doWait` removes the keeper after the exec process exits.
- **FR-008** `ContainerRunner` stores `supportsRmTimeout`/`useTCP`/`detachedBeforeExec`/`execArgs`;
  `Kill` passes `-t 2` only when `supportsRmTimeout`, and `PluginToHost` uses `.Output()` plus
  `NormalizePublishedLoopbackAddr`, surfacing `ExitError.Stderr` in the error message.
- **FR-009** `isContainerSandboxRuntime` accepts `"katacontainer"` and `"gvisor"`.
- **FR-010** `NodeContainerTarget` gains `UseTCPPlugin bool`; `ContainerSessionLauncher.Launch`
  resolves `backend.CLIBin` (guarding against passing the runtime name as a binary override) and
  forwards `UseTCPPlugin: req.NodeContainer.UseTCPPlugin || backend.IsolatedKernel`; the
  single-session fallback also passes `backend.CLIBin`.
- **FR-011** `startNodeContainerForEpoch` derives `publishPluginPort` from
  `RequiresTCPPluginTransport`, keeps the socket dir only when the port is not published, and fills
  `RuntimeBin` with the resolved `backend.CLIBin` plus `UseTCPPlugin: publishPluginPort`.
- **FR-012** `OneShotContainerRunner.RunOnce` resolves the CLI through `ResolveContainerBackend`,
  keeps the single foreground `run` for backends without `RequiresDetachedExec`, and for gVisor
  starts `run -d` (blocking keeper, `ToolIPCDir` forwarded) then `exec -i -w <workdir> [-e K=V ...]`
  returning the exec output, with `defer rm -f -v <container>` cleanup.
- **FR-013** The Cobra `--runtime-bin` default becomes `""` in both `sofa worker` and `sofa
  server`, and the three `if runtimeBin == "" { runtimeBin = "podman" }` fallbacks are deleted so
  `PodmanEngine` dispatches per task.
- **FR-014** Zero changes under `internal/actor/*`, `internal/third_party/wontonsched`, `web/*`,
  and every `sidecar*.go`.

## 4. Non-functional requirements

- **NFR-001** All new tests are Tier 1 (in-memory `Exec`/network fakes, no container runtime, no
  network, no process spawn).
- **NFR-002** `gofmt -s`, `go vet ./...`, `go test ./... -count=1`, and
  `go run ./scripts/check-go-quality.go` pass.
- **NFR-003** No new `ECDSA P-256` material is introduced; RSA-4096 mTLS PKI work stays in `139`.

## 5. Out of scope

RSA-4096 certificate generation and the `SidecarTLSBundle` (`139`); isolated-kernel DinD sidecar
run args and prompt (`140`); workers REST/CLI projection (`141`); Vue UI (`142`).
