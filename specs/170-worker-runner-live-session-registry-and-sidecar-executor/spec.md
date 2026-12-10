# Feature Specification: Worker Live-Session Registry & Read-Only Sidecar Executor (`170-worker-runner-live-session-registry-and-sidecar-executor`)

**Feature Branch**: `170-worker-runner-live-session-registry-and-sidecar-executor`

**Created**: 2026-12-10

**Status**: Approved

**Input**: `docs/stage11/README.md`, `docs/stage11/sidecar-ask-native-fork-design.md` (D2/D4/D6/D7), `docs/stage11/170-worker-runner-live-session-registry-and-sidecar-executor.md`, `internal/session/{runner,gates}.go`, `internal/worker/runner/{worker_runner,types,host_launcher}.go`, `internal/harness/runtime/{types,client,container_runner}.go`, `internal/sandbox/runtime/spec.go`.

## Scope

Slice 170 is the `internal/worker/runner` foundation of the Stage 11 Sidecar Ask feature tree. It
adds (a) a session-open hook in `internal/session`, (b) a per-`WorkerRunner.Run` live-session
metadata registry, and (c) a read-only sidecar fork executor. It does **not** add the daemon-side
`SidecarManager`, the Dapr RPCs, the REST endpoints, the CLI command, or the MCP tools — those are
slices 171–174.

Hard exclusions: `NodeContainerSpec` fields and the shared node container start arguments,
`internal/worker/daemon/**`, `internal/actor/**`, `internal/server/**`, `web/**`, `plugins/**`, and
`wontonsched` slot acquisition.

### User Story 1 - Session-Open Hook (Priority: P1)

`internal/session` exposes an optional `OnSessionOpened func(sessionID string, caps harnessruntime.Capabilities)`
on `WorkSessionConfig` and `QCSessionConfig`. It fires immediately after `RetryExecutor.OpenWithRetry`
succeeds (or reopens) the session and **before** the first `RunTurn`, so the caller can register live
session metadata for a session that the first turn will use.

- The hook receives the real session ID and the plugin capabilities reported by `cfg.Opener.Capabilities(ctx)`.
- A failing capability probe is fail-closed: the hook receives zero capabilities (so no fork is ever
  offered) and the phase still succeeds.
- `harnessruntime.Event` and `daemon.LogEvent` are unchanged; the hook is a Go callback, not an event.
- `RunArbitratorPhase`, `RunWorkNegotiation`, and `RunQCNegotiation` never expose the hook, so
  `duo_review` expert sessions can never be registered.

**Independent Test**: `session.RunWorkPhase` with a scripted opener records exactly one
`OnSessionOpened` call carrying the session ID and `SupportsSessionFork`, and it happens before the
first `RunTurn`.

---

### User Story 2 - Live Session Registry (Priority: P1)

`internal/worker/runner` gains `LiveSessionRegistry`, owned by one `WorkerRunner.Run(ctx, NodeExecutionRequest)`:

- `Register(LiveSessionRecord) bool` records `work`/`qc` metadata and updates `ActiveRole` to that role.
- `Snapshot() []LiveSessionRecord` returns a deterministic, defensive copy (work before qc).
- `Resolve(role string) (LiveSessionRecord, error)` returns the record for `work`/`qc`
  (case-insensitive); an empty role resolves the current `ActiveRole`; an unknown or not-yet-opened
  role returns `ErrSidecarSessionNotFound` (wrapped, `errors.Is`-compatible).
- Roles other than `work`/`qc` (i.e. `expert1`/`expert2`) are rejected outright, so arbitration
  experts can never be registered nor overwrite `ActiveRole = "qc"`.
- `NodeExecutionRequest.LiveSessions *LiveSessionRegistry` lets the daemon inject the registry.

