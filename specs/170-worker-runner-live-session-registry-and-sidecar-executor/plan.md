# Implementation Plan: `170-worker-runner-live-session-registry-and-sidecar-executor`

**Branch**: `170-worker-runner-live-session-registry-and-sidecar-executor`

**Spec**: [spec.md](./spec.md)

**Blueprint**: `docs/stage11/170-worker-runner-live-session-registry-and-sidecar-executor.md`

## Technical Context

- **Language/Version**: Go 1.27 (module `github.com/lonegunmanb/sofa`)
- **Primary deps**: `internal/harness/runtime` (go-plugin gRPC opener), `internal/sandbox/runtime`
  (`SessionMountLayout`, `BuildRunArgs`, `RequiresTCPPluginTransport`), `internal/harness/installer`,
  `internal/session`
- **Storage**: none (session metadata lives in memory for the lifetime of one `WorkerRunner.Run` call)
- **Testing**: Go Tier 1 unit tests only; the launcher seams (`SessionLauncher`) are substituted so no
  container runtime, plugin process, or network is required
- **Constraints**: no `NodeContainerSpec` change, no `internal/worker/daemon/**`,
  `internal/actor/**`, `internal/server/**`, `web/**`, or `plugins/**` change, no `wontonsched`
  slot acquisition

## Constitution Check

- `golden` capabilities untouched — no HCL/planning code is modified.
- Pure domain packages stay transport-free: `LiveSessionRegistry` and `SidecarExecutor` are plain Go
  structs that only depend on the injected `SessionLauncher`/`Installer` boundaries.
- Runtime safety invariants preserved: read-only isolation is enforced by mount flags, an empty host
  tool surface, and hard `PreToolUseHook` denies — never by prompting the model.
- Red → Green → Refactor honored: the failing test file was written and observed failing (undefined
  symbols) before any production code was added.

## Phase 0 - Research / Evidence

- `internal/session/runner.go` opens the Work session at `RunWorkPhase` (`retryExec.OpenWithRetry`,
  line ~260) and the QC session at `RunQCPhase` (line ~390). Both are the only phase entries that
  may register a live session: `RunArbitratorPhase`, `RunWorkNegotiation`, and `RunQCNegotiation`
  open their own sessions without the hook, which structurally excludes `expert1`/`expert2`.
- `RetryExecutor.OpenWithRetry` returns `(runtime.Session, runtime.SessionConfig, error)`; the phase
  only needs to probe `cfg.Opener.Capabilities(ctx)` once after the open.
- `isReadOnlyBuiltInTool` (`internal/session/gates.go:830`) already normalizes casing and covers
  Claude/Copilot read-only built-ins; only an exported wrapper is required.
- `ContainerSessionLauncher.Launch` already implements the standalone single-session container path
  (`NodeContainer == nil`) including `Installer.Prepare`, `harnessruntime.NewContainerOpener`, and
  the UDS-vs-TCP selection through `sandboxruntime.RequiresTCPPluginTransport`. Reusing it verbatim
  avoids duplicating any of that logic.
- `sandboxruntime.BuildRunArgs` renders `Bundle`, `Skills`, `Imports`, `Tools`, and `HarnessDir` as
  `:ro` unconditionally, and `Artifacts` as `:ro` when `ReadOnlyWorkspace || ReadOnlyArtifacts`;
  `SessionStoreDir` is `:rw`. Setting `ReadOnlyWorkspace = true`, `ReadOnlyArtifacts = true` is
  therefore sufficient to make every sidecar mount read-only except the session store.
- `HostSessionLauncher` takes `BaseEnv func() []string`, so `GIT_OPTIONAL_LOCKS=0` can be injected
  without touching the launcher (which is shared with the Work/QC phases).
- In `runQCRound`, `qcRoundParams.WorkspaceDir` is already the host QC clone
  (`<execRoot>/qc-workspace-r<round>`) on the host runtime and `workWorkspaceDir` (the nesting work
  dir) in container mode, and `qcRoundParams.SessionStoreDir` is `qcStoreDir`; the registry record can
  therefore be derived from the same `SessionMountLayout` + `SessionConfig` the phase already builds.

## Phase 1 - Design

### 1. `internal/session` hook

```go
// OnSessionOpened fires after the harness session is open and before the first turn, so callers can
// register live session metadata (Stage 11 sidecar ask) while the session is still in use.
OnSessionOpened func(sessionID string, caps runtime.Capabilities)
```

`notifySessionOpened(ctx, hook, opener, sessionID)` probes `opener.Capabilities` and swallows probe
errors (fail-closed to zero capabilities). It is called in `RunWorkPhase` right after
`activeSession` is published and in `RunQCPhase` at the equivalent point.

### 2. `LiveSessionRegistry` (`sidecar_registry.go`)

```go
const (SidecarRoleWork = "work"; SidecarRoleQC = "qc")

type LiveSessionRecord struct {
    Role                 string
    SessionID            string
    SupportsSessionFork  bool
    HarnessName          string
    HarnessDir           string
    Model, Profile, ReasoningEffort string
    Provider             *harnessruntime.ProviderConfig
    HarnessEnv           map[string]string
    HarnessOptionsJSON   []byte
    Sandbox              sandboxspec.SandboxConfig
    ExecRoot             string
    ArtifactsDir         string
    ImportsDir           string
    BundleDir            string
    HostSessionStoreDir  string
    HostWorkspaceDir     string
    WorkingDirectory     string
    // Launch inputs: re-preparing the identical plugin is the only way to start a host fork.
    Harness              harnessspec.HarnessConfig
    Platform             harnessinstaller.Platform
    ResolveOpts          harnessinstaller.ResolveOptions
}
```

