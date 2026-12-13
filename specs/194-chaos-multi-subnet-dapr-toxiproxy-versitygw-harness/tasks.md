# Tasks — Slice 194

## Phase 1 — Characterization and scope

- [x] T001 Read `docs/stage13/README.md` (all 12 iron rules), `docs/stage13/nib-standalone-scheduler-decoupling-design.md` (§6.2–6.3) and `docs/stage13/194-chaos-multi-subnet-dapr-toxiproxy-versitygw-harness.md` verbatim.
- [x] T002 Record forbidden areas: no `nib/**`, `internal/**`, `cmd/**`, `pkg/**`, `contracts/**` edits; no production `FAKE_GPU`; no Stage-D/F pre-emption; no `network_mode: service:*`; no Dapr `dns`; no VersityGW `--nometa`.
- [x] T003 Inspect `nib/sysinfo` nvidia-smi CSV parser, `nib/worker/daemon` `deviceHealthLoop`, `nib/server` workers DTO/status enum, and `sofa server`/`sofa worker` flag surfaces.

## Phase 2 — Spec-First artifacts

- [x] T004 Write `spec.md` with goals, non-goals, user stories, requirements and success criteria.
- [x] T005 Write `plan.md` with file map, design decisions, constitution check and verification/risks.
- [x] T006 Write `tasks.md` in TDD order; tick every task after implementation.

## Phase 3 — composeutil detection and lifecycle (test first)

- [x] T007 Add failing `detect_test.go` for override precedence, empty override, Docker→Podman→`podman-compose` fallback and no-backend error.
- [x] T008 Implement `Detect` with injected `LookupEnv`/`LookPathFunc`/`ProbeFunc` and split override words.
- [x] T009 Add failing `compose_test.go` for pinned `-f`/`-p sofa-chaos` `up`/`down`/`exec` argv, output-wrapped errors and non-aliasing `Argv`.
- [x] T010 Implement `Backend` lifecycle (`Up`, `Down`, `Exec`, `Logs`, `Ps`) and `SystemRunner`.
- [x] T011 Add failing `toxiproxy_test.go` for version readiness, proxy enable/disable, timeout toxic, idempotent 404 deletion and reset.
- [x] T012 Implement `ToxiproxyClient` with context-bound HTTP and body closing.
- [x] T013 Fix standalone `podman-compose` to be accepted on presence (no version subcommand assumption).

## Phase 4 — multi-subnet topology and configs

- [x] T014 Declare `cp_net`/`w1_net`/`w2_net` bridge networks; attach only `cp-node`→`cp_net`, `worker-1`→`w1_net`, `worker-2`→`w2_net`, and `toxiproxy` to all three.
- [x] T015 Start an external `daprd` in every node with `--dapr-internal-grpc-listen-address 0.0.0.0`, unique `--dapr-internal-grpc-port` (`15000`/`15001`/`15002`), proxied placement, `DAPR_HOST_IP=toxiproxy` and matching `DAPR_PORT`; never use `network_mode`.
- [x] T016 Add official `nameresolution.consul` component via `toxiproxy:18500` plus Redis state/pubsub via `toxiproxy:16379`; forbid `nameresolution.dns`.
- [x] T017 Add `versitygw` with `VGW_BACKEND=posix`, `VGW_PORT=:7070`, `VGW_HEALTH=/healthz`, `vgw_data:/data`, `--sidecar /data/sidecar`, no metadata-disabling flag.
- [x] T018 Point `cp-node` at `--s3-endpoint http://toxiproxy:17070 --s3-force-path-style --s3-bucket sofa-chaos`.
- [x] T019 Add Toxiproxy proxies `toxi_w1_dapr`, `toxi_w2_dapr`, `toxi_cp_dapr`, `toxi_placement`, `toxi_vgw`, `toxi_redis`, `toxi_consul` with unique listeners.
- [x] T020 Add the 8-line executable `fixtures/nvidia-smi.sh` (two virtual UUIDs; `/tmp/gpu-fault` → `Unknown Error`) and mount it read-only into both workers.

## Phase 5 — daemon-free assertions (test first)

- [x] T021 Add `compose_topology_test.go` asserting subnet isolation, no `network_mode`, per-node daprd ports/flags, Consul-only discovery, VersityGW POSIX/presign/volume/sidecar, proxy upstreams and read-only GPU mount.
- [x] T022 Add `fixtures_test.go` asserting exactly 8 lines, executable bit, `/tmp/gpu-fault` default, no `FAKE_GPU`, two healthy 5-field CSV UUID rows and one `Unknown Error` fault row.
- [x] T023 Run `go test ./tests/chaos/... -count=1` green.

## Phase 6 — live chaos self-check

- [x] T024 Add `network_selfcheck_test.go` behind `//go:build chaos`: single `ensureStack` per binary, Toxiproxy `SetEnabled(false)` blackhole on `toxi_w1_dapr`, then assertions ① heartbeat stops, ② reverse `InvokeMethod("ping")` fails, ③ worker process keeps computing, ④ registry reaches `DEAD`.
- [x] T025 Restore the network via Toxiproxy `reset` and register assertion ⑤ (stale checkpoint/settlement rejection) as an explicit `Pending` subtest bound to Stage-D slices `202`–`204` / Stage-H slice `216` (iron rule 3).
- [x] T026 Add `toxi_vgw` presigned PUT/HEAD/GET with `X-Amz-Meta-Sofa-Sha256`/`-Size` verification, SigV4 host-binding assertion and multipart `-<parts>` ETag verification via AWS SDK v2.
- [x] T027 Verify `go test -tags=chaos -c -o /tmp/chaos194.test ./tests/chaos` compiles.

## Phase 7 — Verification and artifact

- [x] T028 `go vet ./tests/chaos/...` green.
- [x] T029 `go run ./scripts/check-go-quality.go` green (gofmt, vet, `nibboundary`, golangci-lint when installed, `go test ./...`).
- [x] T030 Write `/.sofa/artifacts/summary.md` with implementation and verification evidence, including host-side container-daemon status.

## Phase 8 — Pending registration (Stage H `216`)

- [x] T031 Record assertion ⑤ as `Pending` at Stage A (explicit skip with expected green slice); no Stage-D code added.
