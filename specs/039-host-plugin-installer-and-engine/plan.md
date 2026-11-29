# Implementation Plan: Cross-Platform Harness Plugin Installer, Host Subprocess Opener, and `HostEngine` (`039-host-plugin-installer-and-engine`)

**Branch**: `039-host-plugin-installer-and-engine`

**Spec**: `specs/039-host-plugin-installer-and-engine/spec.md`

**Blueprint**: `docs/stage4/039-host-plugin-installer-and-engine.md` (binding: file list, frozen semantics,
test list). Slice 038 is merged; slice 040 is explicitly out of scope.

## Constitution Check

| Gate | Status | Evidence |
| --- | --- | --- |
| Spec-First (no production code before spec/plan/tasks) | PASS | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `tasks.md` authored before any Go edit. |
| TDD: failing test before every implementation task | PASS (planned) | `tasks.md` Phase 1 lists every failing test task; each is run and its failure recorded before Phase 2. |
| Tier 1 pure unit tests (`go test ./...`) | PASS | Installer/compiler/executor logic is pure or uses local temp dirs; host gatekeeper tests use a local temp git repo and local shell commands, matching the existing `podman_test.go` snapshot pattern. No containers/network. |
| Tier 2 real-dependency tests (`//go:build integration`) | N/A scope | No new container/network boundary; existing integration files must still compile (`go vet -tags integration ./...`). |
| `golden` capabilities never re-implemented | PASS | No HCL/DAG/decoding changes. No `golden` API is replaced. |
| Existing repo helpers reused, not duplicated | PASS | Workspace snapshot/restore (`captureWorkspaceSnapshot`, `reconcileAndRestore`, `cleanup`), command runner, git adapter, `baseClientConfig`, and bundle-arg cleaning are reused; a shared relocation core is added for the host variant. |
| Runtime enforcement over prompt trust | PASS | Environment stripping, path-escape rejection, gatekeeper exit/timeout/dirty-tree checks, and Windows entrypoint validation are runtime code. |
| Anti-monolith / additive localized changes | PASS | One story per blueprint item; new files `client_test.go`, `host.go`, `dispatch.go`, `host_test.go`; new fields appended at struct ends; no `Engine` signature changes. |
| `lower_snake_case` HCL names | PASS | No HCL schema change. |
| No git mutation by agent | PASS | The host owns checkpoints; this plan forbids `git add/commit/push/checkout/reset/clean`. |

## Technical Context

- Go module `github.com/lonegunmanb/sofa`; Go 1.27 toolchain in the verification environment.
- Dependencies reused with no new modules: `hashicorp/go-plugin` (`pkg/harnessplugin`), `internal/git`
  CLI adapter, `internal/sandbox/spec` host constants, `internal/worker/spec` gatekeeper config.
- Import direction constraint: `internal/harness/runtime` already depends on `internal/sandbox/runtime`
  (session bridge), and `internal/sandbox/runtime` depends on `internal/harness/installer`. Therefore
  `internal/sandbox/runtime` MUST NOT import `internal/harness/runtime`. The canonical host-environment
  sanitizer lives in `internal/sandbox/runtime/host.go`; `internal/harness/runtime.SanitizeHostBaseEnv` is a
  thin exported delegate to it so there is exactly one strip-list implementation and no cycle.
- Host `exec.Command` usage stays inside `internal/sandbox/runtime`/`internal/tool/runtime` adapters; pure
  domain packages remain unaffected.

## Design Decisions

1. **Installer candidate probing.** A single `probePluginEntrypoint(dir, exeName, targetOS string, chmod bool)`
   helper owns the candidate list. Local resolution walks the existing base/platform-directory precedence and
   calls the probe per directory; remote cache hits and fresh extraction call the same helper. The helper
   returns the absolute cleaned hit; `ContainerPath` is computed from `filepath.Base(hit)`.
   `isVerifiedCacheHit` becomes a `(hostPath string, ok bool)` check that reuses the probe, so a symlinked
   candidate invalidates the hit.
2. **`Platform.Validate` widening.** Only the accepted value set and the error text change; `Key()` is
   untouched. The pre-existing `TestPlatformKeyAndValidate` expectation that `windows`/`darwin` are errors is
   updated to the new frozen contract (not deleted or weakened).
