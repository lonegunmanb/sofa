# Slice 247 — Python SDK Wheel Bundler for Standalone Python Plugins

## Summary

Standalone Python plugins (`sofa-harness-claude`, `sofa-harness-agy`) must vendor the
`nib-harness-sdk` Python package into their offline bundle without `../../` source-path
hacks. This slice upgrades both `build_linux_bundle.py` entry points to consume a standard
PEP 517 `nib-harness-sdk` wheel (`--nib-sdk-wheel`, falling back to the versioned index
package when absent) and wires `scripts/install-local-plugins.go` to build/cache that wheel
from `nib/sdk/python` and inject it into both Host and Linux plugin install flows.

## Requirements

1. `plugins/sofa-harness-claude/scripts/build_linux_bundle.py`:
   - Accepts `--nib-sdk-wheel <path>` (regular non-symlink non-empty `.whl`, else fail closed).
   - Always installs `nib-harness-sdk` into the bundle's site-packages, including under
     `--skip-sdk` (where `claude-agent-sdk` is skipped but the plugin package + nib SDK are
     still vendored).
   - Without `--nib-sdk-wheel`, requests versioned `nib-harness-sdk==0.1.0` from the index.
2. `plugins/sofa-harness-agy/scripts/build_linux_bundle.py`:
   - Accepts `--nib-sdk-wheel <path>` with the same validation and fallback semantics.
   - Adds `nib-harness-sdk` alongside existing gRPC/protobuf/cryptography dependencies.
3. `scripts/install-local-plugins.go` (only production file changed):
   - `-nib-sdk-wheel` override, validation, selection-gated wheel preparation and helper
     argument builders local to the installer; `scripts/plugininstall/install.go` stays at
     baseline (no functional edits outside the blueprint file list).
   - Wheel cache keyed by a SHA-256 manifest of the current non-ignored SDK source paths and
     file contents. Wheel builds from a clean staged copy of the SDK sources (excluding
     `build`, `dist`, `*.egg-info`, `__pycache__`, `.venv` caches) so setuptools cannot carry
     deleted/absent modules over from retained `build/lib` output.
   - Concurrent installer safety: each process owns a private build staging directory
     outside the shared cache (`MkdirTemp` in the OS temp dir), publishes the wheel via an
     atomic temp-dir rename into its immutable manifest directory (reusing a concurrently
     published same-manifest entry), and **never prunes other manifest directories** so
     concurrent installers with different source revisions cannot delete each other's
     published or in-use cache entries. Each installer receives a private temp copy of a
     cached wheel before bundling.
   - Python bundlers launched with `uv run --no-project python` (or plain python fallback)
     so `-skip-claude-sdk` / `-skip-agy-sdk` never sync the plugin project's vendor
     dependencies before the skip flag is parsed.
   - Preserves `-only`, `-host`, `-skip-agy-sdk`, `-skip-claude-sdk` contracts; `run()` stays
     within the blueprint's 80-line `funlen` and 30 `gocognit` gates.
   - Linux `-host` for `agy` builds the self-contained bundle (importing `nib_harness_sdk`
     without the repo worktree); non-Linux `-host` keeps the native launcher entrypoint and
     installs the supplied/built SDK wheel **and its declared runtime dependencies** into
     `<bundle>/site-packages` via `uv pip install --target` (falling back to `pip install
     --target`), without mutating the checkout `.venv`. One interpreter is resolved using
     the native project selection rules (checkout `.venv` if present, else `uv python find`
     in the plugin project directory including uv-managed/project-pinned Python, else PATH);
     that same interpreter is used for dependency staging and recorded in the launcher
     (`uv run --project ... --python <resolved>` or direct fallback) so binary dependency
     ABI matches between installation and launch. Offline wheelhouse variables
     (`PIP_FIND_LINKS`/`PIP_NO_INDEX`/`PIP_INDEX_URL` and `UV_*` equivalents) are translated
     across tools through the child environment (not argv), uv/pip run in the installer's
     invocation working directory so relative wheelhouse paths resolve correctly, and
     install errors report only a safe operation label plus exit status (never argv or
     index credentials). The wheel is also copied to `<bundle>/wheels/`, and the
     darwin/windows launcher prepends the bundle-local `site-packages` to `PYTHONPATH` so
     staged dependencies shadow conflicting checkout environment versions.
4. Tests in `scripts/plugininstall/python_wheel_test.go` cover:
   - real-installer darwin/windows agy host staging and bundle-local SDK import independent
     of checkout paths;
   - manifest cache reuse unchanged and invalidation on SDK module deletion, with clean
     builds on both reused and fresh cache dirs excluding stale `build/lib` modules;
   - concurrent real installers sharing one cold cache root, proving an active slow wheel
     build is not pruned and both installs succeed for the same manifest with a single
     published cache entry and no transient publish/staging entries; and concurrent
     installers with **different source manifests** sharing an explicit cache dir both
     succeed while preserving both independent immutable manifest entries;
   - native darwin/windows agy host install with a checkout `.venv` pinning a conflicting
     dependency version and an offline wheelhouse supplying the SDK's declared dependency,
     proving the generated launcher imports the SDK and dependency from bundle-local
     `site-packages` while leaving the checkout `.venv` untouched;
   - native agy interpreter selection: project-pinned uv Python differing from PATH Python
     (ABI-specific wheel staged under the project-selected interpreter and used by the
     launcher) and uv-managed-only Python with no interpreter on PATH;
   - native agy relative offline `PIP_FIND_LINKS=./wheelhouse` resolved from the installer
     invocation cwd on both uv and pip backends;
   - credential-bearing `PIP_INDEX_URL`/`UV_INDEX_URL` dependency failure proving tokens
     never appear in installer errors or output across uv and pip fallback paths;
   - skip-sdk Linux bundler invocation with no project venv/vendor packages under offline uv
     (`--no-project`), forwarding `--skip-sdk` and `--nib-sdk-wheel` for both plugins.
5. Does not touch `plugins/sofa-harness-codex/`, `plugins/sofa-harness-copilot/`, or files
   beyond the blueprint's exact modification list.

## Acceptance

`go run ./scripts/install-local-plugins.go -host -only claude,agy -skip-claude-sdk
-skip-agy-sdk -plugin-dir <tmp>` produces bundles whose bundled Python imports
`nib_harness_sdk` from inside the bundle (no `/workspace` path dependency), reuses the
cached wheel unchanged, and passes all Go quality gates.
