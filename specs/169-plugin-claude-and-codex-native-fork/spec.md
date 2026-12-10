# Feature Specification: `claude` & `codex` Native Session Fork (`169-plugin-claude-and-codex-native-fork`)

**Feature Branch**: `169-plugin-claude-and-codex-native-fork`

**Created**: 2026-12-10

**Status**: Approved

**Input**: `docs/stage11/README.md`, `docs/stage11/sidecar-ask-native-fork-design.md` (D1, D2), `docs/stage11/169-plugin-claude-and-codex-native-fork.md`, `plugins/sofa-harness-claude/**`, `plugins/sofa-harness-codex/**`.

## Scope

Slice 169 gives the two fork-capable built-in harnesses real native session-fork behaviour on top of
the slice-168 protocol fields. It is limited to `plugins/sofa-harness-claude/**`,
`plugins/sofa-harness-codex/**`, and this spec folder. It must not touch `internal/worker/**`,
`internal/server/**`, `internal/cli/**`, `internal/mcpserver/**`, `internal/actor/**`, or `web/**`.

### User Story 1 - `sofa-harness-claude` native fork (Priority: P1)

- `GetCapabilities` reports `supports_session_fork = True`.
- Provider/Env sessions share one role-scoped `CLAUDE_CONFIG_DIR` at
  `<session_store_directory>/claude-config` (mode `0o700`), so a second process can locate and fork
  the source `<uuid>.jsonl`.
- New main sessions use a strict RFC-4122 UUID v4:
  - a valid UUID supplied by the host is reused, otherwise `str(uuid.uuid4())` is generated;
  - the id is passed through the first-class `ClaudeAgentOptions.session_id` field (never
    `extra_args`);
  - `OpenSessionResponse.session_id` and the on-disk `<uuid>.jsonl` agree exactly;
  - ordinary main sessions stay lazy (no eager CLI handshake).
- Native forked sessions (`fork_from_session_id != ""`, `resume_session_id == ""`):
  1. locate `<CLAUDE_CONFIG_DIR>/projects/**/<fork_id>.jsonl`, require a non-empty file containing
     at least one decodable JSON record, and require the first record carrying `cwd` to match
     `working_directory` after `os.path.normcase(os.path.realpath(...))`; otherwise the temporary
     `AuthProxy` is closed and `ERROR_CATEGORY_SESSION_NOT_FOUND` (HTTP 404) is returned;
  2. pre-allocate a fresh UUID v4 that differs from the source id and build
     `ClaudeAgentOptions(resume=fork_id, fork_session=True, session_id=new_id, ...)`;
  3. complete the `await session._ensure_client()` handshake inside `open_session`, cleaning up the
     process/proxy and mapping failures to `SESSION_NOT_FOUND`, then return
     `(new_session_id, False, session)` so later turns reuse the connected client.

### User Story 2 - `sofa-harness-codex` native fork (Priority: P1)

- `GetCapabilities` reports `SupportsSessionFork: true`.
- `internal/appserver/protocol.go` declares `ThreadForkParams` (threadId, model, modelProvider,
  cwd, approvalPolicy `"never"`, sandbox, developerInstructions) and reuses `ThreadStartResult` to
  parse `result.thread.id`.
- `locateForkSession(storeRoot, forkFromID, auth)` always creates a **new independent**
  `sessions/<new_token>` directory (bridge socket at `<sessDir>/run`, new `thread.json` inside it),
  and resolves the source `CODEX_HOME` read-only: `auth.CodexHome` for host login, otherwise
  `<sourceDir>/codex-home` found through `findThreadDir` (missing → `SESSION_NOT_FOUND`, 404).
- The source `config.toml` is never rewritten: structured provider fields (`BaseURL`, `WireAPI`,
  `EnvKey`, headers) are kept on `authResolution`/`codexConfig` and rendered by
  `overrideArgs(...)` into `-c model_provider=...`, `-c model_providers.<name>.*`,
  `-c sandbox_mode="read-only"`, sofa MCP and hook overrides. Fork always uses `overrideArgs`.
- If `thread/fork` ignores `developerInstructions`, the read-only system prompt is stored when
  `forkID != "" && system_prompt != ""` and prefixed as
  `<system_instructions>...</system_instructions>` to the first `turn/start` input.
- Closing or failing a fork only removes the sidecar's own `sessions/<new_token>` directory.

### User Story 3 - Zero source-session pollution (Priority: P1)

For both plugins, a fork returns an `OpenSessionResponse.session_id` different from
`fork_from_session_id`, never overwrites source session files or the source
`CODEX_HOME/config.toml`, and never deletes the source session directory on `CloseSession`.

### User Story 4 - Mutual exclusion (Priority: P1)

Both plugins reject `resume_session_id != ""` together with `fork_from_session_id != ""` with
`ERROR_CATEGORY_INTERNAL` and HTTP `400` before opening anything.

## Requirements

- **FR-001**: claude `GetCapabilities.supports_session_fork` MUST be `True`.
- **FR-002**: claude provider/env `CLAUDE_CONFIG_DIR` MUST be the shared `<store>/claude-config`
  with `0o700` permissions (no per-session subdirectory).
- **FR-003**: claude new main session ids MUST be canonical lowercase UUID v4 (or the host-provided
  valid UUID), passed via `ClaudeAgentOptions.session_id`, and returned verbatim.
- **FR-004**: claude fork MUST validate the source `.jsonl` (exists, non-empty JSON, matching
  normalised `cwd`), use `fork_session=True`, and perform a synchronous client handshake inside
  `open_session`; any validation or handshake failure MUST return `SESSION_NOT_FOUND` (404).
- **FR-005**: claude fork MUST return a new UUID distinct from the source id and mark `resumed=False`.
- **FR-006**: codex `GetCapabilities.supports_session_fork` MUST be `true`.
- **FR-007**: codex `ThreadForkParams` MUST be sent through the `thread/fork` JSON-RPC method and the
  new thread id parsed from `ThreadStartResult.Thread.ID`.
- **FR-008**: codex fork MUST use a fresh `sessions/<token>` dir and only read the source
  `CODEX_HOME`; source `config.toml` bytes MUST remain unchanged.
- **FR-009**: codex fork MUST pass all session settings (provider table, sandbox, MCP, hooks) via
  `-c` override args rendered from structured provider fields.
- **FR-010**: codex fork MUST prefix the first turn input with `<system_instructions>` when a
  read-only system prompt was provided.
- **FR-011**: `CloseSession` on a forked codex session MUST delete only the sidecar dir.
- **FR-012**: both plugins MUST reject resume+fork combinations with HTTP 400.
- **FR-013**: fork ids that cannot be located MUST return `ERROR_CATEGORY_SESSION_NOT_FOUND` / 404.

## Forbidden Areas

`internal/worker/**`, `internal/actor/**`, `internal/server/**`, `internal/cli/**`,
`internal/mcpserver/**`, `web/**`, `contracts/actors/**`, `internal/actor/gen/**`,
`verification/tla/**`, `wontonsched`, `NodeContainerSpec`, and suspended Stage 7 Track A IM types.
