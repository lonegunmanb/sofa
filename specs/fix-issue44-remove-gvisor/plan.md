# Plan: Remove the gVisor runtime (Issue #44)

**Feature Directory**: `specs/fix-issue44-remove-gvisor/`

## Approach

1. **Schema first (single source of truth)** — `internal/sandbox/spec/schema.go`:
   - delete the `GVisorRuntime` constant;
   - narrow `IsIsolatedKernelRuntime` to `katacontainer`;
   - drop `GVisorRuntime` from the runtime and `container_nesting` switches and rewrite the two
     enum error messages;
   - `internal/sandbox/spec/demand.go` drops `GVisorRuntime` from the implicit `runtime`
     `set_contains` constraint (podman stays unconstrained).
2. **Backend resolution** — `internal/sandbox/runtime/backend.go`:
   - delete `GVisorOCIRuntime` and the gVisor `ContainerBackend` case;
   - delete the now-unused `ExtraRunFlags` and `RequiresDetachedExec` fields (they existed only for
     `--log-driver=none` and the detached keeper), updating every construction/read site:
     `spec.go`, `sidecar.go`, and the Tier 2 integration probe;
   - keep `katacontainer` (`nerdctl` + `io.containerd.kata.v2`, `IsolatedKernel: true`).
3. **Remove the workarounds**:
   - `spec.go`: `pluginPortPublishFlag` no longer special-cases Windows gVisor, so it always
     returns `127.0.0.1::19500`;
   - `podman.go` `runGatekeeper`: always foreground `run --rm`, deleting the detached
     start/exec/remove branch;
   - `sidecar.go`: delete `isGVisor` parameters/branches from `buildIsolatedSidecarScript` and the
     gVisor store/`--tmpfs` branch in `BuildIsolatedSidecarRunArgs` (katacontainer always uses the
     loop-ext4 backing volume when present);
   - `internal/worker/daemon/daemon.go`: delete `runDetached` and the `RequiresDetachedExec` call;
   - `internal/harness/runtime/container_runner.go`: delete the keeper/exec two-phase mode
     (`execArgs`, `detachedBeforeExec`, `buildDetachedExecArgs`, `removeDetachedKeeper`).
4. **Probing** — `internal/sysinfo`:
   - delete `ContainerVMProbe.HasGVisorShim`, the `containerd-shim-runsc-v1`/`runsc` PATH and
     `/usr/local/bin` probes, the `rdctl` `gvisor=` line and parse case;
   - `detectRuntimes` gates only `katacontainer` behind `nerdctl` + KVM + kata shim;
   - `cdi.go` `HasContainerRuntime` drops `gvisor`.
5. **Routing / fixtures / UI**:
   - `internal/worker/runner/host_launcher.go` drops `gvisor` from the container runtime switch;
   - `internal/uidemo/workers.go` demo attributes list the five supported runtimes;
   - CLI/WebUI fixtures and assertions use `katacontainer` instead of `gvisor`;
   - stale comments mentioning `"gvisor"` are rewritten.
6. **Contracts** — `docs/hcl-contract.md` runtime enum, isolated-kernel tables, macro/demand
   notes, and sidecar/prompt contract note list only the supported runtimes;
   `docs/architecture-contract.md` already contains no gVisor reference and is re-checked.
7. **Tests (Red → Green → Refactor)** — update unit tests and integration-test tables:
   enum rejection, backend matrix, gatekeeper lifecycle, isolated-kernel sidecar assertions,
   port-publish, probe, CLI/WebUI fixtures. Run the targeted packages, then the full quality gate.

## Risks & mitigations

- **Accidentally weakening `katacontainer`** — `katacontainer` keeps `IsolatedKernel`,
  `io.containerd.kata.v2`, the dual-MicroVM RSA-4096 sidecar, and its tests; only gVisor
  parameters are removed.
- **Dead reference leftovers** — a repo-wide `grep` for `gvisor|runsc` over source, tests and
  contracts is part of verification; `docs/stage9/` and completed `specs/13x-*` stay as frozen
  history.
- **Windows port publishing regression** — the normal `127.0.0.1::19500` publish path is the only
  remaining behavior and is covered by the multi-runtime dispatch test on every OS.
- **Detached-exec removal breaking a live path** — `RequiresDetachedExec` was only ever true for
  gVisor; every remaining backend uses foreground `run --rm`.

## Verification

- `go build ./...`
- `go test ./internal/sandbox/... ./internal/sysinfo/... ./internal/worker/... ./internal/cli/... ./internal/harness/... ./internal/uidemo/... -count=1`
- `go run ./scripts/check-go-quality.go`
- `cd web && npm run typecheck && npx vitest run && npm run build`
