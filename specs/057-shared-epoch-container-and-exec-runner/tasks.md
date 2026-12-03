# Tasks: Single Shared Epoch Node Container, `exec` Rounds, Reaping, Container QC Tamper Guard

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

**Prerequisite**: `specs/057-shared-epoch-container-and-exec-runner/{spec.md,research.md,data-model.md,contracts/,quickstart.md,checklists/requirements.md,plan.md}`

Legend: every story lists failing tests **before** implementation tasks (Constitution II).

## Story 1 — Sandbox engine node-container surface (`internal/sandbox/runtime`)

### Tests first (RED)

- [x] T1.1 `podman_test.go`: `TestPodmanStartNodeContainerDualRoleMounts` — asserts the
      detached long-lived blocking entrypoint and all eight role bind mounts
      (`harness/skills/tools/session-store` × `{work,qc}`) plus `/workspace/.git:ro` last.
- [x] T1.2 `podman_test.go`: `TestPodmanStartNodeContainerLinuxSocketMount` — Linux mounts
      `<plugin-sock>` at `/.sofa/plugin` and publishes no port.
- [x] T1.3 `podman_test.go`: `TestPodmanStartNodeContainerPublishesPluginPort` — Windows/macOS
      publish `-p 127.0.0.1::19500` once and report `HostPluginPort`.
- [x] T1.4 `podman_test.go`: `TestPodmanStartNodeContainerSingleSidecar` — nesting starts at
      most one sidecar and ports are discovered through it.
- [x] T1.5 `podman_test.go`: `TestPodmanStopNodeContainerIdempotent` — an absent container is
      not an error and sidecar/volumes are released.
- [x] T1.6 `podman_test.go`: `TestPodmanReapProcessesKillsSpawnedProcesses` — the generated
      reap script kills non-PID-1 processes and never PID 1 or the reaper itself.
- [x] T1.7 `podman_test.go`: `TestPodmanRunGatekeepersInExistingContainer` — a non-empty
      `ExistingContainerName` drives gatekeepers through `Engine.Exec` and creates no
      container.
- [x] T1.8 Compile the new `Engine` methods into every implementer/fake
      (`host.go`, `dispatch.go`, `tool_handler_test.go`, `node_integration_test.go`,
      `run_integration_test.go`, `server_integration_test.go`, `probe_handler_test.go`,
      `runner_test.go`).

### Implementation

- [x] T1.9 `spec.go`: add `NodeContainerSpec`, `NodeContainerHandle`,
      `NodeContainerBlockingScript`, `ContainerPluginDir`, `ContainerPluginPort`,
      `SessionMountLayout.RoleMounts`, `GatekeeperRunSpec.ExistingContainerName`, and the
      three `Engine` methods.
- [x] T1.10 `spec.go`: render `RoleMounts` in `buildRunArgs` between the system mounts and
      the workspace mounts.
- [x] T1.11 `podman.go`: `StartNodeContainer` (nested sidecar reuse, socket mount vs port
      publish, rollback on failure), `StopNodeContainer` (idempotent), `ReapProcesses`
      (`/proc/[0-9]*/stat` parser), `nodeReapScript`.
- [x] T1.12 `podman.go`: `RunGatekeepers` delegates to `execGatekeepers` when
      `ExistingContainerName` is set (still relocating bundle args, enforcing
      `RequireCleanTree` and the per-gatekeeper timeout).
- [x] T1.13 `host.go` / `dispatch.go`: fail-closed start on the host engine, nil-safe
      reap/stop for blank names, and routing by blank-name/sandbox runtime.

## Story 2 — `exec`-driven harness opener (`internal/harness/runtime`)

### Tests first (RED)

- [x] T2.1 `bridge_test.go`: `TestExecContainerOpenerArgsAndConfig` — `<runtime> exec -i`
      argv (no `run`, no image), `-w`/`-e` rendering, `AutoMTLS: true`, `SkipHostEnv: true`,
      `StartTimeout` and synced stderr preserved from `NewContainerOpener`.
- [x] T2.2 `bridge_test.go`: `TestExecContainerRunnerOsSpecificConfig` — Linux unix-socket
      and Windows/macOS TCP-19500 address translation in both directions.

### Implementation

- [x] T2.3 `exec_runner.go`: `ExecRunnerSpec`, `ExecContainerRunner`
      (`runner.Runner` + `runner.AddrTranslator`), `NewExecContainerRunnerFunc`.
- [x] T2.4 `exec_runner.go`: `ExecClientConfig` built from `baseClientConfig` and
      `NewExecContainerOpener`.

## Story 3 — Worker runner wiring (`internal/worker/runner`)

### Tests first (RED)

- [x] T3.1 `runner_test.go`: `TestWorkerRunnerSingleNodeContainerAcrossReworkRounds` — two
      gatekeeper/QC rework rounds produce exactly one `StartNodeContainer` and one
      `StopNodeContainer`, a container-private `/tmp/build-cache/x` written in round 1 is
      visible to round 2, `ReapProcesses` runs after every Work close, Gatekeeper and QC
      close, and every round targets the same container name.
- [x] T3.2 `runner_test.go`: `TestWorkerRunnerContainerQCTamperDetection` — a write to
      `/workspace` during a gatekeeper and to `/.sofa/artifacts` during QC each fail with the
      frozen text `worker runner: qc workspace tampered during read-only QC round <n>`.
