# Implementation Plan: Slice 250 — AGY Stateless Forwarder Migration

## Reference Template

`plugins/sofa-harness-claude/src/sofa_harness_claude/{servicer.py,backend.py,sdk_backend.py}` and
`specs/248-pilot-claude-stateless-forwarder-and-verify-acceptance/` are the proven v2 migration template.
`nib/sdk/python/src/nib_harness_sdk/{handshake.py,forwarder.py,servicer.py,manifest.py}` is the SDK API.
`nib/harness/verify/static_audit.go` + `scenarios.go` define verify gates.

## Files to Modify / Delete

### Delete
- `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py`
- `plugins/sofa-harness-agy/src/sofa_harness_agy/proto/sofa/harness/v1/harness_pb2.py`
- `plugins/sofa-harness-agy/src/sofa_harness_agy/proto/sofa/harness/v1/harness_pb2_grpc.py`
  (and `proto/` `__init__.py` files if present)
- `plugins/sofa-harness-agy/tests/test_handshake.py`

### Modify
- `plugins/sofa-harness-agy/pyproject.toml`: add `nib-harness-sdk>=0.1.0` dependency,
  `[tool.uv.sources] nib-harness-sdk = { path = "../../nib/sdk/python" }`, `pythonpath = ["src"]`.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/__main__.py`: import handshake helpers from
  `nib_harness_sdk` (`prepare_handshake`, `start_grpc_server`, `write_handshake_line`, `HandshakeError`,
  `configure_stderr_logging`, `scrub_plugin_env` as appropriate — mirror claude `__main__.py`).
- `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py`: subclass `BaseHarnessServicer`, use
  `build_capabilities(...)`, `AsyncTurnForwarder`, `AsyncPipeQueue`, `HostToolNamespace`; register AGY
  `BuiltinTool` manifest (`classify_agy_tool` categories, `expects_stream_start=False`,
  `supports_post_tool_context=False`); pass `provider`, `fork_from_session_id`, `host_tool_namespace`,
  context windows into `SessionOpenParams`; reject fork 422 / external provider 400; preserve
  `classify_exception`, skills staging, HybridBackend, fake_scripted; remove v1 reader loop;
  support leading FlushRequest and idle flush.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py`: import `nib_harness_sdk`; extend
  `SessionOpenParams` with `provider`, `fork_from_session_id`, `context_window_tokens`,
  `auto_compact_token_limit`, `host_tool_namespace`; update `TurnCallbacks` protocol with keyword args
  (`channel`, `subagent_id`, `arguments_json`, `exit_code`, `has_exit_code`); remove fabricated `tc-*`
  IDs and local `_active_tool_calls` ledger in `GoogleAntigravitySession`, pass `tool_call_id=""` when
  native ID absent; forward raw events; keep `classify_agy_tool`, `_AGY_*_TOOL_NAMES` for manifest.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/acp_backend.py`: delete `_DualObserverDecisionCache`
  and all local caches/blacklists/signature helpers; dynamic `HostToolNamespace` env passed to bridges;
  route `session/update` STREAM through `AsyncPipeQueue` to forwarder; permission uses PERMISSION
  channel; hooks use HOOK channel; rename `"sofa"` MCP server to `namespace.namespace`; rename env
  `SOFA_MCP_BRIDGE_PORT/TOKEN` → e.g. `NIB_AGY_BRIDGE_PORT/TOKEN` (update mock tests accordingly);
  `_pythonpath_for_bridge` forwards `nib_harness_sdk` package path + `pkg_src`, drops proto path;
  preserve `is_isolated_home_env`, `resolve_window_settings`, `compute_agy_context_pressure`,
  `install_managed_hooks` (host mode never touches `~/.gemini`), `resolve_agy_window_limits`,
  `_extract_chunk_text`, `_extract_tool_error`, `_write_json_atomic`.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/hook_bridge.py`: standalone stdlib script; dynamic
  namespace env (e.g. `NIB_HOST_TOOL_NAMESPACE`, plus optional explicit tool names env); raw HOOK
  channel; remove `"sofa"`/`mcp_sofa_`/`SOFA_HOST_TOOL_NAMES` hardcodes; PostToolUse strictly `{}` on all
  paths; PreToolUse `{"decision":"allow"|"deny","reason":...}`; always exit 0; fail-closed.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/mcp_stdio_bridge.py`: remove `"sofa"` serverInfo/env
  hardcode; dynamic bridge token/port env names; preserve malformed JSON/invalid UTF-8 resilience.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py` tests & `tests/{test_acp_backend.py,
  test_hook_bridge.py, test_servicer.py,test_issue100_101_error_classification.py,
  test_issue100_101_qc_rework.py,test_issue98_utf8_hardening.py}`: import `nib_harness_sdk`; replace
  `_DualObserverDecisionCache` tests with stateless-forwarder adversarial matrix (dynamic namespace,
  dual-channel no-cache fail-closed, standalone hook_bridge subprocess import, strict `{}` post-tool);
  update capability assertions (`protocol_version=2`, builtin manifest, fork false, post-tool false).
