# Feature Specification: Optional Kata sandbox `driver` (Issue #48)

**Feature Directory**: `specs/feat-issue48-kata-sandbox-driver/`

**Issue**: GitHub Issue #48 — `feat(sandbox,hcl): add optional driver attribute (nerdctl | docker) for katacontainer sandbox`

## Problem

`runtime = "katacontainer"` is hard-wired to `nerdctl`. Docker Engine 23+ can invoke the Kata
`io.containerd.kata.v2` containerd shim directly from `PATH` without any `daemon.json`
registration, so hosts that run Docker (and not containerd/nerdctl) cannot use the isolated-kernel
sandbox even though the capability exists. The nerdctl-only assumption also leaks into worker
capability probing (Kata is advertised only when `nerdctl` is on `PATH`), scheduling (a
Kata task can land on a worker that only supports the other driver), and the Issue #40
`nerdctl/mounts` 4096-byte label budget (Docker has no such label, but the check still fails the
plan).

## Scope

In scope:

- `internal/sandbox/spec` — optional `driver` field on `sandbox`, Plan-time validation, effective
  driver helper, plan serialization shape, scheduler demand (`kata.driver`), the constraint
  attribute allow-list, and the driver-gated nerdctl mount budget.
- `internal/planner` — `driver` in the `.sofaplan` sandbox payload; mount-budget validation must
  use the effective driver.
- `internal/server`, `internal/actor/run` — decode `driver` from persisted `.sofaplan` nodes.
- `internal/sandbox/runtime` — resolve the CLI binary from the driver
  (`nerdctl`/`docker`) while keeping `io.containerd.kata.v2` + `IsolatedKernel`; every
  `ResolveContainerBackend` call site that owns a full `SandboxConfig` becomes driver-aware;
  the nerdctl-only port allocation mutex stays nerdctl-only.
- `internal/sysinfo` — advertise `katacontainer` for Docker + Kata (PATH shim + `/dev/kvm`, or an
  explicit `daemon.json` registration reported by `docker info`), independently of nerdctl, and
  broadcast a new `kata.driver` attribute.
- `internal/server/workers_handlers.go` — expose `kata.driver` through the sanitized worker
  attributes allow-list.
- `docs/hcl-contract.md` — document the attribute and the capability/scheduling contract.
- Tier 1 unit tests for every rule below, plus a `driver = "docker"` row in the existing
  `//go:build integration` multi-runtime node-container matrix (it self-skips unless a real
  Docker + Kata host is ready).

Out of scope:

- No new sandbox runtime, no change to `podman`, `docker`, `nerdctl`, `kirk`, or `host` behavior.
- No change to the suspended Stage 7 Track A (`082`–`093`) IM types.
- No change to the isolated-kernel sidecar architecture (dual L1 MicroVM, dedicated CNI bridge,
  RSA-4096 mTLS, loop-ext4 backing store); only its CLI binary becomes driver-aware.
- No HCL change is required for existing workflows: omitting `driver` keeps `nerdctl`.

## Requirements

- **FR-1 Schema** — `sandbox` accepts an optional `driver` string. For
  `runtime = "katacontainer"` the allowed values are `""` (defaults to `nerdctl`), `"nerdctl"`,
  and `"docker"`; any other value fails at Plan time. For every other runtime a non-empty
  `driver` fails at Plan / `Validate()` time. Values are normalized case-insensitively.
- **FR-2 Persistence** — `driver` survives `.sofaplan` serialization (`encodeSandboxConfig`),
  server-side plan decoding (`decodeSandboxNodeConfig`), and run-actor/variable evaluation
  decoding (`decodeSandboxFromPlanConfig`). Plans without the attribute decode to `""`.
- **FR-3 Backend dispatch** — `ResolveSandboxBackend(cfg, explicitBin)` maps
  `katacontainer` + `""`/`nerdctl` to `CLIBin = "nerdctl"` and `katacontainer` + `docker` to
  `CLIBin = "docker"`, both with `OCIRuntime = "io.containerd.kata.v2"` and
  `IsolatedKernel = true`. `ResolveContainerBackend(runtime, bin)` remains as the runtime-only
  wrapper (Kata defaults to nerdctl). Explicit `--runtime-bin` still overrides only `CLIBin`.
- **FR-4 Isolated-kernel paths** — the sidecar run args, run args, plugin port publishing
  (`127.0.0.1::19500`), role exec, one-shot action containers, and the harness container runner
  all use the driver-resolved backend. `nerdctlPortAllocMu` is acquired only when
  `backend.CLIBin == "nerdctl"`.
- **FR-5 Probing** — a worker advertises `katacontainer` when either
  (a) `nerdctl` is on `PATH` with the Kata shim and `/dev/kvm`, or
  (b) `docker` is on `PATH` with the Kata shim and `/dev/kvm`, or
  (c) `docker` is on `PATH` and the daemon reports a registered Kata runtime (explicit
  `daemon.json`). The new `kata.driver` attribute is the sorted, comma-joined list of available
  Kata drivers (`nerdctl`, `docker`, `docker,nerdctl`) and is omitted when no Kata driver is
  available.
- **FR-6 Scheduling** — `SchedulerDemandFor` injects
  `{runtime set_contains "katacontainer"}` **and**
  `{kata.driver set_contains <effective driver>}` for every Kata sandbox, where effective driver
  is `nerdctl` when omitted. A `driver = "docker"` task therefore never lands on a nerdctl-only
  worker (and vice versa), while existing Kata sandboxes keep scheduling onto nerdctl workers.
- **FR-7 Mount budget** — the Issue #40 `nerdctl/mounts` 4096-byte label check applies to a Kata
  sandbox only when the effective driver is `nerdctl`; `driver = "docker"` skips it.
- **FR-8 Compatibility** — omitting `driver` preserves the previous behavior byte-for-byte in
  HCL, plan payload (empty string), backend dispatch, and scheduling.

## Success Criteria

- New Tier 1 tests cover the schema accept/reject matrix, backend dispatch matrix, plan
  encode/decode round-trip, demand constraints, mount-budget gating, sysinfo probing (docker-only,
  nerdctl-only, both, explicit daemon registration), and worker attribute projection.
- `go run ./scripts/check-go-quality.go` passes.
- No suspended Stage 7 Track A file is touched.
