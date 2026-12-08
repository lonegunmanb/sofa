# Spec: Slice 132 — Case-insensitive read-only gate, four-plugin installer, container/host E2E

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`
**Blueprint**: `docs/stage9/132-plugin-installer-and-harness-e2e.md`
**Design**: `docs/stage9/codex-and-claude-harness-plugins-design.md`
**Depends on**: slices `130` (`sofa-harness-codex`) and `131` (`sofa-harness-claude`)

## 1. Problem statement

Three defects made the freshly incubated `codex` and `claude` harnesses unusable together with the
existing `copilot` and `agy` plugins:

1. `internal/session/gates.go:isReadOnlyBuiltInTool` matched only lowercase names. Claude Code
   reports `Read` / `Grep` / `Glob` / `LS` / `NotebookRead`, so during the human-interjection pause
   (Gate 1, `mustPauseForHuman == true`) every read-only built-in was classified as a write and the
   agent could not answer the operator's question.
2. `scripts/install-local-plugins.go` only knew two plugins and had no way to install a
   self-contained `codex` or `claude` bundle on the host, so `-host` produced directories that
   still required a globally installed `codex` CLI or a system Python.
3. Nothing proved that an *installed* bundle actually boots: no Tier 2 test drove a real container
   image (`alpine` musl vs `golang:1.27` glibc) or the `HostEngine` path through
   Work → gatekeeper → read-only QC, and the credential matrix (`401` without a credential,
   host-only login reuse) was unverified end to end.

Slice 132 fixes the gate, generalises the installer to four plugins with pinned, self-contained
artefacts, and adds the `//go:build integration` end-to-end acceptance for both new plugins.

## 2. User stories

- **US1 — Read-only tools survive the human pause**: as an operator, I interject on the board while
  the agent works; the agent must still be able to `Read`/`Grep`/`Glob`/`LS`/`NotebookRead` to answer
  me, while `Write`/`Edit`/`Bash` stay blocked.
- **US2 — One installer, four self-contained plugins**: as a developer, `go run
  ./scripts/install-local-plugins.go -host` installs `copilot`, `agy`, `codex` and `claude` as
  runnable host layouts, and `-only codex,claude` installs a subset, without ever needing a global
  `codex` binary or Python.
- **US3 — Container parity**: as a platform engineer, the same installed container bundle runs inside
  `golang:1.27` (glibc) with `sandbox { runtime = "container" }`, completes Work → gatekeeper →
  read-only QC, and fails closed with `401` when no credential is configured even if the caller forges
  `options = { _test_runtime_mode = "host" }`.
- **US4 — Host login reuse is host-only**: with `sandbox { runtime = "host" }` the codex plugin keeps
  `~/.codex` byte-identical (no rewriting of `config.toml`) and neutralises rogue third-party MCP
  servers via `-c` overrides; the claude plugin reuses `~/.claude` login state only in the same
  condition.
- **US5 — Diagnostics that survive a crash**: a dead app-server must report its stderr tail instead of
  a bare `connection closed`, otherwise an E2E failure is undebuggable.

## 3. Functional requirements

### 3.1 Main repository

- **FR-001** `internal/session/gates.go:isReadOnlyBuiltInTool` normalises with
  `strings.ToLower(strings.TrimSpace(toolName))` and matches `view`, `read`, `read_file`,
  `notebookread`, `grep`, `grep_search`, `glob`, `glob_files`, `list_dir`, `find_by_name`, `ls`,
  `search`.
- **FR-002** The normalisation is presentation-only: the host keeps the original tool name for
  `tool_call_quota` keys and WebUI events.
- **FR-003** No file under `internal/actor/**` and no file under `proto/sofa/harness/v1/` changes.

### 3.2 Installer

- **FR-004** `scripts/install-local-plugins.go` keeps every existing flag
  (`-skip-agy-sdk`, `-copilot-linux-bin`, `-copilot-src`, `-plugin-dir`, `-host`, `-os`, `-arch`,
  `-runtime-bin`, `-cache-dir`, `-print-target`) with unchanged semantics.
- **FR-005** `-only` accepts a comma-separated subset of `copilot,agy,codex,claude`; empty installs
  all four; an unknown name is a usage error listing the accepted names.
- **FR-006** New flags: `-codex-linux-bin`, `-codex-src` (mutually exclusive, forwarded to
  `plugins/sofa-harness-codex/scripts/build-bundle.go`) and `-skip-claude-sdk` (forwarded as
  `--skip-sdk` to `plugins/sofa-harness-claude/scripts/build_linux_bundle.py`).
