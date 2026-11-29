# Feature Specification: Nested Container Sidecar Engine, Shared Pod Network Namespace & Named Volume Lifecycle (`043-container-nesting-sidecar-engine`)

**Feature Branch**: `043-container-nesting-sidecar-engine`
**Stage**: Stage 5 (`sandbox { container_nesting { ... } }`)
**Depends on**: `042` (domain shape `ContainerNestingSpec`; this slice ships a minimal prerequisite shim when `042` is not yet merged)
**Blueprint**: `docs/stage5/043-container-nesting-sidecar-engine.md`

## 1. Purpose

When a `sandbox` block enables `container_nesting`, every Work / Gatekeeper / QC container must be able to run
`podman`/`docker`/`testcontainers` **inside** the sandbox without exposing a TCP daemon port and without relying on
host `drvfs`/`9p`/VirtioFS directory semantics. This slice implements the runtime half of that contract in
`internal/sandbox/runtime`:

- a **Sidecar** container that hosts the nested engine daemon and owns the outer network namespace / published
  plugin port;
- the primary container joining that namespace via `--network=container:<sidecar>`;
- two disposable Linux **named volumes** (`sofa-sock-<id>` for `/.sofa/engine`, `sofa-tmp-<id>` for `/tmp`) shared by
  both containers, plus an optional caller-owned image-store volume (`NestingStorageVolume`);
- a bounded readiness probe and fail-closed, leak-free cleanup ordering.

Out of scope (owned by other slices): HCL decoding/defaults/validation and prompt injection (`042`), trusted-repo
dual-directory workspace + cross-round Work image-store reuse wiring (`044`).

## 2. User / Operator Stories

### US1 — Nested container engine inside a sandbox (Work / external tool)

As a worker agent, when my sandbox declares `container_nesting { runtime = "podman" }`, `podman` and `docker` CLIs
inside `/workspace` must transparently talk to an already-running, isolated nested daemon over
`unix:///.sofa/engine/engine.sock`, so I can run `podman run --rm alpine echo nested-ok` without starting my own
daemon and without any host port besides the already-published harness plugin port.

### US2 — Deterministic Gatekeeper / QC isolation

As a QC operator, every Gatekeeper command must run against a **fresh** nested engine (no image store reused from
Work), so a Work phase cannot prime a same-named fake image or leftover container to fool the gate. Every
Gatekeeper/QC sidecar and its two temporary volumes MUST be destroyed on success and on every failure/timeout path.

### US3 — Cleanup and leak prevention

As an operator, after a node/run finishes (or fails/timeouts), no `sofa-sc-*` sidecar container and no
`sofa-sock-*` / `sofa-tmp-*` volume may remain on the host, and no **anonymous** image-store volume owned by the
sidecar may survive its removal. An externally supplied image-store volume (`NestingStorageVolume`) MUST NEVER be
removed by this slice.

### US4 — Port ownership transfer

As the host runtime, `Port(ctx, mainContainer, 19500)` must keep working for a nested container even though the
publication now lives on the sidecar; the engine must transparently redirect the query to the sidecar name.

## 3. Invariants (deterministic, runtime-enforced)

1. **Network namespace**: the sidecar is started first with the outer `sandbox.network` (and `-p 127.0.0.1::19500`
   only when `PublishPluginPort`), then the primary container is started with `--network=container:<sidecar>` and
   **no** `-p`. The primary container MUST NOT be started before the sidecar reports ready.
2. **No host network by default**: the sidecar uses `--network <sandbox.network>`; `host` only when the sandbox
   network is `host`. `--pid=host` is never emitted.
3. **Socket volume**: `-v sofa-sock-<id>:/.sofa/engine:rw` is mounted in **both** containers; the socket URI is
   `unix:///.sofa/engine/engine.sock`. No TCP daemon port is ever exposed.
4. **Temporary volume**: `-v sofa-tmp-<id>:/tmp:rw` is mounted in **both** containers so `/tmp/...` host-visible
   temp directories and the nested daemon resolve to the same native filesystem.
