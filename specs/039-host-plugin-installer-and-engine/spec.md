# Feature Specification: Cross-Platform Harness Plugin Installer, Host Subprocess Opener, and `HostEngine` (`039-host-plugin-installer-and-engine`)

**Feature Branch**: `039-host-plugin-installer-and-engine`

**Created**: 2026-12-02

**Status**: Approved

**Input**: `docs/stage4/README.md`, `docs/stage4/039-host-plugin-installer-and-engine.md`,
`docs/harness-plugin-contract.md`, `docs/architecture-contract.md`, `docs/hcl-contract.md`
(`runtime = "host"`), `specs/038-host-sandbox-schema-and-dev-guard/{spec.md,summary.md}`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Cross-Platform Plugin Entrypoint Resolution and `HostPath` (Priority: P1)

A developer runs `sofa server --dev` with `sandbox { runtime = "host" }` on Linux, macOS, or Windows.
The harness installer must resolve a native plugin bundle for the host platform and expose the exact host
executable so slice 040 can launch it:

- `Platform.Validate()` accepts `OS ∈ {linux, darwin, windows}` and `Arch ∈ {amd64, arm64}`; every other value is
  rejected with an error naming the allowed values, and `Platform.Key()` stays `<os>_<arch>`.
- On `platform.OS == "windows"`, both local-directory resolution and remote lock-file resolution probe the
  entrypoint in this exact priority: `sofa-harness-<name>.exe`, then `sofa-harness-<name>.cmd`, then
  `sofa-harness-<name>`. Every candidate must be a regular file; directories and symlinks are rejected. No
  `chmod` is attempted on Windows.
- On non-Windows platforms the bare `sofa-harness-<name>` is probed and `chmod 0755` is applied.
- `PreparedPlugin.HostPath` is the absolute, cleaned path of the resolved entrypoint.
- `PreparedPlugin.ContainerPath` remains exactly `"/.sofa/harness/" + filepath.Base(hit)`, so a Windows
  `.exe`/`.cmd` hit keeps its suffix in the container path used by the frozen harness contract.
- A verified remote cache hit (`.verified.sha256` marker plus regular non-symlink entrypoint) uses the same
  candidate list, so a cached `sofa-harness-<name>.exe`/`.cmd` resolves without re-downloading.
- Fresh remote extraction validates the extracted root entrypoint with the same candidate list.

**Independent Test**: `internal/harness/installer/installer_test.go` covers `windows_amd64` local `.exe` and
`.cmd`, `windows_amd64` remote install plus cache-hit resolution, `darwin_arm64` local and remote, `linux_amd64`
regression, symlink/directory rejection, and `HostPath`/`ContainerPath` assertions.

### User Story 2 - Sanitized Host Environment and Native Plugin Launch (Priority: P1)

The host runtime must launch a native harness plugin with the host environment minus sofa/git control tokens,
while keeping `PATH` and platform profile variables so the plugin process can start:

- `SanitizeHostBaseEnv(environ []string) []string` preserves entry order and values, and removes exactly:
  `APP_API_TOKEN`, `SOFA_API_TOKEN`, `SOFA_HARNESS_PLUGIN`, every key with prefix `PLUGIN_`, `GIT_DIR`,
  `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_TERMINAL_PROMPT`.
- Key comparison is case-insensitive (Windows environment variables are case-insensitive). `PATH`,
  `SYSTEMROOT`, `USERPROFILE`, and `HOME` are never removed.
- `NewHostSubprocessOpener(binPath, workDir string, baseEnv []string, opts OpenerOptions)` constructs
  `exec.Command(binPath)`, sets `cmd.Dir = workDir`, sets `cmd.Env = SanitizeHostBaseEnv(baseEnv)`, reuses
  `baseClientConfig` (`SkipHostEnv: true`, `AutoMTLS: true`), and the existing go-plugin start/ping/handshake
  path. It fails fast on an empty binary path.
- A real in-repo test gRPC plugin launched through this opener completes the handshake and returns
  `GetCapabilities` through the `AgentHarnessClient`.

**Independent Test**: `internal/harness/runtime/client_test.go` asserts the sanitizer table and launches
`testdata/loopbackplugin` through `NewHostSubprocessOpener`, asserting `HarnessName == "loopback"` and
`ProtocolVersion == 1`.

### User Story 3 - `HostEngine` and `DispatchEngine` Native Execution (Priority: P1)

`runtime = "host"` sandboxes execute gatekeepers and tools directly on the host without a container:

- `HostEngine.DetectPlatform` returns `Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}` without probing any
  container engine.
- `HostEngine.Exec` ignores `containerName`, rejects empty commands, runs the command in the supplied host
  `workDir`, wires `stdin`, captures stdout/stderr/exit code, and merges the caller environment over the
  sanitized host base environment.