- [x] T3.3 `runner_test.go`: `TestWorkerRunnerHostRuntimeSkipsNodeContainer` — a host sandbox
      never starts/reaps/stops a node container and keeps the `qc-workspace-r<n>` clone.
- [x] T3.4 `runner_integration_test.go` (`//go:build integration`):
      `TestWorkerRunnerIntegrationSharedNodeContainer` — real runtime, cache persistence
      across rounds and tamper rejection; skips cleanly without a runtime.

### Implementation

- [x] T3.5 `types.go`: `NodeContainerTarget` on `SessionLaunchRequest`; `Launch` selects
      `newExecContainerOpener` and rewrites the entrypoint to
      `/.sofa/harness/<role>/<basename>` when a target is present.
- [x] T3.6 `skills.go` + `internal/tool/runtime`: `ContainerSkillsRoot` and
      `ContainerToolsDir` so role-scoped container paths can be injected.
- [x] T3.7 `worker_runner.go`: compute `nodeExecutionContext` (container name, role dirs,
      plugin socket dir, exec enabled), start exactly one container after workspace
      preparation, and defer `StopNodeContainer` under a fresh timeout context.
- [x] T3.8 `worker_runner.go`: drive Work, Gatekeeper and QC through the shared container and
      call `ReapProcesses` after every Work close, Gatekeeper and QC close (failures are
      warnings, never fatal).
- [x] T3.9 `worker_runner.go`/`host_qc.go`: container QC guard — baselines for
      `<workWorkspaceDir>`, `<artifactsDir>`, `<importsDir>` before gatekeepers and
      before/after every QC round with the frozen tamper text; host path untouched.

## Story 4 — Verification

- [x] T4.1 `gofmt -l .` prints nothing.
- [x] T4.2 `go vet ./...` clean.
- [x] T4.3 `go test ./... -count=1` green.
- [x] T4.4 `go test -tags=integration ./internal/worker/runner/... ./internal/sandbox/runtime/... -count=1`
      (skips when no container runtime is available) and `go vet -tags=integration` build
      check for the touched packages.
- [x] T4.5 `/.sofa/artifacts/summary.md` written; no Git command executed.

## Story 5 — QC round 1 repair (all nine accepted blockers)

- [x] T5.1 QC-001 `NODE_START_ROLLBACK`: `PodmanEngine.StartNodeContainer` tracks
      `started`/`committed` and rolls a started container back through
      `StopNodeContainer` under `cleanupContext()`; tests cover failed and malformed port
      discovery with and without nesting plus the never-started `run` failure.
- [x] T5.2 QC-002 `QC_NEGOTIATION_UNGUARDED`: `qcNegotiationParams.QCRound` +
      `captureContainerQCGuard`/reap/verify around every container QC negotiation attempt,
      and a rejected negotiation turn is no longer persisted; regression test asserts the
      frozen text and that the ruling never reaches the ledger.
- [x] T5.3 QC-003 `GATEKEEPER_PER_EXEC_GUARD`: one gatekeeper command per
      `RunGatekeepers` dispatch so each command gets its own snapshot/reap/verify boundary;
      a container-mode `DirtyFiles` report fails immediately with the frozen tamper text
      instead of degrading into rework. Tests pin the per-command batches and the clean-tree
      case.
- [x] T5.4 QC-004 `QC_OFFENDER_CONTRACT`: `containerQCWorkspace.verify()` renders
      `<root label>: <relative path>` (and `<label>: .` for a missing root) with
      `workspace`/`artifacts`/`imports` labels; container-mode assertions updated to the
      full frozen messages.
- [x] T5.5 QC-005 `EXEC_ADDRESS_TRANSLATION`: `ExecContainerRunner.PluginToHost` and
      `HostToPlugin` implement both frozen mappings and preserve every other address;
      bridge tests assert both directions and malformed-address preservation.
- [x] T5.6 QC-006 `LINUX_PLUGIN_SOCKET_PATH_LENGTH`: the epoch mount keeps its full path
      while the host dials through a short `sha256`-derived symlink alias
      (`shortNodePluginSocketDir`); a real unix-socket test proves a long epoch path overflows
      `sun_path` and the alias bridges it.
- [x] T5.7 QC-007 `NESTED_RUNTIME_INTEGRATION_REGRESSION`: the nested end-to-end probes now
      assert the slice-057 shared sidecar/image store (marker present for gatekeeper and QC)
      instead of the obsolete clean-store isolation.
- [x] T5.8 QC-008 `NODE_TEARDOWN_EXIT_TESTS`: pause and cancellation teardown tests assert
      exactly one `StopNodeContainer` on a live fresh context, plus `SOFA_SCRIPTED_PAUSE_FOR_HUMAN`
      and pause/cancellation Podman integration cases that assert no leaked container or
      volume.
- [x] T5.9 QC-009 `NODE_STOP_BLANK_NAME`: `PodmanEngine.StopNodeContainer` rejects blank and
      whitespace targets without changing legacy `RemoveContainer` semantics; tests cover
      blank (container engine error), named-absent (nil) and host blank (no-op).
- [x] T5.10 QC-010 `SUMMARY_GATE_STATUS`: `/.sofa/artifacts/summary.md` distinguishes passed
      gates from the integration command that cannot run without a container runtime.
