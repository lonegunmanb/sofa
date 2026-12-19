# Stage 13 chaos suite

This directory is the Stage-A baseline for Stage 13. It contains three layers:

| Layer | Build tag | Needs a container daemon | What it proves |
| :--- | :--- | :--- | :--- |
| `compose_topology_test.go`, `fixtures_test.go`, `composeutil/*_test.go` | none | no | The multi-subnet Dapr/Toxiproxy/VersityGW topology, the 8-line `nvidia-smi` stub, and the Compose detection/lifecycle wiring are pinned as executable facts. |
| `network_selfcheck_test.go` (slice 194) | `chaos` | yes | Five blackhole behaviours plus the VersityGW presigned/multipart round trip. |
| `baseline_regression_test.go` (slice 195) | `chaos` | yes | The hard anti-regression gate: dual-machine full-load admission, virtual-GPU isolation, GPU card-loss degradation, `kill -9` takeover, blackhole takeover, Redis blip recovery, fast-clock timing. |
| `pending_scenarios_test.go` (slice 195; activated through 216a) | `chaos` | yes | The activated data-plane/lease scenarios plus the remaining explicit `Pending` protocol scenarios bound to their transition slices. |

Untagged `go test ./...` stays hermetic. Everything that needs Compose is behind `//go:build chaos`.

## Prerequisites

- A Docker or Podman daemon reachable from the test host, plus one of: `docker compose`,
  `podman compose`, `podman-compose` (or set `SOFA_CHAOS_COMPOSE` to the full command).
- `SOFA_CHAOS_IMAGE` must contain `daprd`, `nib`, `sofa` and `sofa-executor`.
- The worker image must **not** ship a nested `docker`/`podman` CLI. That keeps the worker a pure
  `host` node (skips the NVIDIA CDI gate) and lets the read-only `nvidia-smi` stub drive the real
  probe.
- The read-only stub is mounted at `/usr/local/bin/nvidia-smi` and reports two virtual A100 cards
  per worker. Touching `/tmp/gpu-fault` inside a worker makes its next probe report a lost card.

## Running the suite

```bash
# hermetic/default
go test ./tests/chaos -count=1

# full live stack (all chaos scenarios, including the Pending skips)
go test -tags=chaos ./tests/chaos -count=1 -v

# only the Stage-A anti-regression gate
go test -tags=chaos ./tests/chaos -count=1 -v -run 'TestBaseline'

# only the Pending list (shows every skip message and transition slice)
go test -tags=chaos ./tests/chaos -count=1 -v -run 'TestPending'
```

`SOFA_CHAOS_DISABLE=1` skips the live stack entirely. Use it when you only want the daemon-free
topology/fixture tests.

Compose is detected in this order: `SOFA_CHAOS_COMPOSE`, `docker compose`, `podman compose`,
`podman-compose`. The topology is pinned to project `sofa-chaos` with
`-f tests/chaos/compose.yaml`.

### Endpoint overrides

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `SOFA_CHAOS_CP_API` | `http://127.0.0.1:18080` | Public control-plane API (`workers`, `healthz`) |
| `SOFA_CHAOS_CP_DAPR_HTTP` | `http://127.0.0.1:13500` | Host-published `cp-node` `daprd` HTTP port used for actor calls |
| `SOFA_CHAOS_TOXIPROXY_API` | `http://127.0.0.1:8474` | Toxiproxy control API |
| `SOFA_CHAOS_API_TOKEN` | `chaos-api-token` | Public API bearer token |
| `SOFA_CHAOS_S3_*` | see `network_selfcheck_test.go` | VersityGW bucket/keys/endpoints |

## How baseline scheduling is driven

The Stage-A topology deliberately has no Git remote or HCL workload mount, so a full `sofa`
run cannot be executed there. Slice 195 therefore drives the **real admission engine**:
`ProcessRegistryActor.ClaimSlot` / `ReleaseSlot` over the standard Dapr actor HTTP contract
(`POST /v1.0/actors/ProcessRegistryActor/global/method/{ClaimSlot,ReleaseSlot}`), and observes
`GET /api/v1/workers`. This is the same path the legacy `NodeActor` uses; a grant carries the
chosen worker, lease key, CPU/memory and assigned device IDs, and the workers view exposes
capacity, active leases, pending queue depth and expanded device health.

`cp-node` runs the standalone `nib server` (`--listen 0.0.0.0:8080 --internal-listen
127.0.0.1:50050`) with its `daprd --app-port 50050`, the internal Dapr callback listener. The public
router answers `404` for `/v1.0/actors/*`, so 8080 cannot serve actor traffic. `worker-1` and
`worker-2` run `nib worker --executor-plugin /usr/local/bin/sofa-executor`. A separate `sofa-cp`
service (`sofa server --nib-endpoint http://cp-node:8080`, published on `18081:8080`) exercises the
pure control-plane mode with its own Dapr sidecar. This is a harness correction inside
`tests/chaos/**`, not a production change.