The record distinguishes the three directories that must not be confused: `HostSessionStoreDir`
(the host `work-session-store`/`qc-session-store` root), `HostWorkspaceDir` (`workWorkspaceDir`, i.e.
the nesting work dir when `container_nesting` is on, never `trusted-repo`), and `WorkingDirectory`
(`/workspace` in containers, the work clone on the host, and `<execRoot>/qc-workspace-r<round>` for
host QC so Claude's `<cwd-hash>` transcript lookup hits).

**Independent Test**: register `work` then `qc`; assert `ActiveRole`, role resolution, snapshot
ordering, defensive copying, `ErrSidecarSessionNotFound` for an unknown role, and that an `expert1`
registration is ignored.

---

### User Story 3 - Read-Only Sidecar Executor (Priority: P1)

`SidecarExecutor.Open(ctx, LiveSessionRecord) (*SidecarSession, error)` forks the source session
natively into an isolated read-only session.

- **Fast fail**: when `rec.SupportsSessionFork` is false the call returns `ErrSidecarUnsupported`
  **before** any container start or plugin process spawn (zero startup cost, launcher never called).
- **Container mode** reuses `ContainerSessionLauncher` with `SessionLaunchRequest.NodeContainer = nil`:
  - the sandbox copy has `ContainerNesting = nil`, and the layout has `AllocatedDevices = nil` and
    `NestingStorageVolume = ""` — a read-only sidecar never starts a second DinD engine nor steals
    the main container's allocated GPU CDI devices;
  - `/workspace` is a `:ro` mount of `rec.HostWorkspaceDir` (`ReadOnlyWorkspace = true`), and
    `/.sofa/artifacts` (`ReadOnlyArtifacts = true`), `/.sofa/imports`, `/.sofa/bundle` and
    `/.sofa/harness` are all `:ro`;
  - `/.sofa/session-store` is an `:rw` mount of `rec.HostSessionStoreDir`, and the fork's
    `OpenSessionRequest.SessionStoreDirectory` is exactly `/.sofa/session-store` (never the shared
    container's `/.sofa/session-store/work`) with `WorkingDirectory = /workspace`;
  - the plugin transport is delegated to `harnessruntime.NewContainerRunnerFunc` /
    `sandboxruntime.RequiresTCPPluginTransport`, so Linux containers use a private temp-dir UDS and
    non-Linux hosts (and Linux isolated kernels) use a random loopback port.
- **Host mode** (`sandbox.runtime == "host"`) spawns a host plugin subprocess whose `baseEnv` carries
  `GIT_OPTIONAL_LOCKS=0` (a read-only `git status`/`git diff` must never create `.git/index.lock`,
  which would trip `hostQC.verifyIsolation()`), with `SessionStoreDirectory = rec.HostSessionStoreDir`
  and `WorkingDirectory = rec.WorkingDirectory`.
  - `claude` (and any other harness with built-in read-only file tools) hard-blocks every tool that
    `session.IsReadOnlyBuiltInTool` rejects, including `Bash` and sub-agent tools.
  - `codex` hard-blocks `apply_patch`/`fileChange` and every non-`shell`/`Bash` writer while allowing
    `shell`/`Bash`, which Codex itself confines with its native `sandbox = "read-only"` OS sandbox.
- Both modes fix `PermissionMode = "read_only"`, `ForkFromSessionID = rec.SessionID`, `HostTools = nil`
  (zero `sofa_*` / `go_tool` / `external_tool`), `MCPServers = nil`, and reuse the source session's
  `(Model, Profile, ReasoningEffort, Provider, HarnessEnv, HarnessOptionsJSON)` verbatim; a concise
  read-only sidecar system prompt is injected.
- `SidecarSession.Close(ctx)` closes the harness session, closes the plugin client and force-removes
  the standalone sidecar container exactly once (idempotent, leak-free).

**Independent Test**: unit tests substitute the container/host launcher seams and assert the
read-only mount spec (`BuildRunArgs` yields `:ro` for `/workspace`, `/.sofa/artifacts`,
`/.sofa/imports`, `/.sofa/harness`), the `/.sofa/session-store` and `/workspace` paths, empty
`HostTools`/`MCPServers`, `PermissionMode == "read_only"`, `ForkFromSessionID` passthrough, the
Claude-vs-Codex host gate branches, `GIT_OPTIONAL_LOCKS=0`, the zero-launch fast fail, and idempotent
`Close`.

## Functional Requirements

- **FR-001**: `WorkSessionConfig.OnSessionOpened` and `QCSessionConfig.OnSessionOpened` are optional
  (`nil` means no hook) and fire once per successful session open, before the first `RunTurn`.
- **FR-002**: The capability probe for the hook must never fail the phase.
- **FR-003**: `LiveSessionRegistry` must be safe for concurrent `Register`/`Resolve`/`Snapshot`.
- **FR-004**: `LiveSessionRegistry` must reject any role outside `work`/`qc`.
- **FR-005**: `ErrSidecarSessionNotFound` and `ErrSidecarUnsupported` are exported and `errors.Is`-matchable.
- **FR-006**: `SidecarExecutor.Open` must not start any process or container when the source session
  does not support forking.
- **FR-007**: The sidecar session must never receive host tools, MCP servers, or writable mounts.
- **FR-008**: `SidecarSession.Close` must be idempotent and must close the plugin client so the
  standalone container is removed.

## Success Criteria

- **SC-001**: `go test ./internal/session/... ./internal/worker/runner/... -count=1` passes.
- **SC-002**: `go run ./scripts/check-go-quality.go` (gofmt + `go vet ./...` + full `go test ./... -count=1`) passes.
- **SC-003**: Non-forking harnesses fail with `ErrSidecarUnsupported` and zero launcher invocations.
- **SC-004**: No file outside the blueprint's exact modification list is touched.

## Key Entities

- **`LiveSessionRecord`** — one opened `work`/`qc` harness session plus every launch input a read-only
  fork needs.
- **`LiveSessionRegistry`** — per-run thread-safe map `role -> record` plus `ActiveRole`.
- **`SidecarSession`** — one forked read-only harness session; embeds `harnessruntime.Session` and
  owns idempotent teardown.
- **`SidecarExecutor`** — builds and launches the isolated read-only fork for a record.
