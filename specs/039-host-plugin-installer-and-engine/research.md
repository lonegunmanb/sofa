# Research: `039-host-plugin-installer-and-engine`

All facts below were verified by reading the current repository at the slice base commit before any
production code was written.

## Verified repository facts

### Installer (`internal/harness/installer/installer.go`)

- `Platform{OS, Arch string}` with `Key() string { return p.OS + "_" + p.Arch }`.
- `Validate()` currently rejects every OS except `linux` and every arch except `amd64|arm64`; error strings are
  `harness target platform OS %q must be "linux"` and `harness target platform arch %q must be "amd64" or "arm64"`.
- `TestPlatformKeyAndValidate` currently asserts `windows/amd64` and `darwin/arm64` are errors. This test MUST
  be updated to the new frozen value set; its linux/arm64/386/empty cases stay.
- `PreparedPlugin{Name, HostDir, ContainerPath string}`; both local and remote paths set
  `ContainerPath: "/.sofa/harness/" + exeName`, where `exeName = "sofa-harness-" + cfg.Name`. There is no
  `HostPath`.
- `prepareLocalPlugin` tries two directory shapes per base: `<base>/<exeName>/<platformKey>/<exeName>` then
  `<base>/<exeName>/<exeName>`. It `Lstat`s, rejects symlinks/non-regular files with
  `must be a regular file (not a directory or symlink)`, then `os.Chmod(candidate, 0o755)`.
- `prepareRemotePlugin` requires `lockedEntry.Assets[platformKey]`, uses
  `cacheDir = <absCacheRoot>/<hostSegment>/<owner>/<repo>/<version>/<platformKey>`, and checks
  `isVerifiedCacheHit(cacheDir, exeName, asset.SHA256)`.
- `isVerifiedCacheHit` reads `.verified.sha256`, compares the trimmed stored SHA, and `Lstat`s
  `<cacheDir>/<exeName>` requiring a regular non-symlink file.
- Remote miss path extracts the zip with `extractPluginZipToDir` (safe `os.OpenRoot` extraction) and then
  requires `filepath.Join(stagingDir, exeName)` to be a regular file before writing the marker and atomically
  renaming staging to the cache dir. `.verified.sha256` is the cache marker.
- `installer_test.go` (package `installer_test`) already provides `buildTestZip`, `zipEntrySpec`,
  `fakeReleaseFetcher`, and `countingFetcher` helpers that new tables reuse.

**Design consequence**: one shared probe helper must serve local resolution, cache-hit verification, and fresh
extraction, otherwise the `.exe`/`.cmd` rule can drift between the three paths.

### Harness runtime (`internal/harness/runtime/client.go`)

- `OpenerOptions{Logger hclog.Logger; StartTimeout time.Duration; RuntimeBin string}`.
- `baseClientConfig` sets the harness handshake, `SkipHostEnv: true`, `AutoMTLS: true`, a null logger default,
  and a one-minute `StartTimeout`.
- `NewLocalSubprocessOpenerWithOptions` builds `cfg.Cmd = exec.Command(binPath, args...)` and delegates to
  `NewOpenerFromClientConfig`, which starts the plugin, waits for the ping (capped at 10s, 50ms polls), dispenses
  the harness plugin, and asserts `harnessv1.AgentHarnessClient`.
- `bridge_test.go` builds `./testdata/loopbackplugin` with `go build -o <tmp>/sofa-harness-loopback[.exe]` and
  already asserts `GetCapabilities` over a real gRPC connection. The loopback server exposes the plugin process
  environment through `loopback://env`.
- Import graph (verified with `go list -deps`): `internal/harness/runtime` depends on
  `internal/sandbox/runtime`; `internal/sandbox/runtime` depends on `internal/harness/installer` (not
  `internal/harness/runtime`). A direct `sandbox/runtime -> harness/runtime` import would therefore cycle.

**Design consequence**: the canonical strip-list implementation lives in `internal/sandbox/runtime/host.go`;
`internal/harness/runtime.SanitizeHostBaseEnv` is a thin delegate. This is the only way to satisfy both
"`SanitizeHostBaseEnv` is public in `internal/harness/runtime`" and "`HostEngine.Exec`/`RunGatekeepers` apply the
same sanitizer" without duplication.

### Sandbox runtime (`internal/sandbox/runtime`)

- `spec.go` aliases `Platform = installer.Platform`; defines `ExecResult`, `GatekeeperRunSpec`, and
  `GatekeeperFailure`, and the `Engine` interface:
  `DetectPlatform(ctx)`, `Exec(ctx, containerName, workDir, command, env, stdin)`,
  `RunGatekeepers(ctx, spec, gatekeepers)`. These MUST NOT change.