A standalone `dapr-scheduler` service on `cp_net` backs actor reminders (liveness sweeps and
outbox retries). Every external `daprd` connects to it through Toxiproxy's `toxi_scheduler` proxy
(`toxiproxy:15006 -> dapr-scheduler:50006`), keeping Toxiproxy as the only cross-subnet bridge.
`upStack` provisions the `sofa-chaos` S3 bucket through the host-published VersityGW endpoint
before any test submits a task.

Workers are identified by `app_id` (`worker-1` / `worker-2`), never by process UUID: a restarted
worker self-fences to a fresh process id, and its old record stays `HEALTHY` until the liveness
sweep marks it `DEAD`. Baseline helpers wait for exactly one healthy row per app before asserting
capacity or devices. Observing a `DEAD` row also requires `GET /api/v1/workers?include_dead=true`,
because the public list endpoint hides dead workers by default.

Network blackhole self-checks disable both `toxi_cp_dapr` and `toxi_w1_dapr`: heartbeats travel
from the worker through the control-plane sidecar proxy (`toxi_cp_dapr`), while reverse probes and
`InvokeMethod` checks enter the worker through `toxi_w1_dapr`.

## Fast clock

All five overrides are bounded by `nib/actor/registry` and `nib/actorrt`; unset, malformed,
non-positive or out-of-range values fall back to the `4737adb` production defaults. Compose passes
them through to `cp-node`, `worker-1` and `worker-2`; an unset host variable expands to empty and
the container uses the default.

| Variable | Production default | Design fast value |
| :--- | :--- | :--- |
| `NIB_REGISTRY_HEARTBEAT_INTERVAL` | `5s` | `400ms` |
| `NIB_REGISTRY_SUSPECT_TIMEOUT` | `15s` | `1200ms` |
| `NIB_REGISTRY_PROBE_INTERVAL` | `3s` | `400ms` |
| `NIB_REGISTRY_DEAD_THRESHOLD` | `3` | `2` |
| `NIB_OUTBOX_RETRY_BASE` | `5s` | `200ms` |

```bash
export NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms
export NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms
export NIB_REGISTRY_PROBE_INTERVAL=400ms
export NIB_REGISTRY_DEAD_THRESHOLD=2
export NIB_OUTBOX_RETRY_BASE=200ms
export SOFA_CHAOS_FAST_CLOCK=1
go test -tags=chaos ./tests/chaos -count=1 -v -run 'TestBaselineFailoverTiming'
```

The timing test is skipped unless `SOFA_CHAOS_FAST_CLOCK=1`. When enabled it kills a leased
worker, waits for `DEAD`, restarts it and waits for `HEALTHY`, then emits:

```
CHAOS_BASELINE_TIMING failover=<duration> restart=<duration> heartbeat=<v> suspect=<v> probe=<v> dead_threshold=<v>
```

Failover detection is asserted `<= 30s` so a broken fast-clock passthrough fails loudly. Slice 216
uses the recorded values to freeze the final 60-second fast-suite budget (~2 second takeover
target) and to replace this ceiling with the calibrated threshold.

GPU card-loss degradation uses the real probe but is applied on a fresh worker boot: the
read-only stub's fault row carries a distinct UUID, while `devicehealth.OverlayHealth`
intentionally preserves cached cards it can no longer identify. Restarting the worker is the
observable, production-faithful "card disappeared at probe time" path.

## Baseline gate (must stay green for Stage B–H)

| Test | Slice-195 assertion | Owner |
| :--- | :--- | :--- |
| `TestBaselineDualMachineFullLoadScheduling` | Two claims land on distinct workers (`max_concurrency=1`); a third is queued; releasing both drains the queue | baseline |
| `TestBaselineVirtualGPUCardIsolation` | Two GPU claims land on distinct workers, one device each, from that worker's own healthy set | baseline |
| `TestBaselineGPUCardLossDegradation` | `/tmp/gpu-fault` + reboot reports zero healthy GPUs, no GPU placement, then two healthy GPUs after recovery and a successful GPU lease | baseline |
| `TestBaselineKill9Takeover` | `kill -9` purges the lease on `DEAD`, the replacement runs on the survivor, the restarted worker is healthy and schedulable | baseline |
| `TestBaselineBlackholeTakeover` | `toxi_w1_dapr`/`toxi_w2_dapr` blackhole produces `DEAD` + purge + takeover; restore re-registers the worker | baseline (complements slice 194) |
| `TestBaselineRedisBlipRecovery` | `toxi_redis` disable/enable leaves `/healthz` up and a retried claim is granted | baseline |
| `TestBaselineFailoverTiming` | Emits `CHAOS_BASELINE_TIMING` under `SOFA_CHAOS_FAST_CLOCK=1` | baseline → calibration for 216 |
| `TestBaselineZZStackResetForSiblingSuites` | Tears the project down with volumes and brings it back up after the restart-heavy gate | baseline hygiene |

Every baseline test releases its leases in `t.Cleanup`, including queued claims, so one failure
cannot poison the next test.

