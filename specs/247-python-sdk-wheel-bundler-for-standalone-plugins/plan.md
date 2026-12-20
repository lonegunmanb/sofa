# Slice 247 — Plan

## Changes

### Python bundlers

- `plugins/sofa-harness-claude/scripts/build_linux_bundle.py`
  - `NIB_SDK_DISTRIBUTION`, `NIB_SDK_VERSION`, `nib_sdk_requirement(wheel)`.
  - `copy_package_tree` for symlink-free/bytecode-free direct package install; used for the
    plugin package and `--skip-sdk` bundling.
  - `install_site_packages(..., nib_sdk_wheel=None)` always installs `nib-harness-sdk`.
  - CLI flag `--nib-sdk-wheel`.
- `plugins/sofa-harness-agy/scripts/build_linux_bundle.py`
  - `_nib_sdk_requirement`, `build_bundle(..., nib_sdk_wheel=None)` appends the requirement to
    `deps`, CLI flag `--nib-sdk-wheel`.

### Go installer helpers and tests

- `scripts/install-local-plugins.go`: wheel flag, manifest cache + clean staged build
  helpers, selection gate, claude/agy forwarding; `run()` delegates setup/wheel orchestration
  to stay within `funlen <= 80` / `gocognit <= 30`; agy host-mode uses the launcher only when
  `hostMode && targetOS != linux`, installing the SDK wheel and its declared runtime
  dependencies into `<bundle>/site-packages` (`uv pip install --target` with `pip --target`
  fallback and offline wheelhouse env translation), copying the wheel to `wheels/`, and
  wiring launchers to prioritize that bundle-local environment. Python bundlers run via
  `uv run --no-project python`.
- Concurrent wheel builds use a per-process `MkdirTemp` staging root outside the shared cache;
  `publishNibSDKWheel` stages in a `.publish-*` dir under the manifest parent and renames
  atomically (reusing a concurrent same-manifest winner). Manifest cache directories are
  immutable/independent and **never pruned** cross-manifest, so another installer's publish
  cannot delete a freshly looked-up wheel before copy; `prepareNibSDKWheel` still hands each
  installer a private temp copy of a cached wheel.
- Native agy host staging resolves one interpreter via `resolveHostAgyPython` (checkout
  `.venv` executable, else `uv python find` in the plugin project directory including
  uv-managed/project-pinned Python, else PATH), uses it for `uv pip install --target`/pip
  dependency staging, and renders it into POSIX/Windows launchers (`--python <resolved>` for
  `uv run --project`, quoted direct fallback) so staging and launch ABIs match.
- `runHostWheelInstall` preserves the installer invocation cwd (no `cmd.Dir` override) so
  relative offline find-links paths (e.g. `PIP_FIND_LINKS=./wheelhouse`) resolve from the
  caller checkout; `hostWheelInstallEnv` translates `PIP_FIND_LINKS`/`PIP_NO_INDEX`/
  `PIP_INDEX_URL` to `UV_*` (and vice versa) in the child environment rather than argv, and
  errors report only `"<label> failed: %w"` (safe label + exit status, no URL/credentials).
- `scripts/plugininstall/install.go`: intentionally unchanged from baseline (blueprint file
  boundary); installer-local arg builders append `--nib-sdk-wheel` to baseline
  `plugininstall.ClaudeBundleArgs` and agy arguments.
- `scripts/plugininstall/python_wheel_test.go`: real-installer overlay tests for host staging,
  manifest cache invalidation/clean staging, concurrent shared-cache installs (same manifest
  and distinct-manifest independence), native-host SDK dependency staging with a conflicting
  checkout `.venv`, uv-pinned/uv-managed-only interpreter selection shared by staging and
  launcher, relative offline wheelhouse resolution from invocation cwd, credential-safe
  index failure errors, and offline `--no-project` skip installs.

## Old-Path Parity Table

| Existing surface | Caller / file | Preserved behavior | New behavior |
|---|---|---|---|
| `-only`, `-host`, `-skip-agy-sdk`, `-skip-claude-sdk` | `scripts/install-local-plugins.go` `run` (line 92) | Same flag names/defaults/validation | Wheel is additionally prepared when claude/agy selected |
| `ClaudeBundleArgs` callers | `scripts/install-local-plugins.go:claudeBundleArgs` (line 1054) | Same `--os/--arch/--out/--skip-sdk` args | Optional `--nib-sdk-wheel` appended |
| agy host entrypoint | `installHostAgyEntrypoint` (line 700) | Used for non-Linux host targets as before | Resolves one interpreter (`resolveHostAgyPython` line 858: checkout `.venv` -> `uv python find` in project -> PATH), installs nib SDK wheel + runtime deps into `<bundle>/site-packages` (`stageNibSDKWheel` line 741 / `installNibSDKHostEnvironment` line 756) with cwd-preserving env-only index config (`hostWheelInstallEnv` line 801 / `runHostWheelInstall` line 777), copies wheel to `wheels/`, and renders matching interpreter into launcher (`hostAgyLauncher` line 935); launcher prepends site-packages to `PYTHONPATH` |
| agy host Linux | `buildAndInstallAgy` (line 661) | Host mode accepted | Linux `-host` builds the self-contained bundle with nib SDK |
| agy non-host Linux bundle | `buildAndInstallAgy` (line 661) | `scripts/build_linux_bundle.py --out --arch [--skip-sdk]` | Local `agyBundleArgs` (line 1111) + `--nib-sdk-wheel`; invoked with `runPythonBundler` (`uv run --no-project python`, line 1122) |
| claude skip-sdk bundle | `build_linux_bundle.py --skip-sdk` | Skips claude-agent-sdk and bundles plugin package | Also always bundles `nib-harness-sdk`; invoked with `runPythonBundler` (`uv run --no-project python`, line 1122) |
| Wheel cache | `prepareNibSDKWheel` (line 158) / `ensureNibSDKWheel` (line 180) / `buildAndCacheNibSDKWheel` (line 315) | Reuses unchanged wheel | Manifest-keyed by current SDK source paths/content; clean staged source build in OS temp; atomic publish (line 348) into immutable independent manifest dir (no cross-manifest pruning); private temp wheel copy per installer (line 158) |
| Bundler no-flag behavior | both bundle scripts | Installs versioned `nib-harness-sdk==0.1.0` | Unchanged fallback when `--nib-sdk-wheel` absent |

## Verification Gates

- `go test ./scripts/plugininstall/... -count=1`
- `go vet ./scripts/plugininstall/...`
- `golangci-lint run -c .golangci.yml --default=none -E funlen -E gocognit scripts/install-local-plugins.go`
- `python3 -m py_compile` on both bundler scripts
- End-to-end `go run ./scripts/install-local-plugins.go -host -only claude,agy ...` acceptance
  importing `nib_harness_sdk` from both bundles and confirming cached wheel reuse
- `go run ./scripts/check-go-quality.go`
