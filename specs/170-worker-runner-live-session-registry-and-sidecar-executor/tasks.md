# Tasks: Worker Live-Session Registry & Read-Only Sidecar Executor (`170`)

**Input**: `specs/170-worker-runner-live-session-registry-and-sidecar-executor/spec.md`, `plan.md`,
`docs/stage11/170-worker-runner-live-session-registry-and-sidecar-executor.md`.

**TDD discipline**: every story lists its failing tests first (Red), then the implementation that
turns them green, then the refactor/verification step. All tasks are complete.

## Phase 1 - Setup & evidence (T000)

- [x] T000 Read `docs/stage11/README.md`, `docs/stage11/sidecar-ask-native-fork-design.md` (D2/D4/D6/D7)
      and the slice 170 blueprint verbatim; verified the real symbol names (`WorkSessionConfig` /
      `QCSessionConfig`, `OpenWithRetry` call sites, `SessionLaunchRequest`, `sessionMountLayoutFor`,
      `BuildRunArgs`, `HostSessionLauncher.baseEnv`) before scoping any change.

## Phase 2 - User Story 1: session-open hook (P1)

- [x] T001 (Red) Add `TestOnSessionOpenedFiresBeforeFirstTurn`, `TestOnSessionOpenedProbeFailureIsFailClosed`
      and `TestOnSessionOpenedFiresForQCPhase` in `internal/worker/runner/sidecar_executor_test.go`;
      observed `undefined: ...` Red state for the whole slice with `go vet ./internal/worker/runner/`.
- [x] T002 (Green) `internal/session/gates.go`: export `IsReadOnlyBuiltInTool` wrapping the existing
      `isReadOnlyBuiltInTool` allowlist.
- [x] T003 (Green) `internal/session/runner.go`: add `OnSessionOpened` to `WorkSessionConfig` and
      `QCSessionConfig`, plus `notifySessionOpened`, and call it right after `OpenWithRetry` succeeds
      and before the first `RunTurn` in `RunWorkPhase`/`RunQCPhase`. Probing is fail-closed (a probe
      error reports zero capabilities and never fails the phase). `harnessruntime.Event` and
      `daemon.LogEvent` are untouched; the arbitrator/negotiation phases do not expose the hook.
- [x] T004 (Refactor) Documented the fail-closed probe contract on the exported hook field.

## Phase 3 - User Story 2: live session registry (P1)

- [x] T005 (Red) Add `TestLiveSessionRegistryRegisterResolveSnapshot`,
      `TestLiveSessionRegistryRejectsArbitrationExperts` and
      `TestLiveSessionRegistrationFromWorkAndQCMountLayouts`.
- [x] T006 (Green) `internal/worker/runner/sidecar_registry.go`: `LiveSessionRecord` (role, session id,
      fork capability, harness name, model/profile/reasoning/provider, harness env/options, sandbox,
      `ExecRoot`, bundle/imports/artifacts, `HostWorkspaceDir`, `HostSessionStoreDir`,
      `WorkingDirectory`, `HarnessDir`, and the launch inputs `Harness`/`Platform`/`ResolveOpts`).
- [x] T007 (Green) `LiveSessionRegistry`: mutex-guarded map plus `ActiveRole`; `Register` rejects every
      non-`work`/`qc` role (so `expert1`/`expert2` can never overwrite `ActiveRole = "qc"`);
      `Resolve("")` returns the active role and unknown roles return `ErrSidecarSessionNotFound`;
      `Snapshot()` is deterministic (work before qc). All returned records are defensive deep copies.
- [x] T008 (Green) `ErrSidecarSessionNotFound` and `ErrSidecarUnsupported` sentinels.
- [x] T009 (Green) `liveSessionRegistration.callback()` builds the phase hook from the mount layout and
      base session; it returns `nil` for a nil registry and a no-op hook for non-forkable roles.