The legacy registry keeps `DEAD` process records for 24h, and a restarted worker rotates to a new
process id. To keep slice 194's app-id-scoped live helpers unambiguous when the whole tagged suite
runs in one binary, `TestBaselineZZStackResetForSiblingSuites` runs last among the baseline tests and
does `compose down --volumes` + `up`, so every sibling suite starts from a pristine registry.

## Pending matrix (explicit, never silently skipped)

Each `Pending` test starts with `t.Skip("Pending: … — transition slices <A>/<B>; activated by
slice 216")` and contains the complete assertion body. `TestPendingScenarioMatrixIsFullyBound`
is daemon-free and fails if an entry is missing, duplicated, or unbound.

| Test | Transition slices | What must become true |
| :--- | :--- | :--- |
| `TestPendingAckTaskTerminalPreventsRerun` | `203` + `207` | `TerminalReceipt` survives a control-plane crash; ACK is idempotent; re-submit never reruns |
| `TestPendingDecisionDoubleKeyResume` | `204` | A wrong `DecisionID` or non-increasing `ControlVersion` is rejected; the exact pair queues `Attempt+1` |

Activation rule: do not delete or comment out a `Pending` entry. When its transition slice lands,
remove the `t.Skip` line only; slice `216` is the final all-green gate.

## Activated data-plane / lease scenarios (slice 216a)

Slice 216a switched the topology to standalone `nib server` + `nib worker` +
`sofa server --nib-endpoint` and moved these three data-plane/lease scenarios into the live
passing set:

| Test | Transition slices | Assertion |
| :--- | :--- | :--- |
| `TestPendingStaleAttemptLateWriteIsolation` | `202` + `203` | A stale `(Generation, Attempt, LeaseID)` checkpoint/terminal is rejected and cannot advance `CheckpointSeq` |
| `TestPendingClosedClaimsThreePathClose` | `202` | `ReleaseFreed`, `ReleaseReservation`, `ReleaseClosed` all write `ClosedClaims`; every replayed `ClaimKey` is denied (`ReleaseClosed` tombstones early and returns `Released=false`) |
| `TestPendingOutOfOrderClaimRelease` | `202` | A delayed claim after its close never resurrects a lease |

The fifth network-blackhole self-check (`05_stale_checkpoint_rejected`) also now asserts stale
checkpoint rejection against the nib `TaskActor` instead of skipping.

## Activated Outbox scenarios (slice 207)

Slice 207 moved these two scenarios out of the `Pending` matrix into the live passing set:

| Test | Slice | Assertion |
| :--- | :--- | :--- |
| `TestPendingOutboxFirstCrashRecovery` | `207` | A typed deterministic `nib.demo.v1` submission accepted by `TaskActor` is never lost by a `cp-node` crash; replay is idempotent and delivery settles once |
| `TestPendingOutboxSurvivesRedisFlash` | `207` | A typed `nib.demo.v1` task reaches `RUNNING`, crosses a `toxi_redis` flash, and adopts exactly one `TerminalReceipt` |

Both live scenarios call `requireChaosTaskActorStack` first: they probe `TaskActor.GetTask` and
require a `HEALTHY` worker advertising `nib.demo.v1`. They submit through the public
`POST /api/v1/tasks` contract (typed `SubmitTaskReq` with deterministic
`model.TaskID(owner, generation)`) so the server both verifies `TaskActor` acceptance and
tracks the task with its Dispatcher. A missing task after the fault is a hard failure; the
crash scenario never accepts an empty recovery.

Slice 216a switched the live compose topology to the `nib server` / `nib worker` stack (with
`sofa-cp` as the pure control plane and `dapr-scheduler` for actor reminders), so the preflight
now runs against the real `nib` `TaskActor`, `nib.demo.v1` executor, and VersityGW/S3 wiring
rather than the legacy `sofa server` / `sofa worker` binaries.

The daemon-free contract suite in `outbox_contract_test.go` runs under plain
`go test ./tests/chaos`. It drives a real generated `TaskActor` over its Dapr actor HTTP shape
and proves:

- the legacy flat `task_id` / `chaos.probe.v1` payload is rejected and persists nothing;
- a typed deterministic `nib.demo.v1` `SubmitTaskReq` is accepted as `QUEUED`;
- a crash immediately after the first durable save recovers through the pre-armed Reminder and
  delivers the terminal Outbox row once;
- repeated retryable delivery failures keep the durable Outbox row until settlement; and
- a recovered task that is missing (`found=false` / not served) is a hard failure.

## Host-side verification

A sandbox without a Docker/Podman daemon can still verify everything except live execution:

```bash
go test ./tests/chaos -count=1                 # daemon-free topology/fixtures/composeutil + Outbox contract
go test -tags=chaos -c -o /tmp/chaos216a.test ./tests/chaos   # live suite compiles
go test -tags=chaos ./tests/chaos -count=1 -run TestPendingScenarioMatrixIsFullyBound
```

Live `-tags=chaos` execution must be run on a host with a container daemon against a
`TaskActor`-serving `nib` stack (slice `216` topology); the slice summary records that status
explicitly.