- `PodmanEngine.RunGatekeepers` semantics (verified branch by branch):
  1. nil ctx → `context.Background()`;
  2. zero gatekeepers → `(nil, nil)` before validating;
  3. `spec.Sandbox.Validate()`, non-empty `HostWorkspaceDir`;
  4. per gatekeeper: non-empty command; `time.ParseDuration(gk.Timeout)` and `timeout > 0`;
  5. `cmd := RelocateBundleCommandArgs(gk.Command, spec.BundleDir, spec.HostWorkspaceDir)`;
  6. if `RequireCleanTree`, `captureWorkspaceSnapshot(ctx, ga, spec.HostWorkspaceDir)` before execution;
  7. `gkCtx, cancel := context.WithTimeout(ctx, timeout)`; run; compute
     `timedOut := errors.Is(gkCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil`; cancel;
  8. on `ctx.Err()`, reconcile/restore, cleanup, return `ctx.Err()`;
  9. on a non-`exec.ExitError` spawn failure with exit code `< 0`, restore and return the wrapped error;
  10. with a snapshot, `dirtyFiles, snapErr = snap.reconcileAndRestore(ctx, ga)`, `snap.cleanup()`;
  11. return `GatekeeperFailure{Name, Command: slices.Clone(cmd), ExitCode, ExpectedExitCode, TimedOut,
      DirtyFiles, Stdout, Stderr}` when timed out, exit mismatch, or dirty files;
  12. otherwise `(nil, nil)`.
- `RelocateBundleCommandArgs(args, bundleDir, hostWorkspaceDir)` clones args; for each arg that
  `cleanBundleCommandArg` accepts (no backslash, not absolute, no drive prefix, no `..`, cleaned starts with
  `config/` or `modules/`), it checks `<bundleDir>/<rel>` exists and `<hostWorkspaceDir>/<rel>` does not, then
  substitutes `"/.sofa/bundle/" + rel`. Container semantics MUST stay identical.
- `captureWorkspaceSnapshot`, `(*workspaceSnapshot).reconcileAndRestore`, and `cleanup` are unexported helpers
  in the same package and are reusable directly from `host.go` — no copy is permitted.
- `ResolveContainerWorkDir` rejects backslashes, absolute paths outside `/workspace`, drive prefixes, and `..`
  escapes; the host resolver mirrors those rules against `HostWorkspaceDir`.
- `podman_test.go` provides `newFakeGitDir`, `runGitCmd`, `scriptedCmdRunner`, and `assertFlagPair`; the
  snapshot/restore test uses a real temp git repository and mutates files inside the runner handler.
- `podman_integration_test.go` is the `//go:build integration` precedent; it must keep compiling.

**Design consequence**: `HostEngine.RunGatekeepers` is a direct semantic port with the container lifecycle
replaced by `exec.CommandContext`; the snapshot/restore helpers are called, not reimplemented. A host variant of
the relocation helper is required because the existing helper hardcodes `/.sofa/bundle/`.

### Tool runtime (`internal/tool/runtime`)

- `Compiler.Compile` already names the cache binary `tool.exe` for Windows but sets
  `containerPath := containerToolsDir + "/" + spec.ID` without a suffix.
- `StageToolsDir` installs to `filepath.Join(destToolsDir, ct.ToolID)` via `os.Link` or `atomicInstallFile`
  with mode `0755`; there is no `.exe` handling.
- `ExecutorOptions{WorkspaceDir, ImportsDir, BundleDir string; Exec ContainerExecFunc; LookupEnv;
  Functions}`. `NewExecutor` defaults `LookupEnv` to `os.LookupEnv` and `Functions` to
  `config.Functions(opts.WorkspaceDir)`.
- `Invoke` container `go` branch: command `[]string{containerToolsDir + "/" + binding.Spec.ID}`, workdir
  `sandboxruntime.DefaultContainerWorkingDir` (`/workspace`), env `nil`.
- `Invoke` container `external` branch: `materializeExternalToolEnv(binding.Env, binding.EnvRefs,
  e.lookupEnv)`, `sandboxruntime.ResolveContainerWorkDir(binding.Spec.WorkingDir)`, and
  `sandboxruntime.RelocateBundleCommandArgs(binding.Spec.Program, e.bundleDir, e.workspaceDir)`. Every error is
  wrapped in `redactSecrets`, which replaces each `env_refs` value with `[REDACTED]`.
- `executor_test.go` provides `buildTestGoToolSpec` and `runNativeCompiledBinary`; compiler tests exercise
  cache-hit/concurrency/staging.

**Design consequence**: the `.exe` suffix must be added in three places (compiled name already done,
`ContainerPath`, `StageToolsDir`). Host executor fields are appended at the end of `ExecutorOptions` and all
container branches are left byte-identical.

### Scripts

- `scripts/install-local-plugins.go` is `//go:build ignore`, flags `-plugin-dir`, `-arch`, `-runtime-bin`,
  `-copilot-linux-bin`, `-copilot-src`, `-cache-dir`, `-skip-antigravity-sdk`, `-only`. It resolves the target
  arch via podman then `runtime.GOARCH`, runs `build-bundle.go` with `-out <stage> -arch <arch>`, and installs
  to `<plugin-dir>/sofa-harness-copilot/linux_<arch>`. Antigravity always invokes the Linux-only
  `build_linux_bundle.py`.
