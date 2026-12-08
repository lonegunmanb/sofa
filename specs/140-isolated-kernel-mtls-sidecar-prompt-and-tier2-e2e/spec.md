# Spec: Slice 140 — Isolated-Kernel RSA-4096 mTLS Sidecar, Prompt Adaptation and Tier 2 E2E

**Feature**: `specs/140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e/`
**Blueprint**: `docs/stage9/140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1–§5
**Depends on**: `139` (repo-wide P-256 elimination + two-phase `PrepareSidecarTLSBundle` /
`ActivateServerCert` RSA-4096 PKI)

## 1. Problem statement

Slices `135`–`139` taught sofa to *schedule* and *tag* isolated-kernel sandbox runtimes
(`katacontainer`, `gvisor`) and produced a two-phase RSA-4096 PKI for a nested Docker engine
sidecar, but the orchestration that actually wires an isolated-kernel sandbox to that sidecar does
not exist yet:

- `BuildSidecarRunArgs` rejects every outer runtime except `podman`/`docker`/`nerdctl`, so
  `container_nesting` on a Kata MicroVM or a gVisor Sentry silently falls back to the **Unix
  domain socket** path. AF_UNIX cannot cross a Kata `virtiofs` boundary or a gVisor Sentry
  boundary, so the nested engine is unreachable no matter what the prompt claims.
- `buildRunArgs` attaches the primary container with `--network=container:<sidecar>` and a shared
  engine socket volume. Sharing a network namespace across two *separate* MicroVMs is impossible,
  and the socket volume does not exist for an isolated kernel.
- The isolated kernels have two hard physical constraints that were verified on real hardware:
  1. `--privileged` on Kata 4.4.0 makes `nerdctl` inject every host `/dev/*` node, which crashes
     `containerd-shim-kata-v2` in VFIO `get_host_path` — the sidecar must instead rely on
     `--cap-add all --security-opt seccomp=unconfined` inside its own guest kernel.
  2. Binding a host volume directly onto `/var/lib/docker` cannot work: Kata mounts (both `/` and
     `-v`) are `virtiofs` and a gVisor `-v` mount is a `gofer` mount, so `overlay2` fails with
     `EINVAL: invalid argument`. Kata therefore needs a sparse 64 GiB `ext4` loop image (mounted
     from a *backing* volume) and gVisor always needs `--tmpfs /var/lib/docker:exec`.
- The Work/QC system prompt still tells the agent to talk to `unix:///.sofa/engine/engine.sock`,
  which does not exist for an isolated kernel, and never mentions `DOCKER_TLS_VERIFY`,
  `DOCKER_CERT_PATH`, `SOFA_NESTING_HOST` or `TESTCONTAINERS_HOST_OVERRIDE`.
- There is no live-runtime (Tier 2) test proving the whole chain — dedicated CNI bridge, `:2376`
  mTLS nested engine, `:19500` plugin channel, `overlay2` grandchild container — actually works.

## 2. User stories

- **US1 — Kata dual MicroVM nesting**: as an operator running `sandbox.runtime = "katacontainer"`
  with `container_nesting`, the primary workload runs in an unprivileged MicroVM while a second,
  sibling MicroVM hosts the nested Docker engine, and both are joined only by a dedicated
  `sofa-net-<suffix>` bridge.
- **US2 — gVisor DinG nesting**: as an operator running `sandbox.runtime = "gvisor"`, the primary
  Sentry and the sibling DinG Sentry are joined by the same dedicated bridge and the same RSA-4096
  mTLS contract, with the nested image store on `tmpfs`.
- **US3 — Zero-privilege red line**: as a security reviewer, neither the primary container nor the
  sidecar ever receives `--privileged` or `/dev/fuse` on an isolated kernel, and the primary
  container receives zero `--cap-add`.
- **US4 — Persistent nested image store**: as an agent, on `katacontainer` a supplied
  `NestingStorageVolume` becomes a self-healing sparse 64 GiB `ext4` loop image mounted at
  `/var/lib/docker`, so `overlay2` works and nested images survive a round; a mount failure only
  degrades to `tmpfs` with an explicit `stderr` warning.
- **US5 — Truthful prompt**: as an agent, the Work/QC system prompt describes the isolated-kernel
  mTLS sidecar (`DOCKER_TLS_VERIFY=1`, `DOCKER_CERT_PATH=/.sofa/engine-tls`,
  `$SOFA_NESTING_HOST:<port>`, `TESTCONTAINERS_HOST_OVERRIDE`) instead of a socket that does not
  exist, while `podman`/`docker`/`nerdctl` prompts stay byte-identical.
- **US6 — Leak-free teardown**: as an operator, stopping the node container removes the primary
  container, restores `/workspace` permissions from inside the rootful sidecar, then removes the
  sidecar, the temporary volume, the dedicated network and the host-side PKI directory, in that
  order, and a failed start rolls every one of them back.
- **US7 — Real-runtime evidence**: as a maintainer, a `//go:build integration` Tier 2 suite drives
  real `docker`/`nerdctl`/`katacontainer`/`gvisor` containers, a real cross-compiled harness
  plugin over `:19500` RSA-4096 TCP, and a real grandchild `docker run --rm -- echo nested-ok`.

## 3. Functional requirements

- **FR-001** `nestingNetworkName(mainContainerName)` returns `"sofa-net-" + nestingSuffix(name)`,
  so the bridge is deterministic and collision-free per (node, epoch) container.
- **FR-002** `buildIsolatedSidecarScript(isGVisor, hasBackingVol, hasMirror bool, waitTicks int)`
  renders the sidecar entrypoint:
  - it waits for the `ready` marker at `/.sofa/engine-tls-server/ready` in `50ms` ticks and fails
    with an explicit `stderr` message plus `exit 1` after `waitTicks` (floor `300`);
  - for Kata only it remounts `/proc/sys`, `/sys`, `/sys/fs/cgroup` read-write, migrates every
    PID into `/sys/fs/cgroup/init` and re-enables the controller set through
    `cgroup.subtree_control`;
  - for Kata with a backing volume it `mknod`s `/dev/loop-control` and `/dev/loop0..7`, creates a
    sparse 64 GiB `docker.ext4`, `mkfs.ext4 -F -q` on first use or `e2fsck -pf` (tolerating exit
    codes `1`/`2`) on reuse, then `mount -o loop` it on `/var/lib/docker`, falling back to
    `mount -t tmpfs -o exec tmpfs /var/lib/docker` with an explicit warning;
  - `gvisor` always starts `dockerd` with `--iptables=false --ip6tables=false` on
    `tcp://0.0.0.0:2376` with `--tlsverify` and the sidecar PKI; `katacontainer` prefers the
    image's `dind` wrapper (`command -v dind` fallback) and never disables iptables.
- **FR-003** `BuildIsolatedSidecarRunArgs(layout, sidecarName, networkName, tmpVol,
  tlsServerHostDir)` renders `run -d` + runtime `ExtraRunFlags` + `--runtime <oci>` +
  `--name` + `--network <sofa-net-*>` + `HOME`/`TMPDIR` + `--cap-add all` +
  `--security-opt seccomp=unconfined`, never `--privileged`, never `/dev/fuse`, never an outer
  `--device`, and mounts the server PKI `:ro`, the temp volume at `/tmp:rw`, and either
  `--tmpfs /var/lib/docker:exec` (gVisor, or Kata without a backing volume) or the backing volume
  at `/.sofa/docker-backing:rw` (Kata).
- **FR-004** `isolatedSidecarProbeArgs(sidecarName)` renders the UID-0 `docker info` probe using
  the `0600` `probe-cert.pem` / `probe-key.pem` over `tcp://127.0.0.1:2376`.
- **FR-005** `buildRunArgsWithNesting(layout, sidecarName, iso)` keeps every existing behaviour for
  `iso == nil` and, for a non-nil attach, joins `--network <iso.networkName>`, still publishes
  `-p 127.0.0.1::19500` when `PublishPluginPort` is set, injects
  `DOCKER_HOST=tcp://<ip>:2376`, `DOCKER_TLS_VERIFY=1`, `DOCKER_CERT_PATH=/.sofa/engine-tls`,
  `SOFA_NESTING_HOST=<ip>`, `TESTCONTAINERS_HOST_OVERRIDE=<ip>` and
  `TESTCONTAINERS_RYUK_DISABLED=true` before `HandshakeEnv`, mounts the client PKI `:ro` and the
  temp volume at `/tmp:rw`, and keeps `/workspace/.git:ro` as the final mount.
- **FR-006** `prepareNestingRunArgs` dispatches isolated-kernel layouts to
  `prepareIsolatedNestingRunArgs`, which: prepares the two-phase PKI, pre-registers the sidecar
  ledger entry, creates the dedicated network and temp volume, starts the sidecar, polls
  `inspect` **stdout only** for the first non-loopback IP, activates the server certificate,
  polls the probe to exit code `0`, and returns the primary args; every failure rolls back
  through `releaseSidecarResources`.
- **FR-007** `releaseSidecarResources` performs the five-step reverse teardown: primary container →
  best-effort `2s` `chmod -R u+rwX,go+rX /workspace` inside the sidecar then sidecar removal →
  non-empty temp volumes → `network rm` (idempotent) → host PKI directory removal, and only then
  forgets the ledger entry.
- **FR-008** `Port()` targets the sidecar only when `!res.isolatedBridge`, because the isolated
  sidecar shares no network namespace and the primary container owns the published port.
- **FR-009** `renderContainerNestingSection(sandboxRuntime, layout, nesting)` emits the unified
  isolated-kernel mTLS section for `katacontainer`/`gvisor` and keeps the existing text unchanged
  for every other runtime.
- **FR-010** `internal/sandbox/runtime/multi_runtime_integration_test.go` (`//go:build integration`)
  exercises the real runtimes: node container start/exec/port/gatekeepers/stop, a real
  cross-compiled harness plugin over `:19500` RSA-4096 TCP with `UseTCPPlugin` and
  `HostPluginPort`, and a real grandchild `docker run --rm` asserting `overlay2` and `nested-ok`.
- **FR-011** `docs/hcl-contract.md` documents the `katacontainer`/`gvisor` runtime enum, the
  isolated-kernel `network = "bridge"` rule, the dual-sandbox RSA-4096 mTLS `container_nesting`
  contract (`docker` / `docker:27-dind`) and the `cpu.nested_virt` node attribute.

## 4. Non-functional requirements

- **NFR-001** Zero changes to `internal/actor/*`, `internal/third_party/wontonsched` or `web/*`.
- **NFR-002** Strict RSA-4096 only: no new `ECDSA` / `P-256` / `SECP256R1` material anywhere.
- **NFR-003** `go test ./...` stays zero-external-dependency: every live runtime assertion lives
  behind `//go:build integration`.
- **NFR-004** Sidecar readiness stays within the configured `startup_timeout`; every probe and
  poll runs under a derived deadline so a wedged CLI cannot outlive it.
- **NFR-005** No `--privileged`, no `/dev/fuse`, no host `/var/lib/docker` bind on an isolated
  kernel, on either the primary container or the sidecar.

## 5. Out of scope

- `podman`/`docker`/`nerdctl` UDS sidecar behaviour (must stay byte-identical).
- Worker taints/tolerations (`143`–`151`), the `after` slot leases, and any UI work.
- Sidecar image shipping or registry mirror plumbing beyond `--registry-mirror="$1"`.
