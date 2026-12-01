# Implementation Plan: `sofa-harness-agy` Dual-Mode Harness (`acp` + `key`) & Host Self-Host Example

## Technical Context

- **Language/Version**: Go 1.24+ (`github.com/lonegunmanb/sofa`), Python 3.12+ (`plugins/sofa-harness-agy`)
- **Primary Dependencies**: `grpcio`, `google-antigravity` (for `key`/`sdk` mode), `agy acp` CLI over ACP v1 JSON-RPC stdio + loopback MCP stdio bridge (for `acp` mode)
- **Testing**: `pytest` (`plugins/sofa-harness-agy/tests/`), `go test ./... -count=1`

## Architecture & File Changes

1. **`plugins/sofa-harness-agy/`** (renamed from `plugins/sofa-harness-antigravity/`):
   - `pyproject.toml`, `bin/sofa-harness-agy`, `scripts/build_linux_bundle.py`
   - `src/sofa_harness_agy/acp_backend.py`: `AgyACPBackend` & `AgyACPSession` speaking ACP v1 JSON-RPC (`initialize`, `session/new`, `session/resume`, `session/set_model`, `session/set_config_option`, `session/prompt`, `session/cancel`, `session/close`, `session/update`, `session/request_permission`) + loopback TCP host-tool server.
   - `src/sofa_harness_agy/mcp_stdio_bridge.py`: Minimal stdlib MCP (`2024-11-05`) stdio server bridging `tools/list` and `tools/call` back to `AgyACPSession`'s loopback TCP server so `sofa_*` / `go_tool` / `external_tool` host tools execute losslessly over `RunTurn`.
   - `src/sofa_harness_agy/backend.py`: Wire `reasoning_effort` → `GeminiModelOptions(thinking_level=...)` in `GoogleAntigravityBackend`, and route `HybridBackend` across `fake_scripted`, `key`/`sdk`, and `acp` modes.
2. **Cross-Platform Quality Script & Installer**:
   - `scripts/check-go-quality.go`: `//go:build ignore` helper running `gofmt -l .`, `go vet ./...`, and `go test ./... -count=1` cross-platform (Windows/macOS/Linux) without requiring POSIX `sh`.
   - `scripts/install-local-plugins.go`: Rename `sofa-harness-antigravity` → `sofa-harness-agy` (`-only agy`).
3. **Self-Host Example & Tests/Docs**:
   - `examples/copilot-agy-self-host/{main.sofa.hcl,variables.sofa.hcl,copilot.auto.sofavars,README.md}`: Switch sandboxes to `runtime = "host"`, add `harness "agy" {}`, set `qc { harness = harness.agy, model_provider = null, model = var.qc_model }` with default `"gemini-4-carbon-medium"`, and use `["go", "run", "./scripts/check-go-quality.go"]` in gatekeepers.
   - `examples/examples_test.go`, `internal/worker/runner/agy_plugin_integration_test.go`, `AGENTS.md`, `docs/{hcl-contract,architecture-contract,harness-plugin-contract}.md`.
