# Feature Specification — Slice 194: multi-subnet Dapr + Toxiproxy + VersityGW chaos harness

## Summary

Stage 13 Stage-A baseline. Build a container-daemon-driven chaos harness that physically
separates the control plane from each worker with independent bridge subnets, makes Toxiproxy
the only cross-subnet bridge, runs an external `daprd` per node with `0.0.0.0` internal gRPC
listeners and distinct internal ports, serves object storage through VersityGW behind a
Toxiproxy proxy, and drives GPU health with a read-only `nvidia-smi` stub (no production test
backdoor). The harness exposes the §6.2 disconnect self-check and the `toxi_vgw` presigned
read/write verification.

## Goals

- `tests/chaos/composeutil` auto-detects `SOFA_CHAOS_COMPOSE`, `docker compose`,
  `podman compose` or `podman-compose` and owns lifecycle (`up`/`down`/`exec`/`logs`/`ps`)
  plus a Toxiproxy control-API client, with hermetic unit tests.
- `tests/chaos/compose.yaml` declares independent `cp_net`/`w1_net`/`w2_net` bridge networks;
  `cp-node`, `worker-1`, `worker-2` each join exactly one; only `toxiproxy` joins all three.
- Every node launches its own external `daprd` with
  `--dapr-internal-grpc-listen-address 0.0.0.0` and a distinct
  `--dapr-internal-grpc-port` (`15000`/`15001`/`15002`). No `network_mode: service:*`.
- Cross-subnet discovery uses the official `nameresolution.consul` component. Each `daprd`
  exports `DAPR_HOST_IP=toxiproxy` and `DAPR_PORT=<its internal gRPC port>`, so every
  resolved peer address is a Toxiproxy listener. Placement connects through
  `toxiproxy:15005`.
- VersityGW runs `VGW_BACKEND=posix`, `VGW_PORT=:7070`, `VGW_HEALTH=/healthz` on a named
  volume with `--sidecar /data/sidecar`; `--nometa` is never used. `cp-node` signs with
  `--s3-endpoint http://toxiproxy:17070 --s3-force-path-style`, matching the zero-credential
  worker access address byte for byte.
- `tests/chaos/fixtures/nvidia-smi.sh` is exactly 8 lines, executable, emits two virtual GPU
  UUIDs in the real `nvidia-smi` CSV shape consumed by `nib/sysinfo`, and switches the first
  card to `Unknown Error` when `/tmp/gpu-fault` exists so `devicehealth` degrades it.
- `tests/chaos/network_selfcheck_test.go` (`//go:build chaos`) drives the five §6.2 disconnect
  assertions and the `toxi_vgw` presigned PUT/HEAD/GET + multipart ETag round trip.

## Non-Goals

- No production edits: `nib/**`, `internal/**`, `cmd/**`, `pkg/**`, `contracts/**` are owned
  by parallel Stage B–G slices and must not be touched.
- No `FAKE_GPU`-style production test branch; the only GPU fake is the container-mounted
  `nvidia-smi` stub.
- No Stage-D/F protocol work in Stage A: item ⑤ (stale checkpoint/settlement rejection after
  reconnect) is the Stage-D four-tuple fence and is explicitly `Pending` (iron rule 3),
  activated in Stage H slice `216`.
- No non-existent Dapr `dns` name-resolution component; no `network_mode: service:*`.

## User Stories

### US1 — One harness runs on Docker and Podman hosts

As a chaos-suite author, I run `go test -tags=chaos ./tests/chaos` on a host with any of
`docker compose`, `podman compose`, `podman-compose` or an explicit `SOFA_CHAOS_COMPOSE`
override, and the harness selects the right backend and tears the stack down cleanly.

Acceptance:
- Explicit override wins and is split into command words.
- Docker compose is preferred over Podman when both are runnable; standalone
  `podman-compose` is accepted on binary presence alone.
- A missing backend fails with an actionable message naming `SOFA_CHAOS_COMPOSE`.

### US2 — Worker traffic cannot bypass Toxiproxy

As the operator validating partition behaviour, I can blackhole `toxi_w1_dapr` and know the
only cross-subnet path is gone, because no service other than Toxiproxy joins `w1_net`/
`w2_net` and no `daprd` advertises a direct worker address.

Acceptance:
- Static topology tests fail if a worker shares a subnet with the control plane, if any
  service uses `network_mode`, or if a Dapr node lacks the `0.0.0.0` listener / distinct
  internal port / `DAPR_HOST_IP=toxiproxy` / proxied placement address.

### US3 — S3 presigns are host-consistent and metadata-safe

As the storage operator, I verify that a URL signed for `http://toxiproxy:17070` is accepted
when replayed with that exact `Host`, and that `X-Amz-Meta-Sofa-Sha256`,
`X-Amz-Meta-Sofa-Size` and multipart ETags survive.

Acceptance:
- Presigned PUT/HEAD/GET round-trips through `toxi_vgw`.
- HEAD returns the two Sofa metadata headers with the expected values.
- Multipart completion returns a `-<parts>` ETag.

### US4 — GPU health is exercised without hardware

As a CI operator on a card-less host, I exercise the real probe/health path with a read-only
`nvidia-smi` stub that emits distinct virtual UUIDs and can simulate a card fault.

Acceptance:
- Fixture is exactly 8 lines, executable, defaults its trigger to `/tmp/gpu-fault`, and never
  references `FAKE_GPU`.
- Healthy output parses as two 5-field CSV rows with valid GPU UUIDs; fault output emits an
  `Unknown Error` row.

## Requirements

- **R1** `composeutil.Detect` precedence: `SOFA_CHAOS_COMPOSE` → `docker compose` →
  `podman compose` → `podman-compose`.
- **R2** Lifecycle argv is pinned with `-f <compose.yaml> -p sofa-chaos`; `down` removes
  volumes and orphans.
- **R3** Topology has exactly three bridge networks and only `toxiproxy` spans them.
- **R4** Every node has an external `daprd` with `0.0.0.0` internal listen and unique
  internal gRPC port `15000`/`15001`/`15002`.
- **R5** Name resolution is official Consul (or nameformat); `nameresolution.dns` is
  forbidden. `DAPR_HOST_IP=toxiproxy` and `DAPR_PORT` match the internal port on every node.
- **R6** VersityGW uses the POSIX backend, `/healthz`, named volume, `--sidecar /data/sidecar`
  and never `--nometa`; `cp-node` signs via `http://toxiproxy:17070` with path-style.
- **R7** `toxi_vgw` listens on `0.0.0.0:17070` and forwards to `versitygw:7070`; `toxi_w1_dapr`
  forwards to `worker-1:15001`.
- **R8** Worker containers mount `fixtures/nvidia-smi.sh` read-only at
  `/usr/local/bin/nvidia-smi` and ship no nested docker/podman CLI.
- **R9** The chaos self-check is behind `//go:build chaos`; default `go test ./...` needs no
  daemon.
- **R10** Assertion ⑤ remains an explicit `Pending` subtest bound to Stage-D slices
  `202`–`204` / Stage-H slice `216` (iron rule 3).

## Success Criteria

- `go test ./tests/chaos/... -count=1` is green with no container daemon.
- `go test -tags=chaos -c ./tests/chaos` compiles the chaos suite.
- `go run ./scripts/check-go-quality.go` is green (gofmt, vet, `nibboundary ./nib/...`,
  golangci-lint hard gates where installed, `go test ./...`).
- No file outside `tests/chaos/**` and `specs/194-*/**` is modified.
