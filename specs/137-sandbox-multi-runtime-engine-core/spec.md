# Spec: Slice 137 — Multi-Runtime Sandbox Engine Core

**Feature**: `specs/137-sandbox-multi-runtime-engine-core/`
**Blueprint**: `docs/stage9/137-sandbox-multi-runtime-engine-core.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §2–§4
**Depends on**: `135` (runtime constants, `IsIsolatedKernelRuntime`)

## 1. Problem statement

Slice 135 added the `katacontainer` and `gvisor` sandbox runtimes to the HCL contract, but
`internal/sandbox/runtime` still drives a single CLI binary (`PodmanEngine.RuntimeBin`, default
`"podman"`) and hard-codes Podman semantics for every sandbox:

- `run` args always carry Podman's `--http-proxy=false` guard and never carry an OCI runtime selector,
  so `nerdctl --runtime io.containerd.kata.v2` / `io.containerd.runsc.v1` cannot be requested at all;
- teardown always passes `rm -f -v -t 2`, which `docker` and `nerdctl` reject (`-t` is not a
  supported `rm` flag);
- `gvisor` cannot keep standard streams: `containerd-shim-runsc-v1` needs `--log-driver=none`, but a
  foreground `nerdctl run --rm --log-driver=none` silently discards `stdout`;
- `NodeContainerLayout` publishes the `:19500` loopback port only on non-Linux hosts, so an isolated
  kernel on Linux has no loopback path for the harness plugin;
- container ownership is per engine instance, so a daemon-side cleanup engine holding an empty ledger
  falls back to `podman`, sees `no such container`, and silently leaks a `nerdctl`-owned Kata MicroVM.

Slice 137 fixes the engine core only: one `PodmanEngine` instance must dispatch every call against the
runtime of the sandbox it was handed. Launcher wiring (`138`), the RSA-4096 PKI (`139`), the isolated
sidecar (`140`), and API/UI projection (`141`/`142`) stay out of scope.

## 2. User stories

- **US1 — One engine, five runtimes**: as a worker, the same `PodmanEngine` instance runs
  `podman`, `docker`, `nerdctl`, `katacontainer`, and `gvisor` sandboxes side by side, each with the
  exact CLI flags its runtime supports.
- **US2 — Loopback plugin channel on isolated kernels**: as an agent session on a Linux
  `katacontainer`/`gvisor` sandbox, the `:19500` plugin port is published on `127.0.0.1` so the mTLS
  TCP harness channel can connect.
- **US3 — gVisor stream fidelity**: as a gatekeeper author, my `gvisor` gatekeeper output and exit
  code are captured exactly, because the gate runs detached with `--log-driver=none` and is executed
  through `exec -i`.
- **US4 — No TOCTOU on the workspace**: as QC, a `gvisor` gatekeeper container is destroyed
  synchronously *before* `snap.reconcileAndRestore` inspects the host worktree, so a timed-out child
  cannot write after the restore.
- **US5 — No silent leaks**: as an operator, a cleanup engine that did not start the container still
  destroys it, even when the first CLI it probes reports `no such container`.
- **US6 — Zero regression**: `podman` argument ordering, `rm -f -v -t 2`, UDS mounts, and every
  existing in-memory stub test stay byte-identical.

## 3. Functional requirements

- **FR-001** new `internal/sandbox/runtime/backend.go` exports `KataOCIRuntime`
  (`"io.containerd.kata.v2"`), `GVisorOCIRuntime` (`"io.containerd.runsc.v1"`) and the
  `ContainerBackend` descriptor with `SandboxRuntime`, `CLIBin`, `OCIRuntime`, `ExtraRunFlags`,
  `RequiresDetachedExec`, `SupportsRmTimeout`, `DisablePodmanHTTPProxy`, `IsolatedKernel`.
- **FR-002** `ResolveContainerBackend(sandboxRuntime, explicitRuntimeBin)` maps
  `""`/`"podman"` → `podman` (+`SupportsRmTimeout`, +`DisablePodmanHTTPProxy`), `"docker"` →
  `docker`, `"nerdctl"` → `nerdctl`, `"katacontainer"` → `nerdctl` + `--runtime
  io.containerd.kata.v2` + `IsolatedKernel`, `"gvisor"` → `nerdctl` + `--log-driver=none` +
  `--runtime io.containerd.runsc.v1` + `RequiresDetachedExec` + `IsolatedKernel`, `"kirk"` →
  `kirk`; input is lower-cased/trimmed, unknown runtimes error, and a non-empty
  `explicitRuntimeBin` overrides only `CLIBin`.
- **FR-003** `RequiresTCPPluginTransport(hostOS, sandboxRuntime)` is true for any non-`linux` host and
  for any isolated-kernel runtime on Linux; false for `linux` + `podman`/`docker`/`nerdctl`.
- **FR-004** `NormalizePublishedLoopbackAddr(raw)` parses the first non-empty line of a runtime port
  mapping (`127.0.0.1:49152`, `0.0.0.0:49153`, `[::]:49154`, `19500/tcp -> 0.0.0.0:55001`,
  `-> 127.0.0.1:55002`) into `("127.0.0.1:<port>", <port>, nil)`; empty input or an unusable port
  errors.
- **FR-005** `buildRunArgs` resolves the backend from `layout.Sandbox.Runtime`, appends
  `ExtraRunFlags` and `--runtime <oci>` immediately after `run --rm`, appends `--http-proxy=false`
  only when the backend asks for it, and rejects `network = "none"` for an agent session whenever
  `RequiresTCPPluginTransport` is true.
- **FR-006** `PodmanEngine` keeps `explicitBin` plus a per-instance `containers` ledger backed by a
  package-level `globalContainerBackends` registry, so every engine instance in one process resolves
  the owning CLI of a container (`rememberContainer` / `forgetContainer` / `lookupContainerBackend`).
- **FR-007** `CreateVolume`, `RemoveVolume`, `Exec`, `ExecStream`, `ReapProcesses`, `Port`,
  `StartDetached`, `StartNodeContainer`, `runGatekeeper`, `prepareNestingRunArgs`, `waitForSidecar`,
  `DetectPlatform`, and `removeContainerWithVolumes` dispatch through the owning backend instead of
  `e.runtimeBin()`.
- **FR-008** `removeContainerWithVolumes` uses `rm -f -v -t 2` only for a backend with
  `SupportsRmTimeout` and `rm -f -v` otherwise; an unknown container tries the explicit binary alone,
  else every CLI found on `PATH` (`podman`, `docker`, `nerdctl`), and only returns `nil` once all
  available CLIs succeed or report an absent resource.
- **FR-009** `Port` returns `127.0.0.1:<port>` via `NormalizePublishedLoopbackAddr`, and
  `StartNodeContainer` reuses the same normalization for `HostPluginPort`.
- **FR-010** `NodeContainerLayout` publishes the plugin port when
  `RequiresTCPPluginTransport(hostOS, spec.Sandbox.Runtime)` and binds the plugin socket directory
  only otherwise.
- **FR-011** `runGatekeeper` uses the detached-exec path whenever the backend requires it
  (regardless of `container_nesting`): start `run -d --log-driver=none` with
  `NodeContainerBlockingScript`, execute the gatekeeper with `exec -i`, then synchronously remove the
  container under an independent 5 s context **before** `snap.reconcileAndRestore` runs.
- **FR-012** `DetectPlatform` probes only the explicit binary when one is configured; otherwise it
  tries `podman`, `docker`, `nerdctl` and returns the first parsable `OS/Arch`.
- **FR-013** No file outside `internal/sandbox/runtime` changes; `internal/actor/*`,
  `internal/third_party/wontonsched`, `internal/harness/runtime`, `internal/worker`, and
  `internal/cli` are untouched (launcher wiring is slice `138`).

## 4. Non-functional requirements

- **NFR-001** Tier 1 only: every new test is deterministic with an in-memory `CommandRunner`; no
  container runtime, network, or process spawn is required.
- **NFR-002** `go test -race ./internal/sandbox/runtime/... -count=1`, `go vet ./...`,
  `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go` all pass.
- **NFR-003** Zero `ECDSA`/`P-256` material is introduced here (the RSA-4096 PKI lands in `139`).

## 5. Out of scope

Launcher/Cobra `--runtime-bin` defaults, `PluginToHost` translation, tool-IPC forwarding (`138`);
RSA-4096 mTLS bundles and sidecar PKI (`139`); isolated-kernel DinD sidecars (`140`); worker
runtime projection (`141`); Web UI (`142`).