3. **Host environment sanitizer placement.** Canonical `SanitizeHostBaseEnv` in
   `internal/sandbox/runtime/host.go`; `internal/harness/runtime.SanitizeHostBaseEnv` delegates. This keeps the
   blueprint's harness-runtime API while letting `HostEngine.Exec`/`RunGatekeepers` apply the exact same
   filter without an import cycle or a duplicated strip list.
4. **`NewHostSubprocessOpener`.** Reuses `baseClientConfig` (already `SkipHostEnv: true`, `AutoMTLS: true`) and
   `NewOpenerFromClientConfig` (start + ping + dispense). `binPath` is validated; `cmd.Dir` is set only when
   `workDir` is non-empty; `cmd.Env` is `SanitizeHostBaseEnv(baseEnv)`, with `nil` baseEnv falling back to
   `os.Environ()` before sanitizing.
5. **`HostEngine`.** Options carry `GitAdapter`, `BaseEnv func() []string`, and `DefaultTimeout time.Duration`.
   `BaseEnv` defaults to `os.Environ`; every `Exec`/`RunGatekeepers` call passes it through
   `SanitizeHostBaseEnv`. `Exec` applies `DefaultTimeout` only when the caller's context has no deadline.
   `RunGatekeepers` is a line-for-line semantic port of `PodmanEngine.RunGatekeepers`, with container
   start/remove replaced by a direct `exec.CommandContext` run.
