# Tasks: Slice 250 — AGY Stateless Forwarder Migration

## Phase 1 — SDK & Packaging
- [x] T001 Update `plugins/sofa-harness-agy/pyproject.toml` (add nib-harness-sdk dep + uv source; pythonpath = ["src"]).
- [x] T002 Delete `src/sofa_harness_agy/handshake.py`, `src/sofa_harness_agy/proto/**`, `tests/test_handshake.py`; check/update `scripts/build_linux_bundle.py` and regenerate `uv.lock`.
- [x] T003 Migrate `__main__.py` to `nib_harness_sdk` handshake/server helpers.

## Phase 2 — SDK imports & manifest
- [x] T004 Serialize `classify_agy_tool` categories into full `BuiltinTool` manifest (all expects_stream_start=False).
- [x] T005 Migrate `servicer.py` to `BaseHarnessServicer` + `build_capabilities(protocol_version=2, supports_session_fork=False, supports_post_tool_context=False, deny_feedback_mode=...)` + `AsyncTurnForwarder` + `AsyncPipeQueue`; add leading/idle FlushRequest handling; preserve fork 422, provider 400, skills, classify_exception, HybridBackend/fake_scripted.

## Phase 3 — Stateless forwarder backend/ACP
- [x] T006 Delete `_DualObserverDecisionCache` and all local cache/signature/mutating-tool blacklist machinery in `acp_backend.py`; remove fabricated IDs (`tc-hook-*`, `tc-{uuid}`) across `backend.py`/`acp_backend.py`.
- [x] T007 Wire dynamic `HostToolNamespace` through `SessionOpenParams`, ACP MCP server config, bridge env, `hook_bridge.py`, and `mcp_stdio_bridge.py`; rename `"sofa"` MCP server + env var names; fix `_pythonpath_for_bridge` to include `nib_harness_sdk` path.
- [x] T008 Route observations by channel: hook_bridge HOOK, ACP permission PERMISSION, ACP session/update STREAM through `AsyncPipeQueue`; PostToolUse hook output strictly `{}`.

## Phase 4 — Tests & Verification
- [x] T009 Update existing agy tests to v2 imports/assertions; delete cache-specific tests.
- [x] T010 Add consolidated `TestAgyStatelessForwarder_Adversarial` matrix (dynamic namespace no-sofa-swallow, standalone hook_bridge subprocess import/{} output, dual-channel no-cache fail-closed, nil/malformed hooks, host-mode never touches ~/.gemini, capability manifest, leading/idle flush).
- [x] T011 Update `internal/worker/runner/agy_plugin_integration_test.go` to v2 + add `TestAgyPluginBundlePassesNibHarnessVerify` (verify.RunVerify).
- [x] T012 Validate: `uv run pytest`, grep zero `mcp_sofa_`/`SOFA_HARNESS_PLUGIN`, standalone `python -m sofa_harness_agy.hook_bridge`, `go test -race -count=1 ./internal/worker/runner`, `go run ./scripts/check-go-quality.go`.
- [x] T013 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` (exact file:line callers) and `## Rerun & Compat Tests` (exact TestXxx names).

## Phase 5 — QC Round 1 Repairs
- [x] QC-001 Unique transport correlation IDs for concurrent host-tool invocations (`backend.py:702`, `acp_backend.py:894`) with out-of-order reply regression.
- [x] QC-002 Host cross-channel native-ID correlation in `nib/session/turn_gate_adapter.go` (`preCorrelationSlotsLocked`/`acceptsCrossChannelAlias`) preserving same-channel distinct calls; production `GateController` quota regression (`TestGateController_AgyCrossChannelNativeIDCorrelation`).
- [x] QC-003 Remove bare namespace host-tool classification in `hook_bridge.py` and `acp_backend.py`; require MCP-qualified/advertised host tools; namespace-collision regressions.
- [x] QC-004 Emit ACP STREAM `TOOL_EXECUTION_START`/`TOOL_EXECUTION_COMPLETE` independently of advisory STREAM pre-tool decision; denied-STREAM lifecycle regression.
- [x] QC-005 Require explicit isolation evidence (`SOFA_ISOLATED_HOME=1` or dedicated `HOME=/tmp/sofa-home`) rather than container marker alone; container-marker + persistent HOME no-mutation regression.
- [x] QC-006 Complete AGY builtin manifest (`generate_image`, `run_workflow`, `finish`, `invoke_subagent`, `schedule`) with provider `BuiltinTools` enum cross-check regression.
- [x] QC-007 Explicit pre/post phase on distinct managed hook commands before stdin parsing; >4 MiB PostToolUse strict `{}` regression.
- [x] QC-009 Remove trailing blank line at EOF in `tests/test_acp_backend.py`.

