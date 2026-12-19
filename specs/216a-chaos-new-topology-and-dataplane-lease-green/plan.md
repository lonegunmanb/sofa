# Plan — Slice 216a

## Approach

Test-harness-only change. Rewrite `tests/chaos/compose.yaml` to the external Stage 13
topology (including `dapr-scheduler`, `toxi_scheduler`, and Dapr Configuration-based
Consul name resolution), pin it in `compose_topology_test.go`, implement the previously
skipped stale-checkpoint assertion in `network_selfcheck_test.go`, remove the three
data-plane/lease entries from the pending matrix while keeping their full assertion
bodies, and fix the supporting harness seams uncovered by live execution (real compose
kill, dual-shape worker decode, POSIX GPU stub, bucket provisioning, dual-proxy
blackhole, `include_dead=true`, and slice-202 early-closure semantics).

## Old-Path Parity Table

| Old flag / caller / field | New destination |
| :--- | :--- |
| `cp-node` `sofa server --dapr-grpc-port 50001` | `cp-node` `/usr/local/bin/nib server --dapr-grpc-port 50001 --internal-listen 127.0.0.1:50050 --listen 0.0.0.0:8080` (published `18080:8080`) |
| `cp-node` daprd `--app-port 50050` | Unchanged: targets `nib server --internal-listen 127.0.0.1:50050` in the same container |
| `cp-node` `--api-token chaos-api-token` | Unchanged flag name on `nib server` (`--api-token chaos-api-token`) |
| `cp-node` `--s3-endpoint/--s3-force-path-style/--s3-bucket/--s3-region` | Unchanged flags on `nib server` (blob flags in `cmd/nib/flags.go`) |
| `worker-1/2` `sofa worker --max-concurrency 1 --app-api-token` | `nib worker --app-id worker-N --listen 127.0.0.1:8081 --dapr-grpc-port 50001 --state-dir /var/lib/sofa-worker --max-concurrency 1 --app-api-token ... --executor-plugin /usr/local/bin/sofa-executor` |
| `worker-1/2` daprd `--app-port 8081` | Unchanged: targets `nib worker --listen 127.0.0.1:8081` |
| `worker-1/2` read-only `nvidia-smi` stub volume | Kept unchanged (`./fixtures/nvidia-smi.sh:/usr/local/bin/nvidia-smi:ro`) |
| Legacy `sofa server` control-plane endpoint | New `sofa-cp` service: `sofa server --nib-endpoint http://cp-node:8080` with its own `daprd` (app-id `sofa-cp`, internal gRPC `15003`, app-port `50050`) on `cp_net`, published `18081:8080` |
| `SOFA_CHAOS_CP_API=http://127.0.0.1:18080` | Unchanged: still reaches `nib server` public API (`/healthz`, `/api/v1/workers`, `/api/v1/tasks`) |
| `SOFA_CHAOS_CP_DAPR_HTTP=http://127.0.0.1:13500` | Unchanged: still reaches `cp-node` daprd HTTP, now fronting nib `TaskActor` / `ProcessRegistryActor` |
| Five `NIB_*` fast-clock env vars | Kept on `cp-node`, `worker-1`, `worker-2`, and forwarded to `sofa-cp` |
| Toxiproxy proxies `toxi_cp_dapr` / `toxi_w1_dapr` / `toxi_w2_dapr` | Unchanged upstreams (`cp-node:15000`, `worker-1:15001`, `worker-2:15002`); JSON rewritten as top-level array for Toxiproxy 2.11 `-config` |
| Missing `sofa-cp` Dapr proxy entry | Added `toxi_sofa_cp_dapr` (`0.0.0.0:15003 -> sofa-cp:15003`) and `toxi_scheduler` (`0.0.0.0:15006 -> dapr-scheduler:50006`) |
| Consul name resolution via `config/dapr/components/consul.yaml` | Removed component; moved into `config/dapr/config.yaml` `spec.nameResolution.component: consul` with `toxiproxy:18500` client and local agent check |
| External `daprd` without actor reminder scheduler | `daprd --scheduler-host-address toxiproxy:15006` + `dapr-scheduler` service on `cp_net` with `scheduler_data` volume |
| `TestNetworkBlackholeSelfCheck` disabling only `toxi_w1_dapr` | Disables both `toxi_cp_dapr` (heartbeat egress) and `toxi_w1_dapr` (reverse probe/ping ingress) |
| `fetchWorkerStatus` `/api/v1/workers` | `/api/v1/workers?include_dead=true` so the `DEAD` transition is observable |
| `killChaosService` `sh -c "kill -9 1"` | `composeutil.Backend.Kill` (`compose kill <service>`, SIGKILL from outside the PID namespace) |
| `chaosWorkerRow` flat `devices[]`/`resources` only | `UnmarshalJSON` accepts both nib nested `devices[].instances[]`+flat counters and sofa-cp flat `devices[]`+nested `resources`, pinned by `TestChaosWorkerRowDecodesNibAndControlPlaneShapes` |
| GPU stub `#!/usr/bin/env bash` | POSIX `#!/bin/sh` + `set -eu`; `fixtures_test.go` executes through `sh` so alpine workers can run it |
| S3 bucket created only inside `TestVersityGWPresignedRoundTrip` | `upStack` calls `provisionChaosBucket` through host-published VersityGW endpoint before any test |
| Closed-claim chaos checks expecting `Released=true` for early closure | Pin slice-202 `ReleaseClosed` contract: `err == nil`, `Released=false`, tombstone proven by `assertClaimClosed` / closed-reason delayed claim |
| `t.Skip` in `TestNetworkBlackholeSelfCheck/05_stale_checkpoint_rejected` | Replaced by `assertStaleCheckpointRejected` using `TaskActor` stale `(Generation, Attempt, LeaseID)` checkpoint |
| Pending matrix entries for stale/closed-claims/out-of-order | Removed from matrix; tests activated; matrix bound to remaining 2 entries |

