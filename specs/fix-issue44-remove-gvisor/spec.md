# Feature Specification: Remove the gVisor runtime (Issue #44)

**Feature Directory**: `specs/fix-issue44-remove-gvisor/`

**Issue**: GitHub Issue #44 — `chore(sandbox): remove gvisor runtime (127.0.0.1:0 / httptest.NewServer broken on gVisor + Windows)`

## Problem

`gvisor` is no longer a supported sandbox runtime. Its Sentry cannot forward the host AF_UNIX
plugin channel, so the implementation carries a permanently-maintained set of workarounds
(`--log-driver=none`, `run -d` + `exec -i` keeper containers, a Windows bare `-p 19500` publish
flag, a `containerd-shim-runsc-v1` probe, and gVisor-only sidecar/prompt branches). The
underlying Windows/Rancher Desktop networking is broken (`127.0.0.1:0`, `httptest.NewServer`),
so the runtime cannot be validated. Keeping the code path costs correctness and maintenance while
providing no usable capability.

## Scope

In scope:

- `internal/sandbox/spec` — remove `gvisor` from the allowed `sandbox.runtime` enum, the
  `container_nesting` compatibility set, `IsIsolatedKernelRuntime`, and the implicit scheduler
  `runtime` constraint (only `katacontainer` remains isolated-kernel).
- `internal/sandbox/runtime` — remove the `io.containerd.runsc.v1` backend, `GVisorOCIRuntime`,
  `--log-driver=none` (`ExtraRunFlags`) and detached-exec (`RequiresDetachedExec`) plumbing, the
  Windows bare `-p 19500` `pluginPortPublishFlag` branch, and the gVisor sidecar script/store
  branches.
- `internal/worker/daemon`, `internal/worker/runner`, `internal/harness/runtime` — remove the
  gVisor detached keeper/exec paths, the `gvisor` runtime routing entry, and the stale comments.
- `internal/sysinfo` — remove `containerd-shim-runsc-v1`/`runsc` probing, `HasGVisorShim`, the
  `rdctl` `gvisor=` capability line, and `gvisor` from CDI runtime detection.
- `internal/uidemo`, `internal/cli`, `web/` — remove hardcoded `gvisor` entries from demo
  fixtures, CLI fixtures/assertions, and the WebUI test fixtures.
- `docs/hcl-contract.md` — update the runtime enums, isolated-kernel tables, and sidecar/prompt
  contract to list only `host`, `podman`, `docker`, `nerdctl`, `katacontainer`.
- Tests across every package above.

Out of scope:

- No changes to `katacontainer`, which keeps its dual-L1-MicroVM isolated-kernel RSA-4096 mTLS
  sidecar, `io.containerd.kata.v2` runtime, loop-ext4 backing store, and prompt contract.
- No changes to `docker`, `nerdctl`, `podman`, or `host` behavior.
- No changes to suspended Stage 7 Track A (`082`–`093`) IM types, HCL schema blocks other than the
  runtime enum, or the `kirk`/`kata` design history in `docs/stage9/` (historical blueprints stay
  frozen as written).

## Requirements

- **FR-1** `sandbox.runtime` accepts exactly `podman`, `docker`, `nerdctl`, `katacontainer`,
  `kirk`, and `host`; `"gvisor"` is rejected by the same enum error as any other unknown runtime.
- **FR-2** `container_nesting` is accepted for `podman`, `docker`, `nerdctl`, and `katacontainer`
  only, and isolated-kernel nesting still requires `runtime = "docker"`.
- **FR-3** `IsIsolatedKernelRuntime` returns true only for `katacontainer`.
- **FR-4** `ResolveContainerBackend` no longer maps any runtime to `io.containerd.runsc.v1`,
  `--log-driver=none`, or detached exec; `katacontainer` keeps `io.containerd.kata.v2` through
  `nerdctl` and stays an isolated kernel.
- **FR-5** `RequiresTCPPluginTransport` stays true for non-Linux hosts and `katacontainer`.
- **FR-6** Worker-side host probing advertises no `gvisor` runtime and no gVisor shim state.
- **FR-7** The `katacontainer` isolated-kernel sidecar (dedicated CNI bridge, RSA-4096 mTLS,
  `--cap-add all`, loop-ext4 backing volume) and the isolated-kernel prompt contract are unchanged
  apart from losing gVisor wording.
- **FR-8** API/CLI/WebUI fixtures and demo data list only supported runtimes.

## Success Criteria

- `grep -rn "gvisor\|runsc" internal cmd pkg web docs/hcl-contract.md docs/architecture-contract.md`
  returns no functional matches (historical `docs/stage9/` blueprints and `specs/13x-*` records are
  intentionally untouched design history).
- `go run ./scripts/check-go-quality.go` passes.
- `web/`: `npm run typecheck`, `npx vitest run`, and `npm run build` pass.
- `katacontainer` isolated-kernel tests still pass unchanged.