- `HostEngine.RunGatekeepers` mirrors `PodmanEngine.RunGatekeepers` semantics exactly: validates the sandbox and
  host workspace, parses a positive per-gatekeeper `Timeout`, honors `ExpectExitCode`, snapshots and
  automatically restores the workspace for `RequireCleanTree` (reusing the existing snapshot/restore helpers),
  reports `GatekeeperFailure` on timeout/exit mismatch/dirty files, and returns `ctx.Err()` on cancellation.
- Gatekeeper working directory is `filepath.Join(spec.HostWorkspaceDir, filepath.FromSlash(gk.WorkingDir))`;
  absolute paths, drive prefixes, and `..` escapes are rejected before execution.
- Command arguments referencing `config/...` or `modules/...` that exist under `spec.BundleDir` but not under
  `spec.HostWorkspaceDir` are relocated to their real host paths under `spec.BundleDir`.
- `DispatchEngine` implements the unchanged `Engine` interface, routes `RunGatekeepers` by
  `spec.Sandbox.Runtime == sandboxspec.HostRuntime`, and routes `Exec` with an empty `containerName` to
  `HostEngine` and a non-empty `containerName` to `PodmanEngine`. `DetectPlatform` reports the host platform so
  host-only development works without a container runtime.

**Independent Test**: `internal/sandbox/runtime/host_test.go` covers exit-code/`ExpectExitCode`, timeout →
`TimedOut`, `RequireCleanTree` dirty-file restore, bundle relocation, `working_dir` escape rejection, `Exec`
stdin/stdout/env merge, and `DispatchEngine` routing. A real temporary git repository is used for snapshot
restore (same pattern as `podman_test.go`).

### User Story 4 - Host-Mode Tool Compilation and Execution (Priority: P1)

The tool runtime compiles and runs `go_tool` binaries for Windows and executes both tool kinds natively under a
host sandbox:

- When `Compiler.TargetOS == "windows"`, the compiled binary name, `CompiledTool.ContainerPath`, and
  `StageToolsDir` output name carry the `.exe` suffix. Linux/darwin behavior is byte-identical to today.
- `ExecutorOptions` gains a documented `HostMode bool` and an optional host tools directory, appended after the
  existing fields so slice 040's rebase is mechanical.
- In host mode, `go_tool` resolves its binary from the host tools directory (with `.exe` on Windows), runs in
  the host workspace, and receives the sanitized host base environment plus static env/`env_refs`.
- In host mode, `external_tool` relocates `config/...`/`modules/...` program arguments to real host
  `BundleDir` paths and resolves `working_dir` under the host workspace. Secret redaction of `env_refs` /
  `api_key_ref` values is unchanged.
- Container-mode command construction, workdir resolution, environment (`nil` for `go_tool`), and error
  strings remain byte-identical.

**Independent Test**: `internal/tool/runtime/executor_test.go` compiles and runs a host `go_tool` for the
current `GOOS/GOARCH`, executes a host `external_tool` with a bundle-relocated script and a secret env ref
asserting redaction, and asserts Windows `.exe` naming through the compiler. Existing container tests stay green.

### User Story 5 - `-host` Local Plugin Installation (Priority: P2)

A developer installs native harness plugins for the current machine with one command:

- `plugins/sofa-harness-copilot/scripts/build-bundle.go` gains `-os` (default `linux`, accepts
  `linux|darwin|windows`); on `windows` it emits `sofa-harness-copilot.exe` and requests the matching
  `<os>/<arch>` `embeddedcli` platform from `cmd/bundler`; on `darwin` it emits `sofa-harness-copilot`.
- `scripts/install-local-plugins.go` gains `-host` (equivalent to `-os runtime.GOOS -arch runtime.GOARCH`) and
  `-os`; copilot installs to `<plugin-dir>/sofa-harness-copilot/<os>_<arch>/`.
- Under `-host`, antigravity installs a symlink-free host entrypoint (`sofa-harness-antigravity.cmd` on Windows,
  a `0755` `sofa-harness-antigravity` shell script on Unix pointing at the plugin `.venv` / `uv run`) that
  `installer.Prepare` accepts.
- Existing Linux container installation behavior (without `-host`/`-os`) is unchanged.

**Independent Test**: `examples/examples_test.go` runs `install-local-plugins.go -host -only copilot` for the
current host and asserts `installer.Prepare` accepts the installed layout; when the host toolchain genuinely
cannot build the plugin the test skips with the precise reason (never a silent pass).

### Edge Cases

- A `PreparedPlugin` for a remote install whose verified cache contains a stale bare-name entry and a new
  `.exe` entry must resolve the `.exe` first on Windows.
- A cache marker matching but a symlinked candidate must not count as a verified hit; the installer re-extracts
  rather than trusting a symlink.
- `SanitizeHostBaseEnv(nil)` returns an empty (non-nil) slice; malformed entries without `=` are preserved
  because they cannot be matched to a stripped key.
- `HostEngine.Exec` with a `nil` context uses `context.Background()`.
- `HostEngine.RunGatekeepers` with zero gatekeepers returns `(nil, nil)` without validating the sandbox.
- `DispatchEngine` with a nil `HostEngine`/`PodmanEngine` option constructs defaults rather than panicking.
- A `HostEngineOptions.BaseEnv` provider returning `nil` is equivalent to an empty base environment.
- Bundle relocation is a no-op when the bundle-relative path does not exist in the bundle or when the same
  relative path exists in the host workspace (workspace wins, matching `RelocateBundleCommandArgs`).