5. **Workspace parity**: the sidecar receives the same `ComputeWorkspaceMounts` result as the primary container
   (including the trailing `/workspace/.git:ro` protection). The sidecar MUST NOT receive caller-declared
   `sandbox.mount` host paths (they may be host caches outside the workspace) or business secrets.
6. **Environment injection**: the primary container receives, before any user/Handshake `Env` entry, the fixed
   plumbing `CONTAINER_HOST=unix:///.sofa/engine/engine.sock`, `DOCKER_HOST=unix:///.sofa/engine/engine.sock`,
   `TESTCONTAINERS_RYUK_DISABLED=true` for inner `podman`, and only `DOCKER_HOST` for inner `docker`.
7. **Privilege**: `privileged = true` → `--privileged` on the sidecar only; `privileged = false` →
   `--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt label=disable
   --device /dev/fuse`. Worker/Gatekeeper/QC primary containers stay unprivileged.
8. **Outer podman proxy guard**: when the outer runtime is `podman`, both sidecar and primary arguments carry
   `--http-proxy=false`.
9. **Readiness deadline**: the probe polls every 250 ms until `startup_timeout`, running
   `<runtimeBin> exec -e CONTAINER_HOST=... -e DOCKER_HOST=... <sidecar> <podman|docker> info`; exit code 0 means
   ready. **Every probe command runs under a context bounded by `startup_timeout`**, so a wedged engine command
   cannot outlive the deadline, and a readiness signal observed **after** the deadline is rejected. Timeout returns
   an error that includes the last stderr. Caller context cancellation is honored and takes precedence.
10. **Fail-closed cleanup ordering**: on any start/probe/main-start failure the engine runs, in order,
    `rm -f -v <main>` → `rm -f -v <sidecar>` → `volume rm -f <sock> <tmp>`. `-v` destroys sidecar-owned **anonymous**
    volumes (disposable image stores) together with the container. `NestingStorageVolume` is never removed.
11. **Cleanup ownership and error propagation**: ownership of the `main → sidecar → volumes` mapping is retained
    until *every* owned resource is confirmed removed. Partial or canceled teardown returns a joined error and stays
    retryable through `RemoveContainer(main)`; already-absent resources are idempotent successes. Startup rollback and
    Gatekeeper cleanup propagate their failures instead of discarding them.
12. **Gatekeeper image-store isolation**: a Gatekeeper sidecar never mounts `NestingStorageVolume`; a caller-supplied
    persistent Work image store is dropped at the Gatekeeper boundary so the gate always runs on a fresh store.
13. **Registry mirror translation**: `registry_mirror` is a mirror **URL**, but the nested engine accepts only
    `host[:port][/namespace]` registry locations. The URL is translated (scheme stripped, trailing `/` trimmed),
    plain `http` sets `insecure = true`, and credentials, query, fragment, or any character outside
    `[A-Za-z0-9._-]`/`:`/`/` are rejected. The rendered TOML is delivered to the script through the quoted
    positional argument `$1`, never interpolated into shell source.
14. **Docker sidecar launch**: because `--entrypoint /bin/sh` replaces the image entrypoint, the script initializes
    `HOME` and `XDG_RUNTIME_DIR` (creating and `chmod 0700`-ing the latter), probes for an available daemon launcher,
    prefers `dockerd-rootless.sh`, falls back to `dockerd` for privileged images, and exits `127` with an actionable
    message when the image provides neither. Only `unix:///.sofa/engine/engine.sock` is ever exposed.
15. **Volume names**: `sofa-sock-<12-hex>` / `sofa-tmp-<12-hex>`, generated deterministically from the primary
    container name; validated against `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$` before any CLI invocation (injection guard).
16. **Public `BuildRunArgs` compatibility**: with no sidecar the emitted argument list is byte-identical to the
    pre-slice output.

## 4. Acceptance Scenarios

