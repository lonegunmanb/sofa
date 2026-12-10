# Tasks: `169-plugin-claude-and-codex-native-fork`

**Spec**: [spec.md](./spec.md) | **Plan**: [plan.md](./plan.md)

## Story 1 - `sofa-harness-claude` native fork

- [x] T001 [P] [US1] (RED) `tests/test_auth_and_proxy.py`: assert `_session_config_dir` collapses to
      `<store>/claude-config` with `0o700` for provider/env modes and is identical across two
      different session ids.
- [x] T002 [P] [US1] (RED) `tests/test_servicer.py`: `GetCapabilities.supports_session_fork is True`;
      `OpenSession` forwards `fork_from_session_id`; resume+fork ⇒ `ERROR_CATEGORY_INTERNAL` 400.
- [x] T003 [US1] (RED) `tests/test_sdk_backend.py`: main session ids are UUID v4 and land on
      `ClaudeAgentOptions.session_id`; host-supplied UUID is preserved; invalid id is replaced.
- [x] T004 [US1] (RED) `tests/test_sdk_backend.py`: fork validates `<config>/projects/**/<id>.jsonl`
      (missing / empty / cwd mismatch ⇒ `SessionNotFoundError` + proxy closed), success uses
      `resume=fork_id`, `fork_session=True`, fresh UUID v4 `session_id`, and performs the eager
      `_ensure_client()` handshake inside `open_session`.
- [x] T005 [US1] `backend.py`: add `fork_from_session_id` dataclass field and
      `SessionNotFoundError` mapped to `ERROR_CATEGORY_SESSION_NOT_FOUND` / 404.
- [x] T006 [US1] `servicer.py`: capability `True`, mutual exclusion, forward fork id.
- [x] T007 [US1] `auth.py`: shared `<store>/claude-config` (`0o700`).
- [x] T008 [US1] `sdk_backend.py`: UUID v4 ids via `ClaudeAgentOptions.session_id`, fork preflight +
      eager handshake, cleanup on failure.
- [x] T009 [US1] Run `pytest` in `plugins/sofa-harness-claude` → green.

## Story 2 - `sofa-harness-codex` native fork

- [x] T010 [P] [US2] (RED) `internal/server/server_test.go`: capability `SupportsSessionFork`,
      resume+fork ⇒ 400, unknown fork id ⇒ 404 `SESSION_NOT_FOUND`.
- [x] T011 [P] [US2] (RED) `internal/server/hostconfig_test.go`:
      `TestOverrideArgsRenderStructuredProviderFields` pins that `overrideArgs` renders
      `model_provider` / `model_providers.<name>.*` from structured provider fields without leaking
      the secret and emits nothing for host login.
- [x] T012 [US2] (RED) `internal/server/fork_test.go`: independent `sessions/<token>` dir, source
      `config.toml` untouched, `<system_instructions>` injected into the first turn only, and
      `CloseSession` keeps the source dir.
- [x] T013 [US2] `internal/appserver/protocol.go`: `ThreadForkParams`.
- [x] T014 [US2] `internal/server/auth.go` + `config.go`: structured provider fields + override
      rendering.
- [x] T015 [US2] `internal/server/server.go`: `SupportsSessionFork`, mutual exclusion,
      `locateForkSession`, `thread/fork`, first-turn system prompt, sidecar-only cleanup.
- [x] T016 [US2] `internal/server/fakecodex_test.go`: fake `thread/fork` support.
- [x] T017 [US2] Run `go test ./... -count=1` in `plugins/sofa-harness-codex` → green.

## Story 3/4 - Cross-cutting verification

- [x] T018 Confirm fork responses never reuse `fork_from_session_id` and close/fail paths never
      delete source session data (covered by T004/T012).
- [x] T019 `go run ./scripts/check-go-quality.go` passes.
- [x] T020 Write `/.sofa/artifacts/summary.md`.
