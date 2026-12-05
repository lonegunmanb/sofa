# Research: Slice 065

## R1 — No pre-existing allocation plumbing

`grep -rn "AllocatedDevice" internal/` returns zero hits at `HEAD`. There is no
`AllocatedDevices` field anywhere: not in `registry.SlotLease`/`ClaimSlotResp`, not in
`node.DispatchSpec`, not in `daemon.StartNodeRequest`, not in `runner.NodeExecutionRequest`, not
in `sandboxruntime.NodeContainerSpec`/`SessionMountLayout`/`GatekeeperRunSpec`. Today the only
device information that crosses the sandbox boundary is the *inventory* hint
(`Sandbox.Devices []DeviceSpec`, `wontonsched.NodeDeviceGroup`); nothing selects individual ids.

## R2 — Allocation at `ClaimSlot` is out of scope (058/059/066)

`internal/actor/registry/actor.go` builds `SlotLease` and `ClaimSlotResp`; both are populated
from the device accounter, whose concrete-per-id allocation lands in 058/059/066. This slice
therefore only defines the wire shape (`AllocatedDevices`) and seeds it directly on
`ClaimSlotResp` in tests. No scoring, no MIG partitioning, no accounter change.

## R3 — `podman.go` must change although the prompt allowlist omits it

The prompt allowlist names `internal/sandbox/runtime/{spec.go,sidecar.go,host.go,...}` but not
`podman.go`. However:

* `NodeContainerLayout(spec NodeContainerSpec) SessionMountLayout` (the *only* conversion from
  the node-container spec to the run-arg layout) lives in `podman.go`.
* `PodmanEngine.runGatekeeper` builds its `SessionMountLayout` inline in `podman.go`.

Blueprint §2 explicitly lists both conversions. Editing them is two added struct fields, purely
mechanical; omitting them would make the frozen "container emission" contract unreachable from
`worker/runner`. Implemented minimally and called out here per hard constraint 6.

## R4 — Resource flag spelling at `HEAD`

The blueprint's illustrative `--cpus=4 --memory=16g` does not match today's `buildRunArgs`, which
emits two separate arguments per value (`--cpus`, `4`, `--memory`, `16g`) and only when
`Sandbox.Resources` is explicitly configured. The byte-identical-behaviour requirement wins:
this slice leaves the spelling untouched and adds no scheduler-derived caps. The blueprint's
intent ("never turn reserve values into hard caps") is already satisfied by the explicit-only
code path, and a test pins it.

## R5 — CDI safety

`nvidia.com/gpu=<id>` is passed as a single argv element (never through a shell), so the only
remaining injection surface is the id itself. The id is therefore validated against the frozen
`^[A-Za-z0-9_.:-]+$` before any flag is produced; a violation aborts arg building with an error
rather than dropping the device silently (a silent drop would let the container start with a
*broader* GPU view than the ledger, which is the exact failure this slice prevents).

`apple`/`gpu` devices are filtered out: Apple silicon has unified memory and no CDI vendor spec,
so no flag must ever be emitted for them.

## R6 — Host env isolation

`HostEngine.Exec` and `HostSessionLauncher.Launch` both derive their child env from
`SanitizeHostBaseEnv(e.baseEnv())`, which strips `SOFA_*` secrets but deliberately keeps ordinary
variables — including an inherited `CUDA_VISIBLE_DEVICES`. On Linux the parent's value would let
a CPU-only host node see every card on the box. `WithHostDeviceEnv` therefore performs a
case-insensitive replacement (reusing the existing `mergeHostEnv`) instead of a plain append: the
last assignment wins for `execve`, but a duplicated key in `cmd.Env` is ambiguous and would leak
on platforms where the first entry wins. Setting `CUDA_VISIBLE_DEVICES=""` (rather than omitting
the key) is required so the CUDA runtime sees *zero* devices instead of "unset ⇒ all devices".

Non-Linux returns `nil`/unchanged base so macOS/Windows host runs keep their current env; the
blueprint scopes host isolation to Linux only.

## R7 — Layer direction

`AllocatedDevice` lives in `internal/sandbox/spec` (a leaf package already imported by
`actor/registry`, `actor/node`, `worker/runner` and `sandbox/runtime`). Putting it in
`actor/registry` would force `sandbox/runtime` (the innermost adapter) to import an actor
package, inverting the dependency direction of AGENTS.md §5. All new fields reuse the existing
`json` tags with `omitempty`, so old control-plane/worker pairs keep a byte-identical wire
payload when no allocation exists.