- **FR-007** `-codex-src` accepts either a directory or a Go package pattern resolved with
  `go list -f {{.Dir}}`, so a local stub can replace the pinned release binary.
- **FR-008** `buildAndInstallCodex` stages `<plugin>/<os>_<arch>`, requires a regular
  non-symlink `bin/codex[.exe]` with mode `0755`, and installs it with `atomicReplaceDir`.
- **FR-009** `buildAndInstallClaude` stages the bundler output, verifies the tree contains no
  symlinks, and installs the `sofa-harness-claude` (`0755`) or `sofa-harness-claude.cmd` entrypoint.
- **FR-010** Installer decision logic lives in `scripts/plugininstall` as pure functions so it is
  unit-testable without containers, `uv`, Go cross-compilation or a network.

### 3.3 Integration tests (`//go:build integration`)

- **FR-011** `internal/worker/runner/codex_plugin_integration_test.go` covers: host bundle
  Work → gatekeeper → QC through the real MCP bridge; container bundle equivalent; `wire_api =
  "completions"` rejected with `400` at `OpenSession`; container sandbox with no credential
  (including a forged `_test_runtime_mode = "host"`) fails with `401`; host login keeps
  `~/.codex/config.toml` byte-identical and disables a rogue `mcp_servers.rogue` entry through `-c`.
- **FR-012** `internal/worker/runner/claude_plugin_integration_test.go` pins
  `claudeIntegrationImage = docker.io/library/golang:1.27` (glibc; never `alpine` musl) and covers
  bundle layout/credential gate, host bundle Work → gatekeeper → QC against a deterministic
  Anthropic `/v1/messages` SSE stub, and the container equivalent.
- **FR-013** The Claude SSE stub asserts the upstream request carries the exact provider credential
  (`x-api-key` or `Authorization: Bearer`) and the provider custom header, and that the plugin's
  `sofa-loopback` placeholder never escapes.
- **FR-014** `requireContainerRuntime(t)` is the first statement of every container case (podman on
  `PATH` + `podman info`); `requireHostLayout(t)` guards host-login cases; pristine skips stay
  named and non-fatal while real assertion failures stay fatal.
- **FR-015** The Claude bundle toolchain helper resolves `uv` from `SOFA_TEST_UV`, `UV`, `PATH` or
  `~/.local/bin`, and prepends it to `PATH` for the bundler subprocess.

### 3.4 Plugin defects found and fixed by the E2E

- **FR-016** The codex plugin must not scrub its own environment before `Serve`: unsetting
  `SOFA_HARNESS_PLUGIN` breaks the go-plugin handshake.
- **FR-017** `OpenSession` accepts the empty `session_id` the host sends on the first Work attempt,
  mints `sess-codex-<16 hex>`, returns it, and resumes correctly afterwards.
- **FR-018** The codex app-server client drains the child's stderr before composing an exit error so
  the tail is always present.
- **FR-019** The claude plugin forwards the host JSON Schema verbatim to the SDK MCP tool; flattening
  properties to Python types made every parameter required and rejected valid `sofa_checkpoint`
  calls client-side.

### 3.5 Documentation

- **FR-020** `docs/hcl-contract.md` documents `harness "codex"` / `harness "claude"`, the
  `glibc >= 2.28` container requirement and the multi-worker OAuth `refresh_token` race warning.
- **FR-021** `docs/harness-plugin-contract.md` adds both plugins to the §6 SDK mapping table and the
  §7 same-repository incubation tree.

## 4. Out of scope

- Any change to `proto/sofa/harness/v1/harness.proto`, `internal/actor/**`, `wontonsched`, the
  `082`–`093` IM gateway track, or slice `133`/`134` IPC work.
- Committing live-network tests, API keys, tokens or `.env` files. Real-endpoint smoke runs happen
  outside the repository (see `summary.md`).
- New harness features beyond what slices `130`/`131` already specify.

## 5. Success criteria

- `go run ./scripts/check-go-quality.go` exits `0`.
- `go test -tags=integration ./internal/worker/runner -run "Test(Codex|Claude)Plugin" -count=1 -v`
  exits `0` with every case either `PASS` or a named `SKIP` justified by a missing capability
  (no container runtime, or a sandbox container that forbids host-login layouts).
- `plugins/sofa-harness-codex` `go test ./...` and `plugins/sofa-harness-claude`
  `uv run pytest` are green offline.
- An installed bundle of each plugin completes a real `OpenSession` + `RunTurn` against the real
  provider endpoint (evidence recorded, secrets redacted, in `summary.md`).