- Host-mode `go_tool` with an unset host tools directory fails deterministically instead of falling back to a
  container path.

## Requirements *(mandatory)*

- **FR-001**: `installer.Platform.Validate()` MUST accept `linux|darwin|windows` × `amd64|arm64` and MUST keep
  `Key()` as `<os>_<arch>`; rejection messages MUST name the allowed values.
- **FR-002**: `installer.PreparedPlugin` MUST expose `HostPath string` containing the absolute cleaned resolved
  entrypoint for local and remote/cache-hit installs.
- **FR-003**: Windows entrypoint probing MUST use the order `.exe`, `.cmd`, bare name; all candidates MUST be
  regular non-symlink files; non-Windows probing MUST use the bare name and `chmod 0755`; Windows MUST NOT chmod.
- **FR-004**: `PreparedPlugin.ContainerPath` MUST remain `"/.sofa/harness/" + filepath.Base(hit)` and remote
  cache-hit verification MUST honor the same candidate list.
- **FR-005**: `internal/harness/runtime` MUST expose `SanitizeHostBaseEnv` with the exact strip list, preserving
  order and keeping `PATH`/`SYSTEMROOT`/`USERPROFILE`/`HOME`.
- **FR-006**: `internal/harness/runtime` MUST expose
  `NewHostSubprocessOpener(binPath, workDir string, baseEnv []string, opts OpenerOptions) (*GRPCClientOpener, error)`
  using `cmd.Dir=workDir`, `cmd.Env=SanitizeHostBaseEnv(baseEnv)`, `SkipHostEnv: true`, `AutoMTLS: true`.
- **FR-007**: `HostEngine.DetectPlatform` MUST return `{runtime.GOOS, runtime.GOARCH}`.
- **FR-008**: `HostEngine.Exec` MUST ignore `containerName`, merge the caller env over the sanitized base env,
  forward stdin, and return `ExecResult` with non-zero exit codes and nil error for ordinary command failures.
- **FR-009**: `HostEngine.RunGatekeepers` MUST preserve Podman parity for timeout, `ExpectExitCode`,
  `RequireCleanTree` snapshot/restore, failure fields, and cancellation.
- **FR-010**: Host gatekeeper working directories MUST be resolved under `HostWorkspaceDir` with absolute,
  drive-prefix, and `..` escape rejection.
- **FR-011**: Host gatekeeper/bundle arguments under `config/...`/`modules/...` MUST relocate to
  `filepath.Join(BundleDir, rel)` when the bundle copy exists and the workspace copy does not, without changing
  the existing container `RelocateBundleCommandArgs` behavior.
- **FR-012**: `DispatchEngine` MUST implement `Engine` unchanged, route `RunGatekeepers` on
  `Sandbox.Runtime == sandboxspec.HostRuntime`, and route `Exec` by empty vs non-empty `containerName`.
- **FR-013**: `Compiler` MUST add `.exe` to the compiled binary name, `ContainerPath`, and `StageToolsDir`
  output when `TargetOS == "windows"`, leaving other targets unchanged.
- **FR-014**: `ExecutorOptions` MUST gain `HostMode bool` and a host tools directory field appended at the end;
  host `go_tool`/`external_tool` MUST use host binaries, host workdirs, host bundle relocation, sanitized base
  env, and preserve secret redaction.
- **FR-015**: `build-bundle.go` MUST accept `-os windows|darwin|linux`, emit the OS-correct entrypoint name, and
  bundle the matching `embeddedcli` platform.
- **FR-016**: `install-local-plugins.go` MUST accept `-host` and `-os`, install copilot under
  `<plugin-dir>/sofa-harness-copilot/<os>_<arch>/`, and create a symlink-free antigravity host entrypoint
  accepted by `installer.Prepare`.
- **FR-017**: Existing container/Podman behavior, exported symbol names, `Engine` signatures, and unrelated
  formatting MUST remain unchanged (additive, localized changes only).

### Key Entities

- **Platform**: `{OS, Arch}` validated target pair; `Key()` = `<os>_<arch>`.
- **PreparedPlugin**: `{Name, HostDir, ContainerPath, HostPath}`; `HostPath` is absolute/cleaned.
- **Host environment**: ordered `KEY=VALUE` list with sofa/git control tokens removed.
- **GatekeeperRunSpec**: existing struct carrying `Sandbox`, `HostWorkspaceDir`, `BundleDir`, `ImportsDir`,
  `ArtifactsDir`, `HostOS`.
- **HostEngine**: native `Engine` implementation with `GitAdapter`, base-env provider, and default timeout.
- **DispatchEngine**: `Engine` façade selecting `HostEngine` or `PodmanEngine`.
- **ExecutorOptions**: existing container fields plus appended `HostMode` and host tools path.