## R8 — Allocation seeding is deliberately out of scope

`ProcessRegistryActor.ClaimSlot` (`internal/actor/registry/actor.go`) builds `SlotLease` and
returns `ClaimSlotResp`; today it fills neither `AllocatedDevices` field because no device
allocator exists yet (`grep -rn AllocatedDevices` was empty before this slice). Slices 058
(`wontonsched` allocation), 059 and 066 own the decision of *which* devices a node gets, and the
`065` blueprint freezes only the transport. `internal/actor/registry/actor.go` is therefore
intentionally untouched (it is outside this slice's allowlist): the fields are additive and
serialise as absent, so a pre-065 `ClaimSlotResp` and a 065 worker interoperate byte-identically.
Seeding `claim.AllocatedDevices` (and persisting it on `SlotLease`) is the single wiring step 058
must add; `resolveAllocatedDevices` already prefers the claim over the dispatch copy.

## R9 — Deviations accepted

| # | Blueprint says | Reality | Resolution |
|---|----------------|---------|------------|
| D1 | `--cpus=4 --memory=16g` reserve shape | Existing code emits `--cpus`, `4` (two argv entries) from `Sandbox.Resources` | Unchanged; a test asserts no `--cpus`/`--memory` is ever derived from a device allocation |
| D2 | only `spec.go`/`sidecar.go` emit flags | `buildRunArgs` is only reachable via `PodmanEngine`, which must forward the allocation from `NodeContainerSpec`/`GatekeeperRunSpec` into the layout | `internal/sandbox/runtime/podman.go` (two field literals) was added to the edit set |
| D3 | `host_qc.go` is a host-exec call site | The file contains no `GatekeeperRunSpec`/`SessionMountLayout` and performs no host exec | No change needed; the gatekeeper host env is applied centrally in `HostEngine.RunGatekeepers` |
| D4 | `merge_primitive.go` overlays device env | `MergeCandidateRequest` had no allocation; the merge actor owner is `adhoc-issue-16-merge-run-deadlock` | Implemented (QC-002): the field is added to `runner.MergeCandidateRequest` + `daemon.RunMergeCandidateRequest`, forwarded into the merge gatekeeper `GatekeeperRunSpec`, plus the single producer line `AllocatedDevices: slices.Clone(claim.AllocatedDevices)` in `internal/actor/merge/actor.go` (`buildRunMergeCandidateRequest`). Tests: `TestExecuteMergeCandidateForwardsAllocatedDevices`, `…WithoutAllocationKeepsGatekeepersUnaltered` |
| D5 | `NodeContainerLayout`/session layout "if threaded" | `NodeContainerLayout` (the function) returns `SessionMountLayout`; `buildRunArgs` consumes exactly that | `AllocatedDevices` was added to `SessionMountLayout`, `NodeContainerSpec` and `GatekeeperRunSpec` |
| D6 | device IDs may contain `/` (MIG) | `--device` values are passed as raw argv; `/` and `:` are legal for CDI names but `,` and shell metacharacters are not | Validator is `^[A-Za-z0-9_.:-]+$`: MIG UUIDs like `MIG-3f1a9c2e.0` pass, `MIG-GPU-.../1/0` is rejected as unsafe |
| D7 | slice brief allowlist lists no `internal/cli/**` file | QC-012 established that the concrete adapter installed as `daemon.Options.Registry` in both production start modes lives in `internal/cli/server_cmd.go` (`daprControlPlaneAdapter`, passed from `worker_cmd.go:181` and `server_cmd.go:347`); without a `ListProcesses` method on it, every production one-shot resolved no devices | Edited as a **QC-directed deviation** mandated by QC-012's repair hint ("expose ListProcesses on the production registry adapter"): one forwarder to `daemon.ListSlotLeases` plus a `var _ daemon.LeaseLister` compile-time guard. No other CLI behaviour changed |

## R10 — QC-002 repair: one-shot lease transport

The frozen blueprint §1 requires per-lease CDI flags on the one-shot merge, action-tool and
trap-probe launches, not just the node container. A granted allocation is now transported through
every one-shot surface that already exists in this slice's edit set:

| Surface | Carrier (file) | Test |
|---|---|---|
| node container | `NodeContainerSpec.AllocatedDevices` (`node_container.go`) | `TestRunnerForwardsAllocatedDevicesToEverySandboxBoundary` |
| merge gatekeepers | `runner.MergeCandidateRequest.AllocatedDevices` (`types.go`) → `GatekeeperRunSpec` (`merge_primitive.go`) | `TestExecuteMergeCandidateForwardsAllocatedDevices` |
| action `tool` one-shot | `OneShotContainerRunner.AllocatedDevices` → `SessionMountLayout` (`daemon.go`) | `TestOneShotContainerRunnerEmitsLeaseDeviceFlags`, `TestActionOneShotContainersInheritNodeLeaseDevices` |
| trap `probe` one-shot | same runner | `TestProbeOneShotContainersInheritNodeLeaseDevices` |

Producer wiring:

1. Merge actor → `daemon.RunMergeCandidateRequest.AllocatedDevices` from the `ClaimSlotResp` the
   actor already holds. This is the only line outside the nominal slice allowlist; it is additive
   (one struct literal field) and recorded here as a deliberate cross-slice touch.
2. Action/probe/trap requests are built by `internal/actor/run` (outside the write boundary) and
   carry no lease. The daemon therefore resolves the grant from the control plane rather than from
   local state: `resolveOneShotDevices` reads `ProcessRegistryActor.ListProcesses` and matches the
   epoch-keyed live slot lease `runID/nodeAddr/e<epoch>` (the same key `NodeActor` claims). This is
   the authoritative owner of the grant, so the answer is identical on every worker and cannot go
   stale: a released epoch, a different node and a different run all yield no devices. Precedence:
   explicit request field (merge) → matching live lease → none. See R14.
3. `Options.ActionContainerRunnerFactory` is the injection seam used to observe the resolved
   allocation without a container runtime.

## R11 — QC-003 repair: privileged nesting fails closed

A privileged sidecar shares the host device namespace, so `--device nvidia.com/gpu=<ID>` cannot
constrain what the nested engine reaches. Instead of claiming an isolation that does not exist,
`BuildSidecarRunArgs` now rejects the unsupported combination (privileged + allocation) with an
explicit error and emits no argv. Supported (non-privileged) nesting keeps the per-device flags
unchanged, and an unallocated privileged sidecar keeps today's byte-identical argv.

Tests: `TestBuildSidecarRunArgsRejectsPrivilegedNestingWithAllocation`,
`TestBuildSidecarRunArgsPrivilegedWithoutAllocationKeepsBaseline`,
`TestBuildSidecarRunArgsUnprivilegedNestingEmitsCDIFlags`.

## R12 — QC-004 repair: single allocation carrier

`StartOrResumeReq` had accidentally gained an `allocated_devices` wire field that
`mergeDispatchSpec` never read (a value accepted by the API would be silently discarded). The field
is removed; `DispatchSpec` is the only carrier, and
`TestOnlyDispatchSpecCarriesAllocation` (reflection over JSON tags) keeps it that way.

## R13 — QC-005 / QC-006 repairs: command-boundary and teardown determinism

* QC-005: AC2.7 is now pinned at the command boundary, not just at helper return values.
  `TestHostEngineGatekeeperChildSeesLeaseDeviceEnv` runs a real shell command through
  `HostEngine.RunGatekeepers` with an inherited `CUDA_VISIBLE_DEVICES=7,8,9` and asserts the child
  observes the leased ids (and exactly `""` for a CPU-only lease).
  `TestToolExecForContainerHostDispatch…` exercises a production-style
  `ToolExecFactory` (`NewPodmanContainerExec` with a blank container id) and asserts the child
  environment. Both were mutation-checked: removing the overlay turns them red.
* QC-006: both daemon passthrough tests now wait on a `signallingReporter` that closes only after
  the node task has flushed its log archive (`pipeline.FlushAndClose` precedes
  `ReportNodeOutcome`), with a bounded 30 s timeout. Verified at `-count=40` and
  `-race -count=20`.

## R14 — QC-007 / QC-008 / QC-009 / QC-011 repairs

### QC-007 — one-shot authority replaces the daemon memo

The memo introduced for QC-002 was unsound exactly as QC described: it skipped empty grants (so a
CPU-only successor epoch deployed the previous epoch's GPU), it could lend one node's cached
allocation to another node in the same run, and a cache entry outlives the lease because
`NodeActor` releases its lease on outcome. It is deleted. One-shots now resolve their allocation
from the authoritative producer:

* `resolveOneShotDevices` (`internal/worker/daemon/daemon.go`) probes an optional `leaseLister`
  capability (so existing registry fakes stay source-compatible), lists the live leases and returns
  the devices of the lease whose key equals `fmt.Sprintf("%s/%s/e%d", runID, nodeAddr, epoch)` —
  the same key `NodeActor` claims. There is no historical and no cross-node fallback: an exact miss
  fails closed with no devices.
* An empty grant is authoritative and yields no devices, so a CPU-only epoch can never inherit a
  GPU from its predecessor.
* The merge path never consults a node lease at all; it uses only its own claim
  (`cloneAllocatedDevices(req.AllocatedDevices)`).

Tests: `TestActionOneShotResolvesAuthoritativeLease`,
`TestActionOneShotHasNoDevicesWithoutAuthoritativeLease` (no lease / successor epoch / other node /
other run), `TestActionOneShotFinalArgvForEpochFence` (final argv carries no
`nvidia.com/gpu=`), `TestProbeOneShotResolvesAuthoritativeLease`,
`TestProbeOneShotHasNoDevicesForEarlierEpoch`, `TestMergeCandidateUsesOnlyItsOwnClaim`.

### QC-008 — Linux host one-shots are lease-scoped after sanitisation

The action/tool and trap-probe handlers clone the configured `HostEngine` and replace `BaseEnv`
with a PATH/HOME allowlist, so a lookup-based injection cannot survive sanitisation. The overlay is
therefore applied inside `HostEngine.Exec`, last:

* `HostEngine` carries an unexported `allocatedDevices`/`deviceScoped` pair, produced only by the
  exported `WithAllocatedDevices` builder and preserved by the value clones the tool handler makes.
  Being opt-in keeps an unscoped engine from forcing an empty `CUDA_VISIBLE_DEVICES` over a
  per-call overlay (the runner's host tool path).
* `Exec` composes `SanitizeHostBaseEnv(BaseEnv)` → caller env map → device overlay, so neither an
  inherited parent value nor a tool `env_ref` can widen or hide the device set.
* `daemon.actionHostEngine(devices)` builds the scoped engine for both the action and the probe
  handler.

Tests: `TestHostActionChildSeesLeaseDeviceEnv` and `TestHostProbeChildSeesLeaseDeviceEnv` run a real
Linux child through the daemon and assert the child reports exactly the leased ids, and exactly
`""` when nothing is leased, despite the parent process advertising `CUDA_VISIBLE_DEVICES=7,8,9`.

### QC-009 — production-shaped, cross-worker coverage

The action/probe tests no longer seed and consume the allocation in one fake daemon:
`leaseRegistry` exposes `ListProcesses` so the grant lives where production keeps it, and
`TestActionOneShotResolvesLeaseOnNonOwningWorker` drives two independent daemons sharing a run id —
the lease-owning worker claims the node, a *different* worker executes the action — and asserts the
grant still reaches the one-shot. Stale and foreign grants are covered by
`TestActionOneShotHasNoDevicesWithoutAuthoritativeLease` and
`TestProbeOneShotHasNoDevicesForEarlierEpoch`. The host one-shot paths are asserted at the
subprocess boundary (previous section), not at argv.

### QC-002 (round 2) — the production hop is the registry lease, not `internal/actor/run`

QC's uphold required the grant to travel to a one-shot dispatched to any healthy worker. The
`internal/actor/run` request builders never hold a lease, so they cannot be the carrier without
inventing allocation state in the run actor. The registry lease is the control plane's own record
of the grant and is already epoch-fenced; reading it from the worker that actually runs the
one-shot delivers the allocation across workers without touching the forbidden packages. The
producer line in `internal/actor/merge/actor.go` is unchanged and remains the merge carrier.

### QC-011 — Tier 2 nested device visibility

`internal/sandbox/runtime/device_visibility_integration_test.go` (`//go:build integration`) starts
the *production* sidecar argv from `BuildSidecarRunArgs` against a real runtime using a
deterministic CDI fixture: two `nvidia.com/gpu` devices whose container edges bind test-owned
marker files to fixed paths, loaded through `--cdi-spec-dir` so the test never depends on the host
GPU inventory. It asserts the leased device is visible through the sidecar that hosts the nested
engine while the unleased one is not, and that an unallocated sidecar sees neither. The test skips
with an explicit reason when no `podman` binary, image, or `--cdi-spec-dir` support is available;
in this environment it skips (`podman is not installed`) and that skip is recorded here rather
than reported as verified.

### QC-012 — the production adapter, not the interface, had to expose the lease view

The `LeaseLister` probe was the right seam, but the adapter the CLI actually installs did not satisfy
it, so every shipped one-shot resolved `nil` while the allowlisted tests passed. Two adapters exist
and both are now conformant:

* `internal/cli/server_cmd.go` — `daprControlPlaneAdapter` is what `internal/cli/worker_cmd.go:181`
  and `internal/cli/server_cmd.go:347` pass as `daemon.Options.Registry`. It implemented only
  `RegisterProcess` / `Heartbeat` / `ReleaseSlot` (plus pubsub and outcome reporting), so the type
  assertion failed. It now implements `ListProcesses`, guarded by
  `var _ daemon.LeaseLister = (*daprControlPlaneAdapter)(nil)` so a future signature change fails
  the build instead of silently disabling isolation.
* `internal/worker/daemon/daemon.go` — `stubRegistryClient` (returned by `NewStubRegistryClient` and
  `NewDaprRegistryClient`, used by the actor integration tests) also now implements it, guarded the
  same way for the daemon-side type.

Both delegate to one shared reader, `daemon.ListSlotLeases(ctx, client, req)`, which returns an
error for a nil Dapr client or a stub without `ListProcesses` instead of panicking or reporting an
empty lease table. Note `registry.ClientStub.ListProcesses` is a *function field* populated by
`ImplActorClientStub`, not a method, which is why wrapping the stub required an explicit forwarder.

`LeaseLister` is exported (formerly `leaseLister`) purely so the CLI package can pin the conformance
assertion; it stays off the `RegistryClient` interface so existing fakes remain source-compatible.

**Degradation is now loud.** When the lease view cannot be read — no capability, an RPC error, or a
nil response — `resolveOneShotDevices` calls `Options.Warnf` (the daemon's existing non-fatal
degradation channel, wired to the command logger in production) naming the reason and the affected
`run/node` and epoch. A one-shot still runs grantless, which is safe (never an over-grant), but an
operator can no longer read "no `--device` flags" as "this execution leased no GPU".

### QC-013 — the shipped adapter is exercised, not a bespoke fake

`productionRegistryAdapter` builds `daemon.NewStubRegistryClient(&registry.ClientStub{ListProcesses: …})`,
i.e. the exact adapter type `NewDaprRegistryClient` returns, and the tests drive it through the real
`OneShotContainerRunner` with a captured `Exec`:

* `TestProductionRegistryAdapterEmitsActionLeaseDeviceFlags` — leased action argv is
  `nvidia.com/gpu=0`, `nvidia.com/gpu=1` in allocation order; unleased action argv has none.
* `TestProductionRegistryAdapterEmitsProbeLeaseDeviceFlags` — same for the trap probe
  (`nvidia.com/gpu=4`), and none when unleased.
* `TestHostActionChildSeesLeaseDeviceEnv` / `TestHostProbeChildSeesLeaseDeviceEnv` were switched from
  the test-only `leaseRegistry` to the shipped adapter, so the host `CUDA_VISIBLE_DEVICES` boundary
  is also proven through production wiring (leased → `0,1` / `4`, unleased → `""`, with the parent
  advertising `7,8,9`).
* `TestProductionRegistryAdapterWithoutListerCapabilityFailsClosed` — `NewDaprRegistryClient(nil)`
  grants nothing and does not panic.
* `TestOneShotWithoutLeaseViewWarnsOncePerRun` — the missing lease view is reported, naming
  `ListProcesses` and `run-1/build.step`.
* `TestListSlotLeasesFailsClosedWithoutClient` — the shared reader errors rather than pretending the
  lease table is empty.

`leaseRegistry` is retained for the resolution-logic tests; it is no longer the only lister, and no
test relies on it to model the shipped adapter.

### QC-014 — the summary states what shipped wiring actually establishes

`summary.md` is rewritten for this round: it names the production adapter that carries the lease
view, keeps the QC-011 skip explicit, and no longer implies that the registry lease alone made the
one-shot path work before the adapter exposed it.
