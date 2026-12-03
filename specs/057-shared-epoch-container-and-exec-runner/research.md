# Research: Single Shared Epoch Node Container

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

## R1. How to keep one container alive for a whole epoch

- **Decision**: start the node container detached (`-d`) with
  `--entrypoint /bin/sh` and the blocking script
  `trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done`.
- **Rationale**: `podman/docker run -d` requires a foreground PID 1. A `sleep` loop with a
  trapped `TERM`/`INT` keeps PID 1 alive forever and exits promptly on
  `stop`/`rm -f`, so `RemoveContainer` remains fast and idempotent. The existing
  `SessionMountLayout` already carries `Detached`, `Entrypoint` and `Args`, so no second
  argument builder is needed.
- **Alternatives rejected**: `sleep infinity` (busybox/podman variants differ and `sleep
  infinity` is not portable to all `sh` implementations); `tail -f /dev/null` (ignores
  `TERM`, making stops rely on `SIGKILL`).

## R2. Where do the role mounts come from

- **Decision**: extend `SessionMountLayout` with `RoleMounts []BindMount`, rendered by
  `buildRunArgs` *after* the single-role system mounts and *before* the workspace mounts, so
  `/workspace/.git:ro` stays the very last bind mount (last-mount-wins invariant preserved).
- **Rationale**: `SessionMountLayout.SystemMounts()` is role-agnostic and every legacy path
  (Work/QC per-session containers, `container_nesting`) keeps using it unchanged. The node
  container is the only consumer that needs both roles at once.
- **Alternatives rejected**: adding `WorkMounts`/`QCMounts` fields to the layout (duplicate
  plumbing); building the full argv inside `PodmanEngine` (bypasses `BuildRunArgs`
  validation of env/handshake vars).

## R3. `go-plugin` launch inside an already running container

- **Decision**: new `internal/harness/runtime/exec_runner.go` exposing
  `ExecRunnerSpec`, `NewExecContainerRunnerFunc`, `ExecClientConfig` and
  `NewExecContainerOpener = NewOpenerFromClientConfig(ExecClientConfig(...))`.
- **Rationale**: `go-plugin` only needs a `runner.Runner` whose `Start` spawns the process
  and whose `Stdout/Stderr` are pipes. `ContainerRunner` already solves every non-trivial
  part (handshake env rewriting via `buildContainerHandshakeEnv`, address translation via
  `runner.AddrTranslator`, `teeReadCloser`/`tailBuffer` diagnostics). The exec variant only
  replaces `run <image>` with `exec -i <container>`. `NewOpenerFromClientConfig` keeps
  `AutoMTLS`, `SkipHostEnv`, logger, synced stderr and `StartTimeout` byte-identical to
  `NewContainerOpener`.
- **Alternatives rejected**: a second `Opener` implementation (duplicated `AutoMTLS`/`SkipHostEnv`
  logic); spawning the plugin with `podman exec` from the sandbox package (leaks the
  `go-plugin` client boundary across package ownership).
- **Verified**: `go-plugin v1.8.0` `client.go` creates a temp `PLUGIN_UNIX_SOCKET_DIR` and
  appends `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT` *before* calling the `RunnerFunc`, so the
  runner must filter/rewrite those (already handled by `buildContainerHandshakeEnv`).

## R4. Address translation for the shared socket directory

- **Decision**: Linux mounts `<execRoot>/plugin-sock` at `/.sofa/plugin` and translates
  `/.sofa/plugin/<sock>` ↔ `<PluginSocketDir>/<sock>`; Windows/macOS publish
  `-p 127.0.0.1::19500` once and translate `127.0.0.1:19500` → `127.0.0.1:<HostPluginPort>`.
- **Rationale**: a bind-mounted directory lets every round create a fresh socket name
  without a container restart, and works with `network = "none"`. On Windows/macOS the
  Docker/Podman VM cannot bind-mount a Unix socket, so TCP is required; the published port
  is discovered once at container start and reused by all rounds.

## R5. Guaranteeing exactly one container start/stop

- **Decision**: `WorkerRunner.Run` starts the container after `execRoot`/workspace
  preparation (nesting workspace + role skill dirs created first) and registers
  `defer stopNodeContainer(freshCtx)` immediately afterwards. `workQCLoop` never starts a
  container; it only receives `spec.ExistingContainerName`.
- **Rationale**: a single start point makes "exactly once" trivially auditable and the
  `defer` guarantees teardown on every exit path (error, cancel, pause, panic-free return).
  Reaping is a per-round concern and therefore lives next to each round.

## R6. Orphan reaping without `pkill`

- **Decision**: `ReapProcesses` runs
  `exec <container> sh -c <script>` where the script scans `/proc/[0-9]*/stat`, strips
  everything up to the closing `)` of the parenthesized `comm` field, reads the `ppid` and
  `state`, and `kill -9`s every PID except `1`, `$$` and the ancestor chain of `$$`.
- **Rationale**: `pkill`/`killall` are not guaranteed inside arbitrary sandbox images, and
  `comm` may contain spaces or parentheses, so parsing must anchor on the **last** `)`.
  Excluding the ancestor chain prevents the reaper from killing its own `exec` shell or the
  runtime's init.
- **Alternatives rejected**: `podman exec ... pkill -9 -P 1` (misses reparented orphans, and
  some images have no `pkill`); `stop`/`start` the container (loses the cache we just built).

## R7. Container-mode QC tamper detection

- **Decision**: reuse `snapshotHostWorkspace`/`verifyHostWorkspaceUnchanged`/
  `firstHostSnapshotOffender` on `<workWorkspaceDir>`, `<artifactsDir>`, `<importsDir>`,
  captured after artifact validation and immediately before the gatekeepers, then verified
  after every gatekeeper and after every QC round.
- **Rationale**: those helpers already produce SHA-256 + mode + symlink-target offenders in a
  deterministic order and are nil-safe; the only difference in container mode is *which*
  directories are guarded and *when* (no `qc-workspace-r<n>` clone can be handed to a single
  long-lived container, so the shared `/workspace` is audited in place).
- **Alternatives rejected**: an in-container read-only remount per QC round (impossible
  without restarting the container, which defeats the cache); trusting the prompt.
- **Consequence**: the `container_nesting` + container-runtime `PrepareQCRound` copy is no
  longer used; that branch is now host-runtime only.

## R8. Failing reaps must not fail the node

- **Decision**: a `ReapProcesses` error is recorded as a runner warning event and logged;
  the round continues.
- **Rationale**: the container is destroyed at epoch end, so a failed reap cannot leak
  beyond the epoch, while failing the node would surface a runtime hiccup as a work failure.