- `plugins/sofa-harness-agy/uv.lock`: regenerate via `uv lock` / `uv sync`.
- `internal/worker/runner/agy_plugin_integration_test.go`: update v2 expectations and add
  `TestAgyPluginBundlePassesNibHarnessVerify` using `verify.RunVerify` with
  `ProviderType: "gemini"` (or whatever verify accepts; check `verify.VerifyOptions` supported types;
  claude uses `"anthropic"`; AGY may use `"gemini"`); ensure bundle build script works after deletion
  of proto tree.
- Check `plugins/sofa-harness-agy/scripts/build_linux_bundle.py` for proto path references and
  `nib-harness-sdk` installation.

## Old-Path Parity Table

| Old behavior/path | New path | Production caller | Test |
|---|---|---|---|
| `sofa_harness_agy.handshake.prepare_handshake/start_grpc_server` | `nib_harness_sdk.prepare_handshake/start_grpc_server` | `__main__.py::main` | `tests/test_packaging.py` + `test_servicer.py` handshake port test |
| Local `proto/sofa/harness/v1/harness_pb2*` | `nib_harness_sdk.harness_pb2*` | all modules | `test_importing_package_exposes_v2_proto` |
| `_DualObserverDecisionCache` dedup (hook/ACP/update) | remove cache; forward all observations | `acp_backend.py::_stdout_loop/_handle_*` | `test_acp_backend.py::test_stateless_forwarder_*` |
| Local `_MUTATING_TOOL_NAMES` read-only block | host `TurnGate` PERMISSION/HOOK denial honored | `acp_backend.py::_handle_permission_request` | `test_read_only_permission_denied_by_host_and_no_cache` |
| `mcp_sofa_` / `server == "sofa"` / `SOFA_HOST_TOOL_NAMES` | `HostToolNamespace(params.host_tool_namespace)` env to bridges | `acp_backend.py::_build_acp_mcp_servers`, `hook_bridge.py::_is_host_tool` | `test_dynamic_host_tool_namespace` |
| `SOFA_MCP_BRIDGE_PORT/TOKEN` | new neutral env names (match claude/NIB naming) | `acp_backend.py`, `hook_bridge.py`, `mcp_stdio_bridge.py` | `test_acp_start_injects_window_override_bridge_env_and_hooks` |
| Fabricated `tc-hook-*` / `tc-{uuid}` IDs | `tool_call_id=""` when native ID absent | `backend.py`, `acp_backend.py` | `test_no_fabricated_tool_call_ids` |
| `protocol_version=1`, no builtin manifest | `protocol_version=2`, full AGY `BuiltinTools` | `servicer.py::GetCapabilities` | `test_capabilities_publish_full_agy_manifest` |
| `SOFA_HARNESS_PLUGIN` cookie | SDK `NIB_HARNESS_PLUGIN` | `__main__.py` | `test_handshake_survives_ambient_env_scrub` |
| proto pythonpath entry | explicit SDK package path forwarding | `acp_backend.py::_pythonpath_for_bridge` | `test_hook_bridge_subprocess_imports_without_proto` |

## Constraints