- [x] T010 (Green) `internal/worker/runner/types.go` + `worker_runner.go`: `NodeExecutionRequest.LiveSessions`,
      `workAttemptParams.ExecRoot`, and `OnSessionOpened` wiring in `runWorkAttempt` (role `work`) and
      `runQCRound` (role `qc`), passing the phase layout, base session, harness, platform and resolve
      options.

## Phase 4 - User Story 3: read-only sidecar executor (P1)

- [x] T011 (Red) Add `TestSidecarExecutorRejectsUnsupportedForkBeforeLaunch`,
      `TestSidecarExecutorContainerReadOnlyLayoutAndForkConfig`,
      `TestSidecarExecutorContainerUsesStandaloneLauncherWithReadOnlyLayout`,
      `TestSidecarExecutorHostModeHarnessGates`, `TestSidecarExecutorHostBaseEnvCarriesGitOptionalLocks`,
      `TestSidecarSessionCloseIsIdempotent`, `TestSidecarExecutorFailsWhenForkCapabilityDisappears`.
- [x] T012 (Green) `internal/worker/runner/sidecar_executor.go`: `SidecarExecutor` reusing
      `ContainerSessionLauncher` (`NodeContainer = nil`) and `HostSessionLauncher`, with injectable
      launcher/installer/timeout/logger seams.
- [x] T013 (Green) Container layout: sandbox copy with `ContainerNesting = nil`,
      `AllocatedDevices = nil`, `NestingStorageVolume = ""`, no tools/tool-IPC/role mounts,
      `ReadOnlyWorkspace`/`ReadOnlyArtifacts` true, empty `WritablePaths`, `/:ro` for
      `/workspace`, `/.sofa/artifacts`, `/.sofa/imports`, `/.sofa/bundle`, `/.sofa/harness`, and
      `rec.HostSessionStoreDir` at `/.sofa/session-store` (`:rw`).
- [x] T014 (Green) Fork session config: `ForkFromSessionID = rec.SessionID`,
      `SessionStoreDirectory = "/.sofa/session-store"`, `WorkingDirectory = "/workspace"`,
      `PermissionMode = "read_only"`, `HostTools = nil`, `MCPServers = nil`, no tool handlers/MCP
      servers, and the source `(Model, Profile, ReasoningEffort, Provider, HarnessEnv,
      HarnessOptionsJSON)` reused plus a concise read-only system prompt.
- [x] T015 (Green) Host mode: `SessionStoreDirectory = rec.HostSessionStoreDir`,
      `WorkingDirectory = rec.WorkingDirectory`, `GIT_OPTIONAL_LOCKS=0` injected exactly once into the
      launcher base env, and a per-harness `PreToolUseHook` (claude: `session.IsReadOnlyBuiltInTool`
      allowlist only, denying Bash/Write/Edit/sub-agents/host tools; codex: allow `shell`/`Bash` plus
      the read-only builtins and deny `apply_patch`/`fileChange`/everything else).
- [x] T016 (Green) Fast fail and teardown: `ErrSidecarUnsupported` before any container/process starts
      when the record - or the freshly probed plugin - cannot fork; every post-launch failure closes
      the handle; `SidecarSession.Close` is `sync.Once`-guarded, nil-ctx safe and idempotent.

## Phase 5 - Verification & artifacts

- [x] T017 `gofmt -w` on every touched file.
- [x] T018 `go test ./internal/session/... ./internal/worker/runner/... -count=1` green.
- [x] T019 `go run ./scripts/check-go-quality.go` green (gofmt check + `go vet ./...` + full
      `go test ./... -count=1 -p 1`).
- [x] T020 Confirmed the forbidden areas are untouched: no change to `NodeContainerSpec`, the shared
      node container start arguments, `internal/worker/daemon/**`, `internal/actor/**`,
      `internal/server/**`, `web/**`, `plugins/**`, or `wontonsched`.
- [x] T021 Wrote `/.sofa/artifacts/summary.md`.