6. **Working-directory safety.** New exported `ResolveHostWorkingDir(hostWorkspaceDir, relOrAbs string)` rejects
   empty workspace roots, `\` separators, absolute paths, drive prefixes, and `..` escapes, then returns
   `filepath.Join(hostWorkspaceDir, filepath.FromSlash(cleaned))`. Both `RunGatekeepers` and host-mode
   `external_tool` use it.
7. **Bundle relocation.** `relocateBundleArgs(args, bundleDir, hostWorkspaceDir, rewrite)` is the shared core;
   `RelocateBundleCommandArgs` keeps its container `/.sofa/bundle/<rel>` rewrite byte-identically, and the new
   `RelocateBundleCommandArgsForHost` rewrites to `filepath.Join(bundleDir, filepath.FromSlash(rel))`.
8. **`DispatchEngine`.** Implements `Engine` unchanged. `DetectPlatform` returns the host platform (documented:
   host-only development must not require a container runtime; container-target detection remains
   `PodmanEngine.DetectPlatform`). `Exec` routes empty/whitespace `containerName` to `HostEngine`, otherwise to
   `PodmanEngine`. `RunGatekeepers` routes on the exact `spec.Sandbox.Runtime == sandboxspec.HostRuntime`
   comparison. Nil sub-engines are defaulted in the constructor.
9. **Compiler `.exe`.** `CompiledTool.ContainerPath` and `StageToolsDir` destination names gain `.exe` when
   `TargetOS == "windows"`. The compiled cache binary already used `tool.exe`; only the exposed/staged names
   change (nullable/non-Windows behavior untouched).
10. **Executor host mode.** `HostMode bool` and `HostToolsDir string` are appended to `ExecutorOptions`.
    Host `go_tool` uses `<HostToolsDir>/<toolID>[.exe]`, host workspace dir, and sanitized host base env plus
    static env/`env_refs`. Host `external_tool` uses `ResolveHostWorkingDir` and
    `RelocateBundleCommandArgsForHost`, with the existing `materializeExternalToolEnv`/`redactSecrets`
    unchanged. Container branches are guarded by `if e.hostMode` so their commands/env/errors stay identical.
11. **Scripts.** `build-bundle.go` gains `-os`, an OS-aware output name helper, and `buildBinary` parameterized
    by `GOOS`; the bundler is invoked with `<os>/<arch>`. `install-local-plugins.go` gains `-host`/`-os`,
    computes `(os, arch)` once, passes `-os` to `build-bundle`, installs copilot under `<os>_<arch>`, and for
    antigravity under `-host`/non-Linux emits a generated symlink-free entrypoint (`.cmd` on Windows, `0755`
    shell script on Unix) instead of invoking the Linux-only Python bundler.
12. **Examples test.** A new `TestInstallLocalPluginsHostCopilotAcceptedByInstaller` runs
    `-host -only copilot` with a deterministic stub `-copilot-src` (so no network/bundler platform download is
    needed), asserts `installer.Prepare` resolves `HostPath`/`ContainerPath`, and skips with a precise reason
    only when the host Go toolchain cannot build the plugin.

## Files

| File | Change |
| --- | --- |
| `internal/harness/installer/installer.go` | Widened `Platform.Validate`; `HostPath`; shared candidate probing for local, remote extraction, and verified cache hits; `ContainerPath` from `filepath.Base`. |
| `internal/harness/installer/installer_test.go` | Update `TestPlatformKeyAndValidate`; add windows/darwin/linux local+remote, `.exe`/`.cmd`, cache hit, symlink/dir rejection, `HostPath`/`ContainerPath` tests. |
| `internal/harness/runtime/client.go` | Add delegating `SanitizeHostBaseEnv` and `NewHostSubprocessOpener`. |
| `internal/harness/runtime/client_test.go` (new) | Sanitizer table and real loopback gRPC plugin handshake through the host opener. |
| `internal/sandbox/runtime/host.go` (new) | Canonical `SanitizeHostBaseEnv`, `HostEngineOptions`, `HostEngine`, `ResolveHostWorkingDir`, host env merge, `RelocateBundleCommandArgsForHost`. |
| `internal/sandbox/runtime/dispatch.go` (new) | `DispatchEngineOptions`, `DispatchEngine`, routing and host-platform policy. |
| `internal/sandbox/runtime/host_test.go` (new) | Gatekeeper exit/timeout/clean-tree/relocation/escape, `Exec`, dispatch routing, sanitizer parity. |
| `internal/sandbox/runtime/spec.go` | Only if needed: shared bundle-relocation core (additive, container semantics unchanged). |
| `internal/tool/runtime/compiler.go` | `.exe` on `ContainerPath` and `StageToolsDir` destination when `TargetOS == "windows"`. |
| `internal/tool/runtime/executor.go` | Append `HostMode`/`HostToolsDir`; host go/external routing, env, workdir, relocation; redaction unchanged. |
| `internal/tool/runtime/executor_test.go` | Host go_tool compile+run, host external_tool relocation+redaction, Windows compiler naming. |
| `plugins/sofa-harness-copilot/scripts/build-bundle.go` | `-os` flag, OS-aware output name/`GOOS`/bundler platform. |
| `scripts/install-local-plugins.go` | `-host`/`-os`, `<os>_<arch>` layout, antigravity host entrypoint, OS-aware copilot staged binary. |
| `examples/examples_test.go` | `-host -only copilot` install accepted by `installer.Prepare`, precise skip fallback. |
| `docs/hcl-contract.md` | Minimal note that host runtime launches native plugins/tools via `HostEngine` and host-relative bundle args. |

## Risks & Mitigations

- **Import cycle**: canonical sanitizer is placed in `sandbox/runtime` with a harness-runtime delegate; verified
  against `go list -deps`.
- **Cross-platform tests on Linux**: Windows `.exe`/`.cmd` resolution is exercised by passing
  `Platform{OS: "windows"}` into the installer/compiler, not by changing `runtime.GOOS`. OS-dependent host
  execution tests use the current GOOS/GOARCH.
- **Podman parity drift**: `HostEngine.RunGatekeepers` is ported branch-for-branch and covered by the same
  failure field assertions as `podman_test.go`.
- **Container behavior regression**: every executor container branch is left untouched and guarded by
  `!e.hostMode`; full `go test ./...` plus existing executor tests are the gate.
- **Windows `embeddedcli` cross-build**: when the current host is Linux, the examples host test uses
  `-copilot-src` with a stub and only asserts installer acceptance; real Windows bundling is the script's
  documented behavior, verified by unit-level `-os` output-name assertions where possible.
- **Pre-existing flake**: `TestCompilerCompileCacheHitConcurrencyAndStaging` can report `text file busy` under
  the full parallel suite (noted in 038); re-run in isolation if it appears and report accurately.

## Complexity Tracking

No constitution violations. No frozen-contract deviations. No new dependencies. No `Engine` signature
changes. Slice 040 behavior (WorkerRunner host session lifecycle, QC shallow clone, CLI engine dispatch wiring)
is deliberately not implemented.
