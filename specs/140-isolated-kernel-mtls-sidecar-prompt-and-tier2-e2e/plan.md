# Plan: Slice 140 — Isolated-Kernel RSA-4096 mTLS Sidecar, Prompt Adaptation and Tier 2 E2E

**Feature**: `specs/140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e/`
**Blueprint**: `docs/stage9/140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md`
**Depends on**: `139`

## 1. Architecture

Two sibling isolated-kernel containers replace the shared-netns UDS sidecar:

```
host
 ├── nerdctl network create sofa-net-<suffix>        (dedicated CNI bridge)
 ├── nerdctl volume create sofa-tmp-<suffix>         (shared /tmp for the pair)
 ├── nerdctl run -d --runtime <oci> \
 │       --network sofa-net-<suffix> --cap-add all \
 │       --security-opt seccomp=unconfined  →  sidecar MicroVM / Sentry
 │       dockerd --host=tcp://0.0.0.0:2376 --tlsverify ...
 │       (Kata: sparse 64G ext4 loop at /var/lib/docker; gVisor: --tmpfs)
 └── nerdctl run --rm --network sofa-net-<suffix> -p 127.0.0.1::19500 → primary
         DOCKER_HOST=tcp://<sidecarIP>:2376, DOCKER_TLS_VERIFY=1,
         DOCKER_CERT_PATH=/.sofa/engine-tls
```

Why a dedicated user-defined bridge and not the default `bridge`: (a) each (node, epoch) pair gets
its own DNS namespace so two concurrent runs never resolve each other's sidecar, (b) the network
is deterministic from the main container name, so cleanup is idempotent and never guesses.

Why `Port()` routes to the *primary* container: a user-defined bridge shares L3, not the network
namespace, so `-p 127.0.0.1::19500` must live on the primary container that runs the plugin.

## 2. File plan (9 files, exactly as the blueprint)

| File | Change |
| :--- | :--- |
| `internal/sandbox/runtime/sidecar.go` | `nestingNetworkName`, `buildIsolatedSidecarScript`, `BuildIsolatedSidecarRunArgs`, `isolatedSidecarProbeArgs` |
| `internal/sandbox/runtime/spec.go` | `isolatedNestingAttach`, `buildRunArgsWithNesting`, isolated attach env + mounts |
| `internal/sandbox/runtime/podman.go` | `sidecarResources` extension, `prepareIsolatedNestingRunArgs`, `Port()` routing, 5-step teardown |
| `internal/sandbox/runtime/podman_test.go` | `TestIsolatedKernelContainerNestingLifecycleAndRollback` (table-driven kata + gvisor) |
| `internal/worker/runner/prompt_contract.go` | isolated-kernel mTLS prompt section |
| `internal/worker/runner/prompt_contract_test.go` | kata + gvisor mTLS prompt tests |
| `internal/sandbox/runtime/multi_runtime_integration_test.go` | new `//go:build integration` Tier 2 suite |
| `internal/sandbox/runtime/testdata/capprobeplugin/main.go` | new minimal `harnessplugin.Serve` plugin for the Tier 2 `:19500` round-trip |
| `docs/hcl-contract.md` | runtime enum, isolated `network`, mTLS `container_nesting`, `cpu.nested_virt` |

## 3. Red → Green → Refactor

### Step 1 (Red)

`internal/sandbox/runtime/podman_test.go`:
`TestIsolatedKernelContainerNestingLifecycleAndRollback` is table-driven over
`katacontainer`/`gvisor` with `NestingStorageVolume: "sofa-work-store-abc"`. The scripted runner
answers `inspect …` with `"10.89.0.2\n"`, `exec … docker … info` with exit code `0` and
`port <main> 19500` with `"19500/tcp -> 0.0.0.0:56789\n"`. Assertions:

1. sidecar sequence `network create` → `volume create` → `run -d` with `--name sofa-sc-<suffix>`,
   `--network sofa-net-<suffix>`, `--cap-add all`, `--security-opt seccomp=unconfined`;
2. neither the primary nor the sidecar argv ever contains `--privileged` or `/dev/fuse`;
3. Kata: `--runtime io.containerd.kata.v2`, `sofa-work-store-abc:/.sofa/docker-backing:rw` (never
   `/var/lib/docker`), script contains the cgroup/`proc` remount, `/sys/fs/cgroup/init`, `mknod`
   for `/dev/loop-control`/`/dev/loop0`, `truncate -s 64G`, `e2fsck -pf`, the `stderr` fallback
   warning and `dind dockerd`, and the dockerd flags contain no `--iptables=false`;
4. gVisor: `--log-driver=none`, `--runtime io.containerd.runsc.v1`,
   `--tmpfs /var/lib/docker:exec` while ignoring `sofa-work-store-abc`, and
   `--iptables=false --ip6tables=false`;
