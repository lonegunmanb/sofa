# Feature Specification: `sofa-harness-agy` Dual-Mode Harness (`acp` + `key`) & Host Self-Host Example

**Feature Branch**: `main`  
**Created**: 2026-12-01  
**Status**: Active  

## User Scenarios & Testing

### User Story 1 - Rename `antigravity` Harness Plugin to `agy` with Dual `acp` and `key` Modes (Priority: P1)

Operators declare `harness "agy" {}` in `*.sofa.hcl` to run Google Antigravity sessions either via a locally signed-in `agy` CLI (`agy acp` JSON-RPC over stdio, supporting signed-in OAuth models like `gemini-4-carbon-medium` without an API key) or via API-key mode (`GEMINI_API_KEY` / `GOOGLE_API_KEY` backed by `google-antigravity` SDK or `agy acp`).

**Acceptance Scenarios**:

1. **Given** `harness "agy" {}` with no `GEMINI_API_KEY` in `harness_env` (or `options = { mode = "acp" }`), **When** `OpenSession` and `RunTurn` execute, **Then** `sofa-harness-agy` spawns `agy acp`, initializes an ACP v1 session in `working_directory`, selects `gemini-4-carbon-medium` (or combines `model` + `reasoning_effort` such as `gemini-4-carbon` + `medium`), exposes `host_tools` (`sofa_qc_submit_verdict`, `sofa_qc_open_issues`, `sofa_checkpoint`, etc.) via an isolated loopback stdio MCP server, enforces `read_only` / `PreToolUse` / `PostToolUse` gates, and supports `AbortTurn` (`session/cancel`) and `ResumeSession` (`session/resume`).
2. **Given** `harness "agy"` with `GEMINI_API_KEY` in `env_refs` (or `options = { mode = "key" }`), **When** `OpenSession` executes, **Then** `sofa-harness-agy` uses `GoogleAntigravityBackend` (`LocalAgentConfig`), keeps `GEMINI_API_KEY` out of `os.environ` and shell tools, and maps `reasoning_effort` (`minimal`/`low`/`medium`/`high`/`xhigh`) onto `GeminiModelOptions(thinking_level=...)`.
3. **Given** `go run ./scripts/install-local-plugins.go -host`, **When** run on Windows/macOS/Linux, **Then** `<plugin-dir>/sofa-harness-agy/<os>_<arch>/` is atomically installed and discovered by `internal/harness/installer`.

---

### User Story 2 - Self-Host Example Runs on `runtime = "host"` with `copilot` Worker + `agy` (`gemini-4-carbon-medium`) QC (Priority: P1)

`examples/copilot-agy-self-host` runs on `runtime = "host"` using `harness.copilot` for planning/implementation and `harness.agy` (`model_provider = null`, `model = "gemini-4-carbon-medium"`) for independent read-only QC, with cross-platform Go gatekeepers that do not depend on POSIX `sh`.

**Acceptance Scenarios**:

1. **Given** `examples/copilot-agy-self-host`, **When** compiled and round-tripped through `.sofaplan` in `examples/examples_test.go`, **Then** `worker.plan_slices` and `dynamic_worker.implement_slices` use `sandbox.go_dev` (`runtime = "host"`) + `harness.copilot`, `qc` uses `sandbox.qc_audit` (`runtime = "host"`) + `harness.agy` + `model_provider = null` + default `qc_model = "gemini-4-carbon-medium"`, and gatekeepers invoke `go run ./scripts/check-go-quality.go` without requiring `sh`.

## Requirements

- **FR-001**: Rename `plugins/sofa-harness-antigravity` to `plugins/sofa-harness-agy` (Python package `sofa_harness_agy`, capabilities `harness_name = "agy"`).
- **FR-002**: Support `options.mode` values `"auto"` (default: `"key"` when `GEMINI_API_KEY`/`GOOGLE_API_KEY` is present in `harness_env`, else `"acp"`), `"acp"` (`agy acp` subprocess), and `"key"` / `"sdk"` (`GoogleAntigravityBackend`), while retaining `options.backend == "fake_scripted"` for deterministic offline tests.
- **FR-003**: Update `scripts/install-local-plugins.go`, `examples/copilot-agy-self-host`, `examples/examples_test.go`, `internal/worker/runner/agy_plugin_integration_test.go`, and contract docs (`AGENTS.md`, `docs/hcl-contract.md`, `docs/architecture-contract.md`, `docs/harness-plugin-contract.md`) consistently.