- `plugins/sofa-harness-copilot/scripts/build-bundle.go` flags `-out`, `-arch`, `-cache-dir`, `-cli-version`,
  `-copilotbin`, `-copilotsrc`. `buildLinuxBinary` hardcodes `GOOS=linux`; output is always
  `<bundle>/sofa-harness-copilot`; the bundler is invoked with `--platform linux/<arch>`.
- `examples/examples_test.go` runs the installer script with a stub `-copilot-src` (offline, deterministic) and
  asserts `installer.Prepare` acceptance and layout.

**Design consequence**: `-os` must be threaded from the installer script into `build-bundle`; Windows output
requires `.exe`; `GOOS` must be parameterized; the bundler platform must be `<os>/<arch>`.

### Host sandbox contract (038, merged)

- `sandboxspec.HostRuntime = "host"`, `HostArtifactsRoot = ".sofa/artifacts"`,
  `HostImportsRoot = ".sofa/imports"`, `workerspec.SandboxRuntimeIsHost(cty.Value) bool`.
- Host sandboxes omit `image`/`mount`/`resources`, use `network = "host"`, and are `--dev` only. Slice 039 does
  not change those rules; it only provides the execution primitives slice 040 will wire.

## Design decisions

1. **Shared entrypoint probe.** `pluginEntrypointCandidates(exeName, targetOS)` returns
   `[exe, exe.cmd, exe.exe]` ordered `.exe`, `.cmd`, bare on Windows and `[exe]` elsewhere.
   `probePluginEntrypoint` performs the `Lstat`, regular-file/symlink check, and non-Windows chmod. Local
   resolution iterates base/platform dirs; cache-hit and fresh extraction call it once per directory.
2. **Canonical sanitizer in `sandbox/runtime`.** Avoids the verified import cycle. The harness-runtime exported
   function delegates, preserving the blueprint's public API and the single strip list.
3. **`NewHostSubprocessOpener`** uses `baseClientConfig` unchanged (`SkipHostEnv`/`AutoMTLS` already true) and
   `NewOpenerFromClientConfig` for the existing ping/handshake. `nil` baseEnv falls back to `os.Environ()`.
4. **`HostEngine.DetectPlatform` policy.** Returns the host `GOOS/GOARCH` directly. `DispatchEngine.DetectPlatform`
   delegates to `HostEngine` so a host-only run never invokes a container runtime. Container target detection
   remains available from `PodmanEngine.DetectPlatform`; the `Engine` interface is unchanged.
5. **`DispatchEngine.Exec` routing rule.** `Exec` has no sandbox runtime argument, so the only per-call signal is
   `containerName`: empty/whitespace routes to `HostEngine` (which ignores it); non-empty routes to
   `PodmanEngine` (which requires it). This keeps one engine usable for both sandbox kinds in the same daemon.
6. **`HostEngine` base env and timeout.** `BaseEnv func() []string` defaults to `os.Environ`; each execution
   calls `SanitizeHostBaseEnv`. `DefaultTimeout` bounds `Exec` only when the caller context has no deadline;
   gatekeepers keep their explicit per-gatekeeper timeout for Podman parity.
7. **Host bundle relocation.** Extract the existing clean/exists/workspace-precedence logic into a shared
   `relocateBundleArgs` with a rewrite callback. `RelocateBundleCommandArgs` keeps its container rewrite;
   `RelocateBundleCommandArgsForHost` uses `filepath.Join(bundleDir, filepath.FromSlash(rel))`.
8. **Host working dir.** `ResolveHostWorkingDir` mirrors `ResolveContainerWorkDir` rejections and anchors under
   `HostWorkspaceDir`. Used by both gatekeepers and host `external_tool`.
9. **Executor host env.** Host mode builds `env = SanitizeHostBaseEnv(os.Environ()) as map + static env +
   env_refs`; `HostEngine.Exec` merges the provided map over its own sanitized base, which yields identical
   values and remains deterministic. `materializeExternalToolEnv` and `redactSecrets` are reused unchanged.
10. **Scripts.** `-os` is validated to `linux|darwin|windows`; output name is
    `sofa-harness-copilot[.exe]`; `GOOS` and the bundler platform use `-os`. `-host` is sugar for
    `-os runtime.GOOS -arch runtime.GOARCH`. Antigravity host mode generates an entrypoint rather than invoking
    the Linux-only bundler; Linux container mode is unchanged.

## TDD evidence policy

Every test task in `tasks.md` is run before its implementation task. Expected red reasons are either compile
errors for missing symbols (`HostPath`, `SanitizeHostBaseEnv`, `NewHostSubprocessOpener`, `HostEngine`,
`DispatchEngine`, `HostMode`, `-host`) or assertion failures (windows entrypoint not found, `/.sofa/...`
container paths where host paths are expected, cache hit rejected, dirty file not restored). The summary
records the actual observed red/green outcomes; no unrun test is claimed.
