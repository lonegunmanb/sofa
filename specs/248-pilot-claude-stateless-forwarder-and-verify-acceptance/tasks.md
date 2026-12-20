# Tasks: Slice 248

- [x] T1 Read SDK forwarder/servicer/manifest and verify scenarios/static audit contracts.
- [x] T2 Read claude plugin source and tests; map all v1 imports and stateful hooks.
- [x] T3 Update `plugins/sofa-harness-claude/pyproject.toml` to depend on local `nib-harness-sdk`.
- [x] T4 Delete `handshake.py`, `proto/sofa/harness/v1/*`, `tests/test_handshake.py`.
- [x] T5 Migrate `sdk_backend.py` to `AsyncTurnForwarder` (all hooks via forwarder; remove local state; dynamic host tool namespace; subagent_id; raw tool_call_id; MODEL_STEP_STARTED main-session only).
- [x] T6 Migrate `servicer.py` to `BaseHarnessServicer` + `build_capabilities` full builtin manifest + `OpenSession`/`RunTurn` v2.
- [x] T7 Migrate remaining modules (`backend.py`, `proxy.py`, `scrub.py`, `__main__.py`) to `nib_harness_sdk` imports and namespace.
- [x] T8 Update tests to v2 + add stateless forwarder adversarial tests.
- [x] T9 Update `internal/worker/runner/claude_plugin_integration_test.go` to v2 + verify acceptance.
- [x] T10 Run pytest + Go tests + quality gates; write `summary.md`.
