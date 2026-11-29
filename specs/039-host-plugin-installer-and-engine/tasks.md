# Tasks: `039-host-plugin-installer-and-engine`

Legend: `[T]` test task (must fail first), `[I]` implementation task. Every `[I]` is preceded by the `[T]` that
covers it. Verification gate tasks are `[V]`.

## Phase 1 — Red: failing tests

### US1 — Cross-platform installer (blueprint §3.1)

- [x] T001 [T] Rewrite `TestPlatformKeyAndValidate` in `internal/harness/installer/installer_test.go`:
      `linux_amd64`, `linux_arm64`, `darwin_arm64`, `windows_amd64` accepted; `""`/`freebsd`/`386` rejected with
      messages naming the allowed values. Red reason: `windows`/`darwin` rejected today.
- [x] T002 [T] `TestPrepareLocalPluginWindowsEntrypoints`: `windows_amd64` local plugin with only
      `sofa-harness-copilot.exe`, and a second case with only `.cmd`; assert `HostPath`, `ContainerPath ==
      /.sofa/harness/sofa-harness-copilot.exe` / `.cmd`, no chmod requirement. Red: `.exe` not probed.
- [x] T003 [T] `TestPrepareLocalPluginWindowsEntrypoints/exe_preferred_over_cmd_and_bare_name`: both `.exe` and `.cmd` present → `.exe` wins. Red.
- [x] T004 [T] `TestPrepareLocalPluginWindowsRejectsNonRegularEntrypoints` (+ existing
      `TestLocalPluginRejectsSymlinkAndDirectoryEntrypoint`): symlinked `.exe` and a directory named
      `sofa-harness-copilot.exe` are rejected; the next base still resolves a regular file. Red/regression.
- [x] T005 [T] `TestPrepareRemotePluginWindowsEntrypoints/verified_cache_hit_resolves_exe_without_fetching`: lock file
      + `.verified.sha256` + cached `sofa-harness-copilot.exe` → resolves without any fetch; `HostPath` set;
      `ContainerPath` has `.exe`. Red.
- [x] T006 [T] `TestPrepareRemotePluginWindowsEntrypoints` cache sub-cases + `TestRemotePluginCacheVerificationHitMissAndCorruption`:
      extraction/verification resolves `.exe`/`.cmd` entries; a symlinked cached `.exe` is not trusted. Red.
- [x] T007 [T] `TestPrepareRemotePluginDarwinArm64AndLinuxRegression`: darwin_arm64 local+remote and
      linux_amd64 local+remote still resolve bare names with `0755`. Red only for darwin (windows-coupled).

### US2 — Sanitizer and host opener (blueprint §3.2)

- [x] T008 [T] New `internal/harness/runtime/client_test.go`:
      `TestSanitizeHostBaseEnvTable` covering `PATH`/`SYSTEMROOT`/`USERPROFILE`/`HOME` kept;
      `APP_API_TOKEN`/`SOFA_API_TOKEN`/`SOFA_HARNESS_PLUGIN`/`PLUGIN_X`/`GIT_DIR`/`GIT_WORK_TREE`/
      `GIT_INDEX_FILE`/`GIT_TERMINAL_PROMPT` stripped; case-insensitive keys; order preserved; `nil` → empty.
      Red: symbol missing.
- [x] T009 [T] `TestNewHostSubprocessOpenerHandshakeAndCapabilities`: build `./testdata/loopbackplugin`,
      open through `NewHostSubprocessOpener` with `workDir` = temp dir and a base env containing a stripped
      secret, assert `GetCapabilities` succeeds, `loopback://env` shows the stripped secret absent and `PATH`
      present, and the process cwd is the work dir. Red: symbol missing.

### US3 — `HostEngine` / `DispatchEngine` (blueprint §3.3)

- [x] T010 [T] New `internal/sandbox/runtime/host_test.go` `TestHostEngineExecStdinStdoutEnvMerge`: exit code,
      stdout, stdin echo, env overlay over sanitized base, stripped key absent. Red.
