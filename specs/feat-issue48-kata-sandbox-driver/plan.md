# Plan: Optional Kata sandbox `driver` (Issue #48)

**Feature Directory**: `specs/feat-issue48-kata-sandbox-driver/`

## Approach

1. **Schema single source of truth** — `internal/sandbox/spec/schema.go`:
   - add `KataNerdctlDriver = "nerdctl"` / `KataDockerDriver = "docker"`, `AttrKataDriver =
     "kata.driver"`, `Driver` on `SandboxConfig`, `Driver *string hcl:"driver,optional"` on
     `SandboxBlock`;
   - `SandboxConfig.EffectiveKataDriver()` normalizes (`"" -> "nerdctl"`) and returns `""` for
     non-Kata runtimes;
   - `Validate()` rejects a driver outside Kata and an unknown Kata driver with explicit
     diagnostics; `ExecuteDuringPlan` / `SandboxConfig()` propagate the normalized value;
   - register `AttrKataDriver` in `nodeConstraintAttributes` so workflows may write an explicit
     driver constraint.
2. **Demand & mount budget** — `internal/sandbox/spec/demand.go` appends the
   `{kata.driver set_contains <effective>}` predicate only for Kata;
   `internal/sandbox/spec/mount_budget.go` gains driver-aware
   `NerdctlMountBudgetAppliesForDriver` / `NerdctlMountBudgetForDriver` /
   `ValidateNerdctlMountBudgetForDriver`; the existing functions delegate with the default driver
   so no behavior changes for current callers. `internal/planner/mount_budget.go` passes the
   sandbox driver.
3. **Backend dispatch** — `internal/sandbox/runtime/backend.go` adds
   `ResolveSandboxBackend(cfg, explicitBin)`, which starts from the existing
   `ResolveContainerBackend(runtime, explicitBin)` result and rewrites only `CLIBin` for
   `katacontainer + "docker"`; the runtime-only resolver stays the Kata-`nerdctl` default. Call
   sites with a full config switch to the new resolver: `podman.go` (`backendForSandbox`),
   `spec.go`, `sidecar.go`, `internal/harness/runtime/container_runner.go`,
   `internal/worker/runner/node_container.go`, `internal/worker/runner/types.go`, and
   `internal/worker/daemon/daemon.go`.
4. **Persistence** — `internal/planner/export.go` writes `driver`; `internal/server/node_config.go`
   and `internal/actor/run/run_actor.go` read it (missing attribute -> `""`). Diverge already
   re-emits the original HCL source, so `sofa diverge` preserves `driver` without changes.
5. **Probing** — `internal/sysinfo`:
   - `ContainerVMProbe` gains `DockerKataRegistered`; a `defaultHostReader` method probes
     `docker info --format '{{json .Runtimes}}'` behind a bounded timeout and degrades to false on
     any failure;
   - `detectRuntimes` returns `(runtimes, drivers)`; `katacontainer` is advertised for either
     driver combination and `kata.driver` is emitted as a sorted comma list;
   - `internal/server/workers_handlers.go` adds `kata.driver` to the sanitized attribute
     allow-list.
6. **Contracts** — `docs/hcl-contract.md` documents `driver`, the validation errors, the
   `kata.driver` capability broadcast, and driver-aware scheduling/mount-budget rules.
7. **Tests (Red -> Green -> Refactor)** — Tier 1 tests first for every rule, then implementation,
   then the targeted suites and finally `go run ./scripts/check-go-quality.go`. The Tier 2
   `//go:build integration` node-container matrix gains a `katacontainer` + `driver = "docker"`
   row (self-skipping unless a real Docker + Kata host is ready) beside the existing nerdctl row.

## Risks & mitigations

- **Silent scheduling regression for existing Kata workflows** — the default driver is `nerdctl`;
  a Kata sandbox always injects both the `runtime` and `kata.driver` predicates and workers always
  advertise `kata.driver` when they advertise `katacontainer`, so existing nerdctl workers keep
  matching. Covered by a `wontonsched.Constraint.Evaluate` unit test both ways.
- **`docker info` probe slowing worker startup** — bounded by a 3s context timeout, invoked only
  when the `docker` CLI exists, and any error (daemon down, no socket) degrades to false.
- **Docker CLI flag incompatibilities** — the isolated-kernel sidecar and run paths already use
  portable flags (`--runtime`, `--network`, `--cap-add all`, `-v`, `-p 127.0.0.1::19500`);
  only the CLI binary changes. `nerdctlPortAllocMu` stays guarded by `CLIBin == "nerdctl"`.
- **Old `.sofaplan` archives** — the decode helpers return `""` for a missing `driver` attribute,
  which keeps the nerdctl default.

## Verification

- `go test ./internal/sandbox/... ./internal/sysinfo/... ./internal/planner/... ./internal/server/... ./internal/actor/run/... ./internal/worker/... ./internal/harness/... -count=1`
- `go run ./scripts/check-go-quality.go`
