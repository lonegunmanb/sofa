# Implementation Plan: `169-plugin-claude-and-codex-native-fork`

**Branch**: `169-plugin-claude-and-codex-native-fork`

**Spec**: [spec.md](./spec.md)

**Blueprint**: `docs/stage11/169-plugin-claude-and-codex-native-fork.md`

## Technical Context

- **Languages**: Python 3.12 (`plugins/sofa-harness-claude`, `claude-agent-sdk` 0.2.x), Go 1.27
  (`plugins/sofa-harness-codex` sub-module)
- **Primary deps**: `claude-agent-sdk` (`ClaudeAgentOptions.session_id` / `fork_session`),
  `codex app-server` JSON-RPC (`thread/fork`)
- **Storage**: plugin-local `CLAUDE_CONFIG_DIR` / `CODEX_HOME` session stores only
- **Testing**: `pytest` (claude), `go test ./... -count=1` (codex), repo-root
  `go run ./scripts/check-go-quality.go`
- **Constraints**: no changes outside the two plugin trees and this spec folder; no shared-container
  changes; no Actor/server/CLI/MCP changes.

## Constitution Check

- No HCL / `golden` planning surface touched.
- Plugin boundaries stay pure: claude keeps the injected `AuthProxy`/client factory, codex keeps the
  `appserver` abstraction.
- Red → Green → Refactor is enforced per story (failing tests written and observed first).

## Phase 0 - Research / Evidence

- Slice 168 already regenerated both bindings with `supports_session_fork` / `fork_from_session_id`.
- `claude-agent-sdk` 0.2.190 exposes first-class `session_id` and `fork_session` fields on
  `ClaudeAgentOptions`; no `extra_args` shim is required.
- `auth.py::_session_config_dir` currently emits `<store>/claude-config/<session-id>`, which a
  cross-process fork cannot address; it must collapse to `<store>/claude-config`.
- `sdk_backend.py::open_session` currently mints `sess-claude-<hex>` and never connects eagerly.
- Codex `locateSession` reuses the source dir for resume and `writeConfig` renders
  `config.toml`; fork needs a new `locateForkSession` that never writes the source home.
- `authResolution` only carries the rendered `ProviderConfigToml`; `overrideArgs` therefore cannot
  emit provider overrides today. Structured fields are added alongside the rendered table.

## Phase 1 - Design

### Claude files

| File | Change |
| --- | --- |
| `backend.py` | `SessionOpenParams.fork_from_session_id`, `SessionNotFoundError`, error mapping |
| `servicer.py` | `supports_session_fork=True`, resume/fork mutual exclusion, fork id passthrough |
| `auth.py` | shared `<store>/claude-config` (`0o700`) |
| `sdk_backend.py` | UUID v4 normalisation + `ClaudeAgentOptions.session_id`, fork preflight, `fork_session=True`, eager handshake |
| `tests/*` | shared config dir, UUID, mutual exclusion, fork success/failure |

### Codex files

| File | Change |
| --- | --- |
| `internal/appserver/protocol.go` | `ThreadForkParams` |
| `internal/server/auth.go` | structured provider fields on `authResolution` |
| `internal/server/config.go` | structured `codexConfig.Provider`, `overrideArgs` renders provider/MCP/hooks |
| `internal/server/server.go` | `SupportsSessionFork`, mutual exclusion, `locateForkSession`, `thread/fork`, sidecar-only cleanup, first-turn system prompt |
| `internal/server/*_test.go` | fake `thread/fork`, no source-config rewrite, independent dir cleanup, `-c` provider args, 404 |

### Flow

```
claude fork:  open_session -> resolve_auth(shared config dir) -> validate projects/**/<id>.jsonl
              -> options(resume=id, fork_session=True, session_id=new_uuid)
              -> await session._ensure_client() -> return (new_uuid, false, session)

codex fork:   OpenSession(fork_from_session_id) -> locateForkSession(new sessDir, source home)
              -> broker(sessDir/run) -> codex app-server -c <structured overrides>
              -> thread/fork -> thread.json in new sessDir -> session_id = new thread id
```

## Phase 2 - Verification

- `cd plugins/sofa-harness-codex && go test ./... -count=1`
- `cd plugins/sofa-harness-claude && PYTHONPATH=src:src/sofa_harness_claude/proto python -m pytest`
- `go run ./scripts/check-go-quality.go`

## Phase 3 - As Delivered

- `sdk_backend.py` helpers: `canonical_session_id`, `resolve_source_session_id`,
  `validate_fork_transcript`, `_transcript_cwd`; `build_claude_runtime` takes keyword-only
  `session_id` / `fork_session` so every existing 3-argument call site still type-checks.
- `auth.go`: `providerSpec{Name, WireAPI, BaseURL, EnvKey, AuthHeaderEnv, Headers, ModelCatalogURL}`
  with `fields()` / `render()` / `overrides()`; `renderProviderTable(name, fields)` is unchanged and
  `authResolution.ProviderConfigToml` is still populated, so the rendered table stays byte-identical.
- `config.go`: `codexConfig.providerTable()` prefers the structured `Provider` so `render()` and
  `overrideArgs()` can never disagree; `overrideArgs` now emits `model_provider=` plus
  `model_providers.<name>.*`, which also fixes provider mode combined with an explicit `codex_home`.
- Codex fork tests live in a dedicated `internal/server/fork_test.go` (blueprint allowed
  `server_test.go` / `config_test.go` edits; one focused file keeps the fork contract together) and
  `TestOverrideArgsRenderStructuredProviderFields` in `hostconfig_test.go`.
- Claude tests run through the stdlib `venv` + `pip install` path rather than `uv run`; `uv` is not
  available in the sandbox. Dependency/version pins are unchanged (`pyproject.toml` untouched).