- `NewLiveSessionRegistry()`, `Register(rec) bool` (rejects non-`work`/`qc` roles after
  normalization, deep-copies the mutable fields), `ActiveRole()`, `Snapshot()`, `Resolve(role)`.
- `ErrSidecarSessionNotFound`, `ErrSidecarUnsupported` are package-level sentinels.

### 3. `SidecarExecutor` (`sidecar_executor.go`)

```go
type SidecarExecutor struct {
    Installer    *harnessinstaller.Installer
    StartTimeout time.Duration
    HostOS       string
    HostBaseEnv  func() []string
    HostLauncher SessionLauncher      // nil -> HostSessionLauncher with GIT_OPTIONAL_LOCKS=0
    ContainerLauncher SessionLauncher // nil -> ContainerSessionLauncher
    PluginLogger hclog.Logger
    PluginStderr io.Writer
}
```

`Open`:
1. `normalizeSidecarRole(rec.Role)`; `rec.SupportsSessionFork == false` → `ErrSidecarUnsupported`.
2. Build the fork `SessionConfig` (shared by both modes) from the record.
3. Container mode: clone the sandbox with `ContainerNesting = nil`, strip
   `AllocatedDevices`/`NestingStorageVolume`, `ReadOnlyWorkspace = true`,
   `ReadOnlyArtifacts = true`, `SessionStoreDir = rec.HostSessionStoreDir`, and launch through
   `ContainerSessionLauncher` with `NodeContainer = nil`.
4. Host mode: `HostSessionLauncher{BaseEnv: withGitOptionalLocks(...)}` and
   `PreToolUseHook = sidecarHostPreToolUseHook(rec.HarnessName)`.
5. `opener.Capabilities` sanity check (fork support) then `opener.Open`; on any failure the handle is
   closed so no container/process leaks.

`SidecarSession` embeds `harnessruntime.Session`, records `SourceRole`, `SourceSessionID`,
`HarnessName`, `SupportsSessionFork`, and closes the session + handle once via `sync.Once`.

### 4. `WorkerRunner` wiring

- `NodeExecutionRequest.LiveSessions *LiveSessionRegistry`.
- `runWorkAttempt` / `runQCRound` set `OnSessionOpened` to a small helper that builds the record from
  the request's `SessionMountLayout` + base `SessionConfig` and calls `Register`.

## Phase 2 - Test Plan (Tier 1, `sidecar_executor_test.go`, `package runner`)

| Test | Assertion |
| --- | --- |
| `TestLiveSessionRegistryRegisterResolveSnapshot` | role normalization, `ActiveRole`, snapshot order, defensive copies, `ErrSidecarSessionNotFound` |
| `TestLiveSessionRegistryRejectsArbitrationExperts` | `expert1`/`expert2` registration returns `false` and never changes `ActiveRole` |
| `TestSidecarExecutorRejectsUnsupportedForkBeforeLaunch` | `errors.Is(err, ErrSidecarUnsupported)` and zero launcher calls |
| `TestSidecarExecutorContainerReadOnlyLayoutAndForkConfig` | `:ro` mounts via `BuildRunArgs`, `/.sofa/session-store`, `/workspace`, empty host tools/MCP, `PermissionMode`, `ForkFromSessionID`, nil nesting/devices/volume |
| `TestSidecarExecutorHostModeHarnessGates` | Claude allowlist (`Read`/`Grep`/`Glob` allowed, `Bash`/`Write`/`Task` denied) vs Codex (`shell`/`Bash` allowed, `apply_patch`/`fileChange`/`Write` denied) |
| `TestSidecarExecutorHostBaseEnvCarriesGitOptionalLocks` | default host launcher `BaseEnv()` contains exactly one `GIT_OPTIONAL_LOCKS=0` |
| `TestSidecarSessionCloseIsIdempotent` | session close and handle close happen exactly once across repeated `Close` |
| `TestOnSessionOpenedFiresBeforeFirstTurn` | `session.RunWorkPhase` invokes the hook with the real session ID and capabilities before any `RunTurn` |

## Phase 3 - Rollout / Verification

1. `gofmt -l` on the touched packages.
2. `go test ./internal/session/... ./internal/worker/runner/... -count=1`.
3. `go vet ./...`.
4. `go run ./scripts/check-go-quality.go` (gofmt + vet + full `go test ./... -count=1`).

## Risks / Mitigations

- **Host mode double isolation**: the `PreToolUseHook` cannot be the only barrier, so
  `PermissionMode = "read_only"` is always set as well (Codex's native OS sandbox, Claude's CLI
  permission mode).
- **Session store collision**: the sidecar uses `/.sofa/session-store` (never the shared node
  container's `/.sofa/session-store/work`) and its own container name, so a fork can never overwrite
  the source session's transcript directory.
- **Leaking containers**: every failure path after `Launch` closes the handle, and `SidecarSession`
  teardown is `sync.Once`-guarded.