5. primary: `--network sofa-net-<suffix>`, `-p 127.0.0.1::19500`,
   `-v <clientTLSDir>:/.sofa/engine-tls:ro`, and the six injected env entries;
6. `Port(ctx, mainName, 19500)` targets `mainName` (never the sidecar) and returns
   `127.0.0.1:56789`;
7. `StopNodeContainer` removes main → `exec … chmod … /workspace` → sidecar → `volume rm` →
   `network rm` → host `sofa-etls-*` removal;
8. an injected primary `run` failure rolls back the sidecar, `sofa-tmp-*`, `sofa-net-*` and the
   host `sofa-etls-*` directory (zero leaks).

`internal/worker/runner/prompt_contract_test.go`: kata + gvisor prompt tests asserting
`DOCKER_TLS_VERIFY=1`, `DOCKER_CERT_PATH=/.sofa/engine-tls`, `$SOFA_NESTING_HOST:<port>`,
`TESTCONTAINERS_HOST_OVERRIDE` and the absence of `unix:///.sofa/engine/engine.sock`. The existing
`podman`/`docker`/`nerdctl` tests must not change.

Red is observed as `undefined: runtime.BuildIsolatedSidecarRunArgs` and as the missing mTLS tokens
in the prompt.

### Step 2 (Green) — `sidecar.go` / `spec.go`

- `buildIsolatedSidecarScript` composes the wait snippet, the Kata kernel prep, the Kata storage
  prep and the `dockerd` launch with `"; "` so a failing prep never short-circuits `dockerd`.
  `waitTicks = int(startupTimeout / 50ms)` with a `300` floor.
- `BuildIsolatedSidecarRunArgs` reuses `validateNestingSpec`, `validateNestingName`,
  `ComputeWorkspaceMounts`, `deviceRunArgs`-free ordering and `ResolveContainerBackend`, and
  rejects any non-isolated-kernel runtime or non-`docker` nested runtime before rendering argv.
- `buildRunArgsWithNesting` keeps `buildRunArgs` as a thin `nil`-attach wrapper so no existing
  caller changes, adds the isolated network/env/mounts and preserves the trailing
  `/workspace/.git:ro` invariant.

### Step 3 (Green) — `podman.go`

Delegation happens *after* `rememberContainer` so teardown ownership is already registered, then
`prepareIsolatedNestingRunArgs` implements the eight documented steps. The sidecar IP poll parses
`inspect` stdout only; the probe poll reuses the remaining `startup_timeout` budget.

### Step 4 (Green) — prompt, Tier 2, docs

`renderContainerNestingSection` gains the runtime argument; the isolated branch renders a single
unified section for both kernels. `multi_runtime_integration_test.go` builds a minimal
`pkg/harnessplugin` binary for `linux/<arch>`, starts the node container with `PublishPluginPort`,
then drives `harnessruntime.NewExecContainerOpener` with `UseTCPPlugin: true` and `HostPluginPort`
and asserts `GetCapabilities`. The grandchild case asserts `docker info --format '{{.Driver}}'` is
`overlay2` and that a real `docker run --rm … echo nested-ok` exits `0`.

### Step 5 (Verify)

```
gofmt -s -w ./internal/sandbox/runtime ./internal/worker/runner
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/sandbox/runtime/... ./internal/worker/runner/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
go vet -tags integration ./internal/sandbox/runtime/...
```

## 4. Decisions and trade-offs

- **No `--privileged`, no `/dev/fuse`**: dictated by the Kata 4.4.0 VFIO crash and by the design
  contract; `--cap-add all --security-opt seccomp=unconfined` inside the guest kernel is enough.
- **`network create` is idempotent**: a crashed previous run may leave the deterministic bridge
  behind, so `already exists` is treated as success while every other failure still rolls back.
- **CLI binary captured before teardown**: `releaseSidecarResources` snapshots the owning CLI from
  the ledger before removing the main container, because the ledger entry is dropped as part of
  step 1 and a post-hoc lookup would fall back to the wrong default binary.
- **`chmod` restore is best-effort**: a rootful nested container can create `0000` directories in
  the shared workspace; restoring `u+rwX,go+rX` inside the sidecar before it disappears keeps the
  non-root worker able to delete the host workspace, and a `chmod` failure must never block
  teardown.
- **Prompt text is additive**: the `podman`/`docker`/`nerdctl` branch is untouched to keep the
  golden prompts byte-identical.

## 5. Risks

- Nested `overlay2` on Kata depends on the guest kernel exposing loop devices; the `tmpfs`
  fallback with an explicit warning keeps the run alive instead of failing hard.
- Tier 2 tests can only run where `nerdctl` + Kata/gVisor shims exist; every case `t.Skipf`s when
  the runtime or the image is unavailable, so CI without them stays green.
