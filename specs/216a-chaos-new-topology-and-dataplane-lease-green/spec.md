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