- [x] T011 [T] `TestHostEngineRunGatekeepersExitCodeAndExpectation`: success, mismatch → `GatekeeperFailure`
      with `ExitCode`/`ExpectedExitCode`, command clone, stdout/stderr captured. Red.
- [x] T012 [T] `TestHostEngineRunGatekeepersTimeoutSetsTimedOut`: short `Timeout` on a sleeping command →
      `TimedOut: true`, nil returned error. Red.
- [x] T013 [T] `TestHostEngineRunGatekeepersRequireCleanTreeRestoresDirtyFiles`: real temp git repo, command
      dirties a tracked file → restored, sorted `DirtyFiles`, no leftover backup. Red.
- [x] T014 [T] `TestHostEngineRunGatekeepersRelocatesBundleArgs`: copied arg exists under `BundleDir` but not
      under `HostWorkspaceDir` → command receives the host bundle path; args already present in the workspace are
      not rewritten. Red.
- [x] T015 [T] `TestHostEngineRunGatekeepersRejectsWorkingDirEscape`: `..`, absolute, drive prefix, backslash →
      error; no command runs. Red.
- [x] T016 [T] `TestResolveHostWorkingDir` table. Red.
- [x] T017 [T] `TestHostEngineDetectPlatform` returns host GOOS/GOARCH. Red.
- [x] T018 [T] `TestDispatchEngineRouting`: `DetectPlatform` → host; `Exec` with empty/whitespace
      `containerName` → host; non-empty → container; `RunGatekeepers` host runtime → host, container runtime →
      container; nil options defaulted. Red.
- [x] T019 [T] `TestSanitizeHostBaseEnvParityBetweenPackages`: `harnessruntime.SanitizeHostBaseEnv` equals
      `sandboxruntime.SanitizeHostBaseEnv` for the same input. Red.

### US4 — Compiler `.exe` and host-mode executor (blueprint §3.4)

- [x] T020 [T] `TestCompilerWindowsSuffixes`: `TargetOS=windows` → `ContainerPath ==
      /.sofa/tools/<id>.exe` and `StageToolsDir` writes `<id>.exe`; `linux`/`darwin` unchanged. Red.
- [x] T021 [T] `TestExecutorHostModeGoTool`: host `go_tool` compiled for current GOOS/GOARCH with
      `HostToolsDir`, `env_refs` secret resolved and redacted on failure; run succeeds and prints the env.
      Red: `HostMode` missing.
- [x] T022 [T] `TestExecutorHostModeExternalToolRelocatesBundleAndRedacts`: bundle script arg relocated to the
      host bundle dir; secret redacted in error output; container mode unchanged. Red.

### US5 — Scripts (blueprint §3.5)

- [x] T023 [T] `TestBuildBundleOSFlagOutputNaming` (`examples/examples_test.go`): `-os freebsd` rejected with the
      frozen message; `-os windows` emits `sofa-harness-copilot.exe` + `bin/copilot.exe` and no bare entrypoint;
      `-os linux` unchanged; plus a subtest pinning `build-bundle-os-flag.patch` to the frozen contract. The test
      **executes the delivered source from a temp module copy and never skips**; it uses the in-tree file
      automatically once the patch lands. Red evidence captured as `flag provided but not defined: -os` on the
      unpatched bundler.
- [x] T024 [T] `examples/examples_test.go` `TestInstallLocalPluginsHostCopilotAcceptedByInstaller`: run
      `-host -only copilot` with a stub `-copilot-src`, assert `installer.Prepare` accepts the result and
      `HostPath`/`ContainerPath` are correct for the host platform; precise `t.Skip` only if the host toolchain
      cannot build. Red: `-host` flag unknown.

## Phase 2 — Green: implementation

- [x] T025 [I] `internal/harness/installer/installer.go`: `Platform.Validate` widening; `HostPath`;
      shared candidate probing for local/cache-hit/extraction.
- [x] T026 [I] `internal/sandbox/runtime/host.go`: canonical `SanitizeHostBaseEnv`,
      `ResolveHostWorkingDir`, `RelocateBundleCommandArgsForHost`, `HostEngineOptions`, `HostEngine`.
