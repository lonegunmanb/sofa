# Feature Specification: Single Shared Epoch Node Container, `exec`-Driven Rounds, Orphan Reaping and Container QC Snapshot Tamper Detection

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/057-shared-epoch-container-and-exec-runner.md` (verbatim authority)

## Goal

For a container-backed worker sandbox, start exactly **one** long-lived node container per
`(node, epoch)` execution, and drive every `Work` round, every deterministic `Gatekeeper`
command, and every read-only `QC` round serially through `<runtime> exec` into that single
container. Cross-round toolchain caches (`GOCACHE`, `/go/pkg/mod`, Cargo/npm/pip caches,
`/tmp`) must survive every rework round, because they live in the container's own writable
layer instead of a throwaway per-session container.

Two runtime hard guards are added on top:

1. after every `exec` round (Work session close, every Gatekeeper, QC session close) all
   orphan/daemon child processes left by that round are reaped inside the container, so a
   stray background process can never hold port `19500` or keep mutating `/workspace`;
2. because the shared container mounts `/workspace`, `/.sofa/artifacts` and `/.sofa/imports`
   writable, container-mode `Gatekeeper` and `QC` rounds are guarded by the same host-side
   SHA-256 + mode + symlink-target baseline snapshots that `host_qc.go` already uses for the
   host runtime. Any add/modify/delete fails the node immediately.

## Non-Goals

- No change to the `runtime == "host"` sandbox behaviour: the disposable
  `qc-workspace-r<n>` shallow clone with double snapshots stays exactly as it is.
- No change to the legacy per-session `ContainerRunner` (`NewContainerOpener`) used by
  single-shot sessions outside the worker node lifecycle.
- No new HCL block or attribute; no `golden` capability is re-implemented.
- No web/UI change.

## Frozen Contracts

1. **Engine surface** (exact names, `internal/sandbox/runtime/spec.go`):

   ```go
   StartNodeContainer(ctx context.Context, spec NodeContainerSpec) (NodeContainerHandle, error)
   ReapProcesses(ctx context.Context, containerName string) error
   StopNodeContainer(ctx context.Context, containerName string) error
   ```

2. **Single container per epoch**: one `StartNodeContainer` and one `StopNodeContainer` per
   `WorkerRunner.Run` invocation, regardless of how many Work/Gatekeeper/QC rework rounds
   run. `StopNodeContainer` is deferred under a fresh timeout context, so success, failure,
   cancellation and human pause all tear the container (and its optional nesting sidecar)
   down 100%.
3. **Node container mount layout**: `/workspace` per `writable_paths` with `/workspace/.git`
   mounted read-only **last**, `/.sofa/bundle:ro`, `/.sofa/imports:ro`,
   `/.sofa/artifacts:rw`, and both roles mounted in one start:
   `/.sofa/harness/{work,qc}:ro`, `/.sofa/skills/{work,qc}:ro`,
   `/.sofa/tools/{work,qc}:ro`, `/.sofa/session-store/{work,qc}:rw`.
4. **Blocking entrypoint**: `--entrypoint /bin/sh` + `-c` with
   `trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done`, launched `-d`
   (detached).
5. **Cross-round plugin channel**: Linux mounts `<execRoot>/plugin-sock` at
   `/.sofa/plugin`; Windows/macOS publish `-p 127.0.0.1::19500` once (on the nesting sidecar
   when `container_nesting` is on) and report the discovered host port as
   `NodeContainerHandle.HostPluginPort`.
6. **Plugin launch without `run`**: `NewExecContainerOpener` starts the role entrypoint
   (`/.sofa/harness/work/...` or `/.sofa/harness/qc/...`) with
   `<runtime> exec -i [-w <dir>] [-e PLUGIN_...]`, keeping `AutoMTLS: true`,
   `SkipHostEnv`, logger, synced stderr and start timeout identical to
   `NewContainerOpener`. Address translation is bidirectional: Linux
   `/.sofa/plugin/<sock>` ↔ `<PluginSocketDir>/<sock>`; non-Linux
   `127.0.0.1:19500` (container side) ↔ `127.0.0.1:<HostPluginPort>` (host side). Any address
   outside those forms is preserved unchanged rather than rejected.
7. **Gatekeeper reuse**: `GatekeeperRunSpec.ExistingContainerName` non-empty makes
   `RunGatekeepers` execute every gatekeeper command with `Engine.Exec` inside the existing
   node container instead of creating a per-round container.
8. **Reap invariant**: `ReapProcesses` sends `SIGKILL` to every process in the container
   except PID `1` and the reap command itself (own PID plus its parent chain). PID `1` must
   never be signalled.
9. **Container QC tamper text** (frozen):
   `worker runner: qc workspace tampered during read-only QC round <n>: <root label>: <relative path>`,
   where the label is `artifacts` or `imports` and a missing root reports `.`.
   The fatal comparison is scoped to the measurement roots: workspace mutations are **never**
   fatal and are restored deterministically on the host instead (pre-round QC boundary commit,
   then `git reset --hard <preQCHead>` + `git clean -fd`, with one `session_warning` listing the
   reverted paths). Workspace handling is superseded by
   `specs/issue-15-container-qc-workspace-restore/spec.md`, which owns its contracts C1-C7.
   The same guard covers the QC negotiation round, because it executes in the same writable
   container: a rejected negotiation must neither pass the node directly nor persist its
   rulings.
10. **Per-command guard boundary**: each gatekeeper command and each QC/negotiation session is
    snapshotted, reaped and verified on its own boundary, so restoration and daemons cannot
    mask or outlive a violation.
11. **Stop idempotence**: stopping an absent/already-removed *named* container is not an
    error; a blank/whitespace target is an error on the container engine (the host engine
    keeps its blank-name no-op).
12. **Start rollback**: a container already created by `run` is removed via
    `StopNodeContainer` under a fresh bounded context when the start path fails afterwards
    (for example a failed or malformed port discovery), with or without nesting.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - One container per epoch preserves caches across rework rounds (Priority: P1)

As an operator running a container-sandboxed worker with gatekeeper and QC rework rounds, I
want every round to reuse the same container, so a `go build` cache written in round 1 is
still there in round 2 and rework rounds are fast and deterministic.

**Acceptance Scenarios**:

1. **Given** a node with a container sandbox and two gatekeeper/QC rework rounds, **When**
   `Run` completes, **Then** `StartNodeContainer` was called exactly once and
   `StopNodeContainer` exactly once.
2. **Given** a container-private cache file written under `/tmp/build-cache` during round 1,
   **When** round 2's gatekeeper and rework Work session run, **Then** they execute in the
   same container (same container name) and the file is still visible.
3. **Given** a node that fails, pauses for a human, or is cancelled, **When** `Run` returns,
   **Then** the node container and its optional sidecar are gone.

### User Story 2 - Orphan processes never survive a round (Priority: P1)

As an operator, I want the runner to reap every leftover background process after each round,
so a leaked test daemon cannot keep port `19500` busy or keep writing to `/workspace`.

**Acceptance Scenarios**:

1. **Given** a Work session that spawned a background process, **When** the session closes,
   **Then** `ReapProcesses` runs for the node container before the next phase.
2. **Given** a gatekeeper command that daemonized, **When** the gatekeeper returns, **Then**
   `ReapProcesses` runs.
3. **Given** a QC session close, **Then** `ReapProcesses` runs.

### User Story 3 - Container QC cannot tamper with the published state (Priority: P1)

As an operator, I want the host-side comparison to fail the node as soon as a container-mode
gatekeeper or QC session writes to the artifact or import directory, because those host
directories are mounted writable into the shared container and the verdict reads them, while a
workspace write is rolled back to the pre-round state so legitimate build and test caches can
never kill a healthy node.

**Acceptance Scenarios**:

1. **Given** a gatekeeper that creates `tampered.txt` in `/workspace`, **When** the gatekeeper
   returns, **Then** the node is not failed: the host restores the workspace to the pre-round
   QC boundary commit and one `session_warning` lists the reverted paths.
2. **Given** a QC session that modifies `/.sofa/artifacts/report.json`, **When** the QC round
   ends, **Then** the node fails with the same frozen text naming the artifacts root.
3. **Given** an unchanged workspace, **When** the rounds complete, **Then** no tamper error and
   no restore warning is reported.

### User Story 4 - Host runtime behaviour is untouched (Priority: P2)

As an operator using `runtime = "host"`, my QC isolation must not change.

**Acceptance Scenarios**:

1. **Given** a host worker sandbox, **When** QC runs, **Then** the `qc-workspace-r<n>`
   shallow clone and its double snapshot verification still apply, and no node container is
   started or reaped.

## Deterministic Invariants

1. `StartNodeContainer` runs strictly after `execRoot`/workspace preparation and strictly
   before the first Work session; `StopNodeContainer` always runs even when the body exits
   through an error path.
2. Work, Gatekeeper and QC never run concurrently; each round is serialized by `exec`.
3. Role separation is enforced by mounts only: `work` and `qc` never share a harness dir,
   skills dir, tools dir or session store.
4. Container QC tamper baselines cover exactly `<artifactsDir>`, `<importsDir>`, in that
   deterministic order, deduplicated. `<workWorkspaceDir>` is anchored by a pre-round QC
   boundary commit and restored on the host instead of being compared, so ignored caches
   survive while tracked edits and untracked source files are reverted (host-runtime QC keeps
   its `<workspaceDir>`, `<artifactsDir>`, `<importsDir>` baseline unchanged).
5. A missing online container never turns a successful node into a failure at teardown.

## Failure and Recovery Cases

| Case | Required behaviour |
|------|--------------------|
| `StartNodeContainer` fails | Node fails with the start error; no teardown call is issued for a container that was never created |
| Port discovery fails on non-Linux | Container is removed (rollback) and the start error is returned |
| Work session launch fails inside the node container | Node fails; deferred stop still removes the container and sidecar |
| Cancellation / stall timeout | Deferred stop runs under a fresh `context.Background()` timeout |
| `ReapProcesses` fails | Warning event emitted; the node result is not rewritten, because the container is destroyed at epoch end |
| Gatekeeper/QC writes to the workspace | Host restores the workspace to the pre-round QC boundary commit (`git reset --hard <preQCHead>` + `git clean -fd`, never `-x`) and emits one `session_warning` with the reverted paths; the node keeps its normal verdict |
| Gatekeeper/QC writes to the artifacts or imports root | Node fails with the frozen tamper text before the verdict or artifacts are published |
| QC boundary commit or workspace restore fails | Warning event emitted; the node is never failed by the restore |
| `StopNodeContainer` on an absent container | Treated as success (idempotent) |
