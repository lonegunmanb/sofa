# Slice 216a — Chaos New Topology & Data-plane / Lease Green

## Goal

Switch the `tests/chaos` multi-subnet Compose topology to the Stage 13 standalone
architecture (`nib server` + `nib worker` with `sofa-executor` + `sofa server
--nib-endpoint`) and flip the three data-plane / resource-lease chaos scenarios from
explicit `Pending` skips to mandatory green assertions.

## Scope

- Update `tests/chaos/compose.yaml` and `tests/chaos/compose_topology_test.go` to pin
  the new topology:
  - `cp-node` runs external `daprd` (app-id `cp-node`, app-port `50050`, internal gRPC
    `15000`) plus `nib server` (public `:8080` published as `18080`, internal
    `127.0.0.1:50050`, S3 blob wiring through `toxiproxy:17070`).
  - `worker-1` / `worker-2` run external `daprd` (app-ports `8081`, internal gRPC
    `15001`/`15002`) plus `nib worker` (callback `127.0.0.1:8081`,
    `--executor-plugin /usr/local/bin/sofa-executor`), retaining the read-only
    `nvidia-smi` stub and avoiding nested container CLIs.
  - `sofa-cp` runs external `daprd` (app-id `sofa-cp`, internal gRPC `15003`) plus
    legacy-free control plane `sofa server --nib-endpoint http://cp-node:8080` on
    `cp_net`, with its own state volume and published port `18081:8080`.
  - Keep Toxiproxy as the only bridge across `cp_net` / `w1_net` / `w2_net`,
    VersityGW, Consul, Redis, Dapr placement, and the five fast-clock env passthrough.
  - Add a standalone `dapr-scheduler` service on `cp_net` (`scheduler_data` volume)
    and route every external `daprd` to it through Toxiproxy proxy `toxi_scheduler`
    (`toxiproxy:15006 -> dapr-scheduler:50006`), including `toxi_sofa_cp_dapr`
    (`15003`) for the added `sofa-cp` sidecar.
  - Move Consul name resolution into the Dapr `Configuration` (`nameResolution.component:
    consul`) because a `nameresolution.consul` Component is rejected by `daprd`, and
    store `config/toxiproxy/toxiproxy.json` in the top-level JSON array format required
    by Toxiproxy 2.11's `-config` loader.
- Supporting harness fixes under `tests/chaos/**` required for live execution:
  - `composeutil.Backend.Kill` (`compose kill <service>`) used by `killChaosService`
    because PID 1 ignores `kill -9 1` from inside its own PID namespace.
  - `chaosWorkerRow.UnmarshalJSON` accepts both the `nib server` workers projection
    (flat counters, `devices[].instances[]`) and the `sofa-cp` projection (nested
    `resources`, flat `devices[]`), pinned by `TestChaosWorkerRowDecodesNibAndControlPlaneShapes`.
  - `fixtures/nvidia-smi.sh` is POSIX `/bin/sh` compatible so the alpine-based chaos
    image can execute it; `fixtures_test.go` invokes it through `sh`.
  - `upStack` provisions the `sofa-chaos` S3 bucket through the host-published
    VersityGW endpoint so every live test is independent of
    `TestVersityGWPresignedRoundTrip`.
  - `TestNetworkBlackholeSelfCheck` disables both `toxi_cp_dapr` (worker heartbeat
    egress path) and `toxi_w1_dapr` (reverse ping/probe ingress), and
    `fetchWorkerStatus` queries `/api/v1/workers?include_dead=true` so the `DEAD`
    transition is observable.
- Update `tests/chaos/network_selfcheck_test.go`: step 05
  (`05_stale_checkpoint_rejected`) becomes a real assertion that a stale
  `(Generation, Attempt, LeaseID)` checkpoint is rejected against the new nib
  `TaskActor` and cannot advance `CheckpointSeq`.
- Update `tests/chaos/pending_scenarios_test.go`:
  - Activate `TestPendingStaleAttemptLateWriteIsolation`,
    `TestPendingClosedClaimsThreePathClose`, and
    `TestPendingOutOfOrderClaimRelease` by removing their `t.Skip` lines.
  - Remove those three entries from `pendingScenarioMatrix` and pin the remaining two
    (`TestPendingAckTaskTerminalPreventsRerun`, `TestPendingDecisionDoubleKeyResume`)
    in `TestPendingScenarioMatrixIsFullyBound`.
  - Align the early-closure assertions with the frozen slice-202 `ReleaseSlot`
    contract: `ReleaseClosed` writes the `ClosedClaims` tombstone and returns
    `Released=false`; the closed-claim confirmation is proven by the rejected replay
    (`assertClaimClosed` / closed-reason delayed claim) and lease absence.
- Keep all other pending/outbox tests and baseline helpers unchanged in behavior.

## Non-Goals / Forbidden

- No production code changes and no test backdoors.
- No weakening or deletion of assertions.
- No activation of control-plane Outbox/Ack/double-key pending scenarios (deferred to
  216b).

## Acceptance Criteria

1. Daemon-free `go test ./tests/chaos -count=1` passes, including
   `TestPendingScenarioMatrixIsFullyBound` with 2 remaining pending entries and the new
   topology facts.
2. `go test -tags=chaos -c ./tests/chaos` compiles.
3. Under the new topology, the five network-blackhole self-checks (step 05 now real),
   the baseline regression suite, and the 3 activated data-plane/lease scenarios are
   wired to pass without skips.
4. `go run scripts/check-go-quality.go` passes.
5. Live execution of the Stage 13 acceptance set passes with the local composed stack:
   `TestNetworkBlackholeSelfCheck`, `TestBaselineGPUCardLossDegradation`,
   `TestPendingStaleAttemptLateWriteIsolation`,
   `TestPendingClosedClaimsThreePathClose`, and `TestPendingOutOfOrderClaimRelease`.