## Files

- `tests/chaos/compose.yaml`
- `tests/chaos/compose_topology_test.go`
- `tests/chaos/config/toxiproxy/toxiproxy.json`
- `tests/chaos/config/dapr/config.yaml` (name-resolution config)
- `tests/chaos/config/dapr/components/consul.yaml` (deleted; moved into `config.yaml`)
- `tests/chaos/composeutil/compose.go`, `tests/chaos/composeutil/compose_test.go`
- `tests/chaos/fixtures/nvidia-smi.sh`, `tests/chaos/fixtures_test.go`
- `tests/chaos/baseline_regression_test.go`
- `tests/chaos/network_selfcheck_test.go`
- `tests/chaos/pending_scenarios_test.go`
- `tests/chaos/README.md` (documentation sync)
- Gate compliance (gofmt-only, no behavior change): `internal/worker/runner/archive_qc_regression_test.go`
  and `internal/worker/runner/scenario06_taskworker_test.go` were already unformatted in the
  base commit and made `go run scripts/check-go-quality.go` fail at its gofmt stage; only
  whitespace alignment was applied so the required quality gate can run to completion.

## Live Verification

Run from the repository root with the composed chaos image and base images loaded into the
local container engine:

```bash
SOFA_CHAOS_IMAGE=localhost/sofa-chaos-stage13:216a \
SOFA_CHAOS_REDIS_IMAGE=docker.io/library/redis:7-alpine \
SOFA_CHAOS_CONSUL_IMAGE=docker.io/hashicorp/consul:1.20 \
SOFA_CHAOS_DAPR_IMAGE=docker.io/daprio/dapr:1.15.0 \
SOFA_CHAOS_VERSITYGW_IMAGE=docker.io/library/versitygw:latest \
SOFA_CHAOS_TOXIPROXY_IMAGE=docker.io/library/toxiproxy:2.11.0 \
NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms \
NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms \
NIB_REGISTRY_PROBE_INTERVAL=400ms \
NIB_REGISTRY_DEAD_THRESHOLD=2 \
NIB_OUTBOX_RETRY_BASE=200ms \
go test -tags=chaos ./tests/chaos -count=1 -v -timeout 10m \
  -run 'TestNetworkBlackholeSelfCheck|TestBaselineGPUCardLossDegradation|TestPendingStaleAttemptLateWriteIsolation|TestPendingClosedClaimsThreePathClose|TestPendingOutOfOrderClaimRelease'
```

Observed live results are recorded in `/.sofa/artifacts/summary.md`.