- Preserve `is_isolated_home_env`/host-mode no-write `~/.gemini` guarantee.
- Preserve `utf8_guard.py` sanitization behaviors and `classify_exception` mappings (Issue #98/#100/#101).
- Preserve `AgyACPSession._normalized_tool_signature` only if still needed? Slice deletes cache/signature
  machinery; remove it and tests tied to dual-observer caching.
- Never run `git commit`/`git push`; never touch codex/copilot plugin dirs.

## QC Rework Delta

### QC-010 — ACP execution-status lifecycle gating

- `AgyACPSession._handle_session_update` now reads ACP `status` for `tool_call` and `tool_call_update`.
- `TOOL_EXECUTION_START` and advisory STREAM pre-tool observation only fire on `in_progress`; `pending`/omitted
  status means not started. A `tool_call_update` transitioning to `in_progress` emits START even when the
  advisory STREAM pre-tool decision is deny.
- Regressions: `test_agy_stateless_adversarial.py` lifecycle pending→in_progress→completed and
  pending→failed-rejected no-START cases; `test_issue98_utf8_hardening.py` fixture updates to explicit
  `in_progress`.

### QC-011 — Shared TurnGate gatekeeper hygiene scope

- Files: `nib/session/turn_gate_adapter.go` (production), `nib/session/slice250_agy_cross_channel_regression_test.go`
  (regression). This is the minimal host-side gatekeeper repair required by design §4.2 Tier-2 cross-channel
  pairing after removing the plugin-local dual-observer cache; no other shared behavior changes.
- Cross-channel alias is capability-fenced to `ProtocolVersion >= 2` (`preCorrelationSlotsLocked` and
  `slotConflictsWithObservation` pass `a.protocolVersion >= 2` into `acceptsCrossChannelAlias`); legacy v1
  sessions never alias distinct native IDs.
- Cross-channel alias requires distinct observation channels plus a matching normalized operation fingerprint
  (`operationFingerprint` / `operationPathRole` / `acceptsCrossChannelAlias` / `slotConflictsWithObservation`),
  preserving the directional argument role (`Source` vs `Destination`), collapsing only true aliases of one role
  (`Path`/`AbsolutePath` and generic path keys into the `path` role), and normalizing relative/absolute path
  values against the session workDir while retaining material arguments such as line ranges. Same-channel
  distinct calls remain separate; opposite-direction moves and disjoint line ranges reserve independently.
- Regressions: `TestGateController_AgyCrossChannelNativeIDCorrelation/disjoint_line_ranges_reserve_independently`
  (HOOK lines 1–15 + PERMISSION lines 41–55, budget 2 ⇒ both allowed, remaining 0, two active slots), and
  `TestGateController_AgyCrossChannelNativeIDCorrelation/legacy_v1_protocol_does_not_cross-channel_alias_distinct_native_IDs`
  (v1 remains two independent reservations).

### QC-012 — ACP delta metadata preservation

- `AgyACPSession` stores protocol-only tool-call delta metadata (`name`, `kind`, `rawInput`) keyed by
  `toolCallId`; `_merged_acp_tool_call` inherits omitted fields on `tool_call_update` and
  `_forget_acp_tool_call` drops terminal entries. Metadata is cleared at `run_turn` start and is never consulted
  for admission or dual-observer decisions.
- Regressions: `test_agy_stateless_adversarial.py` sparse status-only `in_progress`/`completed` lifecycle and
  rejected pending/failed cases asserting `read_file` identity plus `Path=a.go` arguments and metadata cleanup;
  `test_acp_backend.py` end-to-end post-call expectation `("tc-read-1", "read_file", True)`.

### QC-013 — ACP programmatic name vs display title delta

- `AgyACPSession._merged_acp_tool_call` stores ACP programmatic `name` and display `title` separately.
  A `tool_call_update` that only changes `title`, or that omits/nulls `name`, preserves the prior programmatic
  name and original `kind`/`rawInput`; `title` is used as the effective tool name only when no programmatic
  name was ever reported.
- Regressions: `test_agy_stateless_adversarial.py::TestAgyStatelessAdversarial::test_title_delta_preserves_programmatic_name`
  covers title-only `in_progress` and completion deltas (including explicit `name: null`) asserting STREAM
  pre/post `tool_name == "read_file"` with original `Path`/`Range` arguments, `TOOL_EXECUTION_START`/`COMPLETE`
  identity/arguments, terminal metadata cleanup, and display-title fallback when no programmatic name exists.


### QC Round 3 (Negotiation Round 1 Revisions)

- **AGY_PERMISSION_DELTA_METADATA**: `AgyACPSession._handle_permission_request` resolves the raw `toolCall`
  payload through `_merged_acp_tool_call(call_id, tc)` (native `toolCallId` retained; merged `name`, `kind`,
  `rawInput` used for host-tool classification and `PreToolUse`) before permission decision/forwarding.
  Regressions: `test_acp_backend.py::test_sparse_permission_request_resolves_announced_metadata` and the
  sparse announced-`tool_call` + ID-only `session/request_permission` case in
  `test_agy_stateless_adversarial.py::TestAgyStatelessForwarder_Adversarial::test_dynamic_namespace_and_no_dedup`.
- **AGY_EXTERNAL_MCP_NAMESPACE_COLLISION**: `hook_bridge._is_host_tool` and `AgyACPSession._is_host_tool`
  require exact advertised host tool membership for `mcp__<ns>__<tool>` / `mcp_<ns>_<tool>`, require structured
  `call_mcp_tool` server==namespace, and exclude configured external MCP servers via
  `NIB_EXTERNAL_MCP_SERVERS` / `params.mcp_servers`. Regressions: audit/report/audit_docs namespace-collision
  cases in `test_hook_bridge.py::test_hook_bridge_allow_deny_host_tool_bypass_and_strict_post_tool_output` and
  `test_agy_stateless_adversarial.py::TestAgyStatelessForwarder_Adversarial::test_dynamic_namespace_and_no_dedup`.
- **AGY_CORRELATION_RAW_ARGUMENT_EQUIVALENCE**: `turn_gate_adapter.go` compares normalized operation
  fingerprints (`operationFingerprint` / `operationPathRole` / `acceptsCrossChannelAlias`) so relative/absolute
  `Path` and `Path`/`AbsolutePath` forms alias to one quota reservation while disjoint ranges, opposite-direction
  moves and v1 sessions stay independent. Regressions:
  `nib/session/slice250_agy_cross_channel_regression_test.go::TestGateController_AgyCrossChannelNormalizedArguments`
  (relative vs absolute `Path`, `Path` vs `AbsolutePath`, disjoint line ranges, opposite-direction moves under
  depleted quota, same-direction relative/absolute move aliasing) plus existing v1 and disjoint-range subtests.
- **AGY_MANAGED_HOOK_PHASE_DISPATCH** (NIT): `hook_bridge._dispatch_hook(payload, event=None)` receives the
  explicit managed phase selected in `main()` so payloads omitting an event marker dispatch by configured phase; covered by `test_hook_bridge_explicit_post_phase_dispatches_without_event_marker`.
