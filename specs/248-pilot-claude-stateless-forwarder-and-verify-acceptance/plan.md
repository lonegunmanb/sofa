# Implementation Plan: Slice 248

## Old-Path Parity Table

| Old path | New path | Caller | Test |
|---|---|---|---|
| v1 handshake.py cookie | nib_harness_sdk.handshake | `__main__.py:61` | `tests/test_packaging.py` |
| v1 proto sofa.harness.v1 | nib.harness.v2 via SDK | servicer/sdk_backend | all plugin tests |
| `_registered_tool_calls` ledger | AsyncTurnForwarder.observe_pre_tool | `servicer.py:454` | `test_sdk_backend.py` |
| `_pending_tool_use_ids` | AsyncTurnForwarder.observe_post_tool | `servicer.py:454` | `test_sdk_backend.py` |
| `_skipped_subagent_read_tool_ids` | forwarder subagent_id | `sdk_backend.py` | `test_sdk_backend.py` |
| `_blocks_read_only` | forwarder tool_category/verb | `sdk_backend.py` | `test_sdk_backend.py` |
| HOST_MCP_SERVER_NAME='sofa' | HostToolNamespace(params.host_tool_namespace) | `servicer.py:302`, `sdk_backend.py:592` | `test_restore_host_tool_name_uses_the_dynamic_namespace` |
| v1 GetCapabilities | build_capabilities manifest | `servicer.py:208` | `test_capabilities_publish_the_full_claude_builtin_manifest` |
| credentialless OpenSession refusal | deferred auth opened lazily, 401 on first turn | `sdk_backend.py:697` | `test_credentialless_auto_open_defers_401_until_first_turn`, `TestClaudePluginBundleLayoutAndCredentialGate` |
| idle FlushRequest before StartTurn | leading flush handled in RunTurn | `servicer.py:328` | `test_run_turn_answers_leading_idle_flush_and_closes_cleanly` |
| verify chaos tool names | manifest-aware READ/EXEC tool + path arg discovery | `scenarios.go:686` | `TestClaudePluginBundlePassesNibHarnessVerify` |