- [x] T027 [I] `internal/sandbox/runtime/spec.go`: shared `relocateBundleArgs` core; container output unchanged.
- [x] T028 [I] `internal/sandbox/runtime/dispatch.go`: `DispatchEngineOptions`, `DispatchEngine`.
- [x] T029 [I] `internal/harness/runtime/client.go`: delegating `SanitizeHostBaseEnv`,
      `NewHostSubprocessOpener`.
- [x] T030 [I] `internal/tool/runtime/compiler.go`: `.exe` on `ContainerPath` and `StageToolsDir`.
- [x] T031 [I] `internal/tool/runtime/executor.go`: append `HostMode`/`HostToolsDir`; host go/external routing.
- [ ] T032 [I] **NOT APPLIED IN-TREE — ENVIRONMENT-BLOCKED (QC-001 open)**: the complete frozen `-os`
      implementation is delivered in `specs/039-host-plugin-installer-and-engine/patches/build-bundle.go.txt`
      (+ `.patch` + `README.md`) because `/workspace/plugins` is a `ro` mount outside the declared writable
      paths, and `plugins/sofa-harness-copilot/scripts/build-bundle.go` therefore remains Linux-only. Validated
      end-to-end on a patched scratch copy and by the executing `TestBuildBundleOSFlagOutputNaming` (4/4).
      Application requires `plugins/` to be writable: `cp …/build-bundle.go.txt
      plugins/sofa-harness-copilot/scripts/build-bundle.go` or `git apply -p1`.
- [x] T033 [I] `scripts/install-local-plugins.go`: `-host`/`-os`, `<os>_<arch>` layout, antigravity host
      entrypoint.
- [x] T034 [I] `examples/examples_test.go`: add the host install acceptance test.
- [x] T035 [I] `docs/hcl-contract.md`: minimal host-engine note.

## Phase 3 — Verification

- [x] T036 [V] `gofmt -l .` (touched files) → empty.
- [x] T037 [V] `go vet ./...`.
- [x] T038 [V] `go test ./... -count=1`.
- [x] T039 [V] Targeted `go test` for installer, harness runtime, sandbox runtime, tool runtime, examples.
- [x] T040 [V] `go vet -tags integration ./...`.
- [x] T041 [V] Write `/.sofa/artifacts/summary.md` and mirror to
      `specs/039-host-plugin-installer-and-engine/summary.md`.

## Phase 4 — QC remediation

- [x] T042 [T] `TestProbePluginEntrypointPropagatesChmodFailure` / `...WindowsNeverChmods`
      (`installer_hardening_internal_test.go`). Red: `cannot use func(string, os.FileMode) error ... as bool`.
- [x] T043 [I] `probePluginEntrypoint` takes an injectable `chmod` hook; failures return
      `set entrypoint %q mode 0755: %w` (QC-003).
- [x] T044 [T] `TestIsVerifiedCacheHitRejectsSymlinkedPathComponents` (5 sub-cases). Red: `Should be false` for
      the symlinked cache directory and symlinked ancestor cases.
- [x] T045 [I] `ensureNoSymlinkPathComponents` validates every component from the cache root through the
      entrypoint; `isVerifiedCacheHit` rejects symlinked cache dir/ancestor/entrypoint (QC-004).
- [x] T046 [T] `TestInstallLocalPluginsTargetPrecedence` + `...RejectsInvalidValues`. Red:
      `flag provided but not defined: -print-target`.
- [x] T047 [I] `resolveTargetPlatform`: `-host` supplies host defaults, explicit `-os`/`-arch` always win;
      added the `-print-target` seam (QC-002).
- [x] T048 [T] `TestBuildBundleOSFlagOutputNaming` added (see T023).
- [ ] T049 [I] Frozen `build-bundle.go` `-os` implementation delivered under `patches/` but **NOT applied**
      (QC-001 open: `plugins/` is read-only and outside the declared writable paths). Requires a decision —
      writable mount, waiver, or deferral.
