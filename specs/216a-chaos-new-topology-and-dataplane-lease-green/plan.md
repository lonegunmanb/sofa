# Plan — Slice 216a

## Approach

Test-harness-only change. Rewrite `tests/chaos/compose.yaml` to the external Stage 13
topology, pin it in `compose_topology_test.go`, implement the previously skipped
stale-checkpoint assertion in `network_selfcheck_test.go`, and remove the three
data-plane/lease entries from the pending matrix while keeping their full assertion
bodies.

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
| Toxiproxy proxies `toxi_cp_dapr` / `toxi_w1_dapr` / `toxi_w2_dapr` | Unchanged upstreams (`cp-node:15000`, `worker-1:15001`, `worker-2:15002`) |
| `t.Skip` in `TestNetworkBlackholeSelfCheck/05_stale_checkpoint_rejected` | Replaced by `assertStaleCheckpointRejected` using `TaskActor` stale `(Generation, Attempt, LeaseID)` checkpoint |
| Pending matrix entries for stale/closed-claims/out-of-order | Removed from matrix; tests activated; matrix bound to remaining 2 entries |

## Files

- `tests/chaos/compose.yaml`
- `tests/chaos/compose_topology_test.go`
- `tests/chaos/network_selfcheck_test.go`
- `tests/chaos/pending_scenarios_test.go`
- `tests/chaos/README.md` (documentation sync)
- Gate compliance (gofmt-only, no behavior change): `internal/worker/runner/archive_qc_regression_test.go`
  and `internal/worker/runner/scenario06_taskworker_test.go` were already unformatted in the
  base commit and made `go run scripts/check-go-quality.go` fail at its gofmt stage; only
  whitespace alignment was applied so the required quality gate can run to completion.