## Phase 6 — QC Round 2 Repairs
- [x] QC-010 Gate ACP `TOOL_EXECUTION_START` on ACP `status == "in_progress"` (including `tool_call_update` transitions), keep advisory STREAM deny independent; pending→permission-rejected→failed emits no START regression.
- [x] QC-011 Restrict `turn_gate_adapter.go` cross-channel alias to identical canonical arguments hash; capability-fence alias to `ProtocolVersion >= 2`; add disjoint line-range (HOOK 1–15 vs PERMISSION 41–55, budget 2) independent-reservation regression and legacy v1 no-alias regression; document shared-gatekeeper scope justification in `spec.md`/`plan.md`.
- [x] QC-012 Preserve ACP tool-call delta metadata (`name`/`kind`/`rawInput` keyed by `toolCallId`) in `AgyACPSession` so sparse status-only `tool_call_update` transitions emit `read_file` identity/arguments in STREAM observations and START/COMPLETE events; forget on terminal status and clear at turn start; add sparse status-only lifecycle/rejected regressions in `test_agy_stateless_adversarial.py` and update `test_acp_backend.py` post-call expectation.
- [x] QC-013 Store ACP `name` and display `title` separately in `AgyACPSession` metadata so title-only or null-`name` `tool_call_update` deltas preserve the known programmatic tool name and original arguments; use `title` only as fallback when no programmatic name exists; add `test_title_delta_preserves_programmatic_name` regression covering `in_progress` and terminal title deltas plus fallback.


## Phase 7 — QC Round 3 Repairs (Negotiation Round 1)
- [x] AGY_PERMISSION_DELTA_METADATA: resolve `session/request_permission` toolCall via `_merged_acp_tool_call`, retaining native ID and merged name/kind/args; add `test_sparse_permission_request_resolves_announced_metadata` and adversarial sparse permission case.
- [x] AGY_EXTERNAL_MCP_NAMESPACE_COLLISION: remove prefix-only host ownership; require advertised host-tool membership + structured server identity and exclude external `mcp_servers` in hook_bridge and ACP; add audit_docs collision regressions and update namespace-only fixtures.
- [x] AGY_CORRELATION_RAW_ARGUMENT_EQUIVALENCE: normalize recognized path keys/relative vs absolute forms in `turn_gate_adapter.go` operation fingerprint while retaining material args/ranges and v2/v1 fence; add `TestGateController_AgyCrossChannelNormalizedArguments` regressions.
- [x] AGY_MANAGED_HOOK_PHASE_DISPATCH (NIT): pass explicit managed phase to `_dispatch_hook`; live-bridge regression `test_hook_bridge_explicit_post_phase_dispatches_without_event_marker` covers omission of event marker/result.

## Phase 8 — QC Round 2 Repair (Negotiation Round 2)
- [x] AGY_CORRELATION_MOVE_DIRECTION_LOST: preserve directional path argument roles in `operationFingerprint` while normalizing values and collapsing only true aliases of one role (`Path`/`AbsolutePath`); add `TestGateController_AgyCrossChannelNormalizedArguments` subtests `opposite-direction moves remain distinct under depleted quota` and `same-direction relative and absolute move paths share one reservation` paired with the read controls.
