# Implementation Plan — Slice 194

## Approach

| File | Responsibility |
| :--- | :--- |
| `tests/chaos/composeutil/detect.go` | Env/lookpath/probe injection; `SOFA_CHAOS_COMPOSE` → `docker compose` → `podman compose` → `podman-compose` precedence |
| `tests/chaos/composeutil/compose.go` | `Runner`, pinned `-f`/`-p sofa-chaos` argv, `up`/`down`/`exec`/`logs`/`ps` |
| `tests/chaos/composeutil/toxiproxy.go` | Toxiproxy control API: readiness, proxy enable/disable blackhole, timeout toxic, reset |
| `tests/chaos/composeutil/*_test.go` | Hermetic detection/lifecycle/Toxiproxy tests with fakes and `httptest` |
| `tests/chaos/compose.yaml` | Three isolated subnets, per-node external `daprd`, Toxiproxy bridge, Consul, Redis, placement, VersityGW |
| `tests/chaos/config/dapr/config.yaml` | Minimal Dapr configuration |
| `tests/chaos/config/dapr/components/consul.yaml` | Official `nameresolution.consul` via `http://toxiproxy:18500` |
| `tests/chaos/config/dapr/components/redis-*.yaml` | Actor state store and pubsub via `toxiproxy:16379` |
| `tests/chaos/config/toxiproxy/toxiproxy.json` | `toxi_w1_dapr`, `toxi_w2_dapr`, `toxi_cp_dapr`, `toxi_placement`, `toxi_vgw`, `toxi_redis`, `toxi_consul` |
| `tests/chaos/fixtures/nvidia-smi.sh` | 8-line virtual GPU CSV + `/tmp/gpu-fault` degradation |
| `tests/chaos/compose_topology_test.go` | Daemon-free static enforcement of isolation/daprd/VersityGW/GPU/proxy invariants |
| `tests/chaos/fixtures_test.go` | Daemon-free 8-line/executable/healthy/fault assertions |
| `tests/chaos/network_selfcheck_test.go` | `//go:build chaos` live stack: five disconnect assertions + presigned/multipart S3 round trip |

## Key Design Decisions

1. **Consul + `DAPR_HOST_IP`/`DAPR_PORT` instead of `dns`.** Each node registers as
   `toxiproxy:<internal-grpc-port>`; a distinct `15000`/`15001`/`15002` makes every worker
   reachable only through its Toxiproxy proxy. `DAPR_HOST_IP=toxiproxy` makes the actor
   placement host address a proxy alias as well.
2. **Placement and Redis/Consul also transit Toxiproxy.** `toxi_placement`, `toxi_redis` and
   `toxi_consul` keep the "only Toxiproxy bridges subnets" rule true for every flow, not just
   the worker data plane.
3. **VersityGW signs and serves the same host.** `cp-node` signs against
   `http://toxiproxy:17070` and the test replays the URL with `Host: toxiproxy:17070` while
   dialing the host-published port, proving the SigV4 host binding that zero-credential
   workers rely on.
4. **GPU fake lives only in the mount.** The read-only `nvidia-smi` stub emits the exact
   `--query-gpu=index,uuid,name,memory.total,mig.mode.current` CSV shape; the fault branch
   emits `Unknown Error`, which `nib/sysinfo`/`devicehealth` already treat as unhealthy.
5. **Build tag `chaos` for daemon-dependent assertions.** Default `go test ./...` stays
   hermetic; the self-check is compile-verified with `go test -tags=chaos -c`.
6. **Iron rule 3.** Assertion ⑤ (stale checkpoint/settlement rejection) is a separate
   `Pending` subtest bound to Stage-D slices `202`–`204`, activated by slice `216`. No
   Stage-D logic is pre-empted here.

## Constitution Check

- **I / II Spec-first + TDD**: spec/plan/tasks precede code; hermetic tests preceded/cover
  every helper and static invariant.
- **III Pure core / real boundaries**: composeutil isolates CLI/HTTP boundaries; topology
  facts are pure YAML/JSON tests; the live suite uses real Compose/Toxiproxy/VersityGW.
- **IV Runtime enforcement**: subnet membership and `network_mode` absence are asserted, not
  prompt-trusted; presign host binding is verified by replay.
- **VI Surgical sizing**: scope limited to `tests/chaos/**` and `specs/194-*/**`; no
  production package touched.

## Complexity Tracking

No exceptions. Test helper functions stay small and readable; production `funlen`/`gocognit`
gates are unaffected because no production Go file is modified.

## Verification

- `go test ./tests/chaos/... -count=1` (hermetic default suite)
- `go test -tags=chaos -c -o /tmp/chaos194.test ./tests/chaos` (live suite compiles)
- `go vet ./tests/chaos/...`
- `go run ./scripts/check-go-quality.go`

## Risks & Mitigations

- **No container daemon in the Podman sandbox.** The live suite is compile-verified and the
  daemon-free topology/fixture suite is executed; host-side `-tags=chaos` status is recorded
  in the summary.
- **Compose backend variance.** Detection is injected and unit-tested; `-f`/`-p` argv is
  pinned; standalone `podman-compose` is accepted on presence to tolerate older releases.
- **YAML comment literals tripping guard tests.** Forbidden literals (`network_mode`,
  `--nometa`) are asserted on parsed structure and absence in wiring, while comments avoid
  the exact tokens.