1. Given a sandbox with `container_nesting { runtime = "podman", image = "quay.io/podman/stable:v5.4", privileged = true }`,
   `BuildSidecarRunArgs` emits `--network <outer>`, `--privileged`, `-p 127.0.0.1::19500` (when publishing),
   `-v sofa-sock-…:/.sofa/engine:rw`, `-v sofa-tmp-…:/tmp:rw`, `--entrypoint /bin/sh` and a script that
   `exec podman system service --time=0 unix:///.sofa/engine/engine.sock`.
2. With `privileged = false` the sidecar emits the three `--security-opt` values and `--device /dev/fuse` and never
   `--privileged`.
3. With `registry_mirror = "https://mirror.example.com"` the podman script writes a deterministic TOML mirror file
   using the positional argument (`printf '%s' "$1"`), never string concatenation; neither the URL nor any
   configuration value appears literally in the script. The rendered TOML carries
   `location = "mirror.example.com"` (no scheme); `http://` additionally sets `insecure = true`.
4. With inner `docker`, the script initializes `HOME`/`XDG_RUNTIME_DIR`, execs `dockerd-rootless.sh --host=unix:///.sofa/engine/engine.sock`
   when available (`--registry-mirror="$1"` when configured), falls back to `dockerd` for privileged images, exits
   `127` otherwise, and the primary container receives only `DOCKER_HOST`.
5. With `NestingStorageVolume` set, the sidecar mounts it at `/var/lib/containers` (inner podman) or
   `/home/rootless/.local/share/docker` (inner docker); no other host path is mounted.
6. `StartDetached` with nesting creates both volumes, starts the sidecar, probes readiness, then starts the primary
   container with `--network=container:<sidecar>` and the socket/tmp mounts; `Port` redirects to the sidecar;
   `RemoveContainer(main)` removes main, sidecar and both temporary volumes but not the storage volume.
7. A probe timeout fails `StartDetached` with an error containing the last stderr and leaves no main/sidecar/volume.
   A probe command that blocks past `startup_timeout` is cut off by the deadline, and a success reported after the
   deadline is rejected.
8. `RunGatekeepers` starts a fresh sidecar per gatekeeper — even when the caller forwards a non-empty
   `NestingStorageVolume` — runs the existing gatekeeper command against the shared-network primary container, and
   cleans up sidecar + volumes on every path while preserving `require_clean_worktree` snapshot/restore semantics.
   A cleanup failure is reported as an error, not swallowed.
9. A partially failed `RemoveContainer` returns the joined error **and** keeps the sidecar/volume mapping, so a
   subsequent `RemoveContainer(main)` retries the orphans and only then releases ownership.
9. Outer `runtime = "host"`/`"kirk"` combined with nesting is rejected by `042`'s `Validate`; this slice additionally
   fails closed when a nesting runtime is not `podman`/`docker`, an image is blank/whitespace, or
   `startup_timeout` is not a positive duration.

## 5. Failure / Recovery

| Failure | Behavior |
| --- | --- |
| `volume create` fails | return error; reverse-cleanup whatever was created |
| sidecar `run` fails | remove sidecar + both volumes; return error with stderr |
| readiness probe timeout | remove main (never started) + sidecar + both volumes; error includes last stderr |
| primary `run` fails | remove main + sidecar + both volumes; return error with stderr |
| context canceled mid-probe | return `ctx.Err()`; reverse-cleanup still runs |
| probe command blocks past `startup_timeout` | probe context kills it; error names the sidecar and the deadline |
| probe reports ready after the deadline | treated as a timeout; primary never starts |
| `RemoveContainer` partially fails | join errors, keep ownership, retry on the next call |
| rollback/Gatekeeper removal fails | removal error joined into the returned error; ownership retained for retry |
| resource already absent | treated as success (idempotent teardown) |

## 6. Scope Guardrails

- No HCL/prompt/planner/docs changes (owned by `042`).
- No trusted-repo/dual-directory runner wiring or cross-round image-store reuse wiring (owned by `044`).
- `Engine`, `DispatchEngine`, `HostEngine` interfaces/behaviors unchanged.
- Never re-implement `golden` capabilities.
