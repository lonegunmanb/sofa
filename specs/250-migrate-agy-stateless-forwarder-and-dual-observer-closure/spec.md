# Feature Specification: Slice 250 — Migrate `sofa-harness-agy` to Stateless Forwarder & Dual-Observer Closure

**Status**: In Progress
**Parent**: `docs/stage14/250-migrate-agy-stateless-forwarder-and-dual-observer-closure.md`

## Summary

Migrate `plugins/sofa-harness-agy` to the `nib.harness.v2` stateless-forwarder protocol on the standalone
`nib-harness-sdk` Python package. Delete the duplicated plugin-local handshake/proto tree and the
`_DualObserverDecisionCache`, remove every `"sofa"`/`mcp_sofa_`/`SOFA_HARNESS_PLUGIN` hardcode, and
register the full AGY `BuiltinTools` manifest.

## Requirements

1. **SDK adoption**: depend on `nib-harness-sdk` (path source `../../nib/sdk/python`), import
   `harness_pb2`/`harness_pb2_grpc` from `nib_harness_sdk`, delete
   `src/sofa_harness_agy/handshake.py`, `tests/test_handshake.py`,
   `src/sofa_harness_agy/proto/sofa/harness/v1/{harness_pb2.py,harness_pb2_grpc.py}` (and proto tree),
   and remove `"src/sofa_harness_agy/proto"` from `pyproject.toml` `pythonpath`.
2. **Bridge subprocess imports**: `acp_backend.py::_pythonpath_for_bridge` explicitly forwards the
   `nib_harness_sdk` package path (plus `pkg_src`) to external `hook_bridge.py` / `mcp_stdio_bridge.py`
   subprocesses so they import reliably standalone and packaged.
3. **Dynamic host-tool namespace**: replace `mcp_sofa_` / `server == "sofa"` / `SOFA_HOST_TOOL_NAMES`
   hardcoding in `hook_bridge.py`, `mcp_stdio_bridge.py`, `acp_backend.py`, `backend.py` with
   `OpenSessionRequest.host_tool_namespace` (via `HostToolNamespace`) passed through environment to
   bridge scripts. Rename `SOFA_MCP_BRIDGE_PORT/TOKEN`, `SOFA_HOOK_BRIDGE_*`, `_MANAGED_HOOK_NAME`
   where needed to neutral/NIB-prefixed identifiers.
4. **Delete `_DualObserverDecisionCache`** and all associated local caches/ledgers:
   `_DualObserverDecisionCache`, `_DecisionEntry`, `_OBSERVER_SOURCES`, `_MUTATING_TOOL_NAMES`,
   `_MUTATING_TOOL_KINDS`, `_PATH_ARG_KEYS`, `_normalized_tool_signature`,
   `_remember_tool_metadata`, `_pre_cache`/`_post_cache`, `_tool_names_by_id`, `_tool_previews_by_id`,
   `_tool_inputs_by_id`, `_tool_kinds_by_id`, `_is_sofa_mcp_tool`, `_compute_pre_tool_decision`
   local read-only blacklist. AGY plugin becomes a stateless forwarder: every observation is
   forwarded to the host `TurnGate`; the host owns read-only gating and reconciliation.
5. **Channels & AsyncPipeQueue**:
   - `hook_bridge.py` observations use `channel = OBSERVATION_CHANNEL_HOOK`; `PostToolUse` stdout is
     strictly `{}` (no unknown fields, no blind result overwrite).
   - ACP `session/request_permission` uses `channel = OBSERVATION_CHANNEL_PERMISSION`.
   - ACP `session/update` tool observations route through `AsyncPipeQueue` with
     `channel = OBSERVATION_CHANNEL_STREAM` to `AsyncTurnForwarder`.
6. **Manifest & capabilities**: register full AGY `BuiltinTools` manifest (all
   `expects_stream_start = False` to avoid race with external hook subprocess; `supports_post_tool_context = False`),
   `protocol_version = 2`, `supports_session_fork = False`, `deny_feedback_mode` inline when isolated home else blind,
   supported provider types empty, preserve fork rejection `UNSUPPORTED_CAPABILITY` 422, external provider rejection 400,
   context-window/skills/HybridBackend/fake_scripted behavior.
7. **No `"sofa"` hardcoding / stateless rules**: pass `tool_call_id = ""` when native ID absent (never forge
   `tc-*`/`hook-tc-*` IDs); no in-flight tool ledgers; no local read-only blacklists. Never modify real
   `~/.gemini` under `sandbox.runtime == "host"`.

## Shared Gatekeeper Hygiene Scope Note (QC-011)

This scope extension for `nib/session/turn_gate_adapter.go` and its regression test
`nib/session/slice250_agy_cross_channel_regression_test.go` was explicitly approved by the human operator.

Deleting the plugin-local `_DualObserverDecisionCache` exposes AGY's same physical invocation through two
host observations with different native IDs (`HOOK` and `PERMISSION`). The superordinate design's §4.2
Tier-2 cross-channel pairing contract requires the host `TurnGate` to correlate this shape; otherwise one
read charges quota twice and the permission path is rejected. The minimal `nib/session/turn_gate_adapter.go`
change is therefore baseline TurnGate gatekeeper hygiene required by this slice, not an unrelated feature:

- It is capability-fenced to `ProtocolVersion >= 2` (v2 stateless forwarders); legacy v1 sessions never alias.
- It only aliases observations from **different** observation channels, never same-channel distinct calls.
- Cross-channel alias compares a normalized operation fingerprint that preserves each recognized path argument's directional role (`Source` and `Destination` stay distinct), collapses only true path aliases of one role (`Path`/`AbsolutePath` and generic path keys into the `path` role), normalizes relative/absolute values against the session workDir, and retains other material arguments (such as line range). Opposite-direction moves therefore cannot alias, and disjoint line-range reads of one file cannot alias. `TestGateController_AgyCrossChannelNormalizedArguments` covers same-direction relative/absolute read and move controls plus opposite-direction move independence.
- Disjoint line ranges reserve independently; same-arguments cross-channel observations share one reservation;
  a separate same-arguments physical invocation is charged independently (`TestGateController_AgyCrossChannelNativeIDCorrelation`),
  and a legacy `ProtocolVersion = 1` session reserves distinct native IDs independently.

## ACP Lifecycle Status Contract (QC-010)

ACP `tool_call` status `pending` (or omitted) means not started and must not emit
`TOOL_EXECUTION_START` or route an advisory STREAM pre-tool observation. `TOOL_EXECUTION_START` is emitted
only for `in_progress`, including a `tool_call_update` transition to `in_progress`, independently of an
advisory STREAM denial.

## ACP Delta Metadata Contract (QC-012, QC-013)

ACP `tool_call_update` carries only changed fields; omitted `name`/`kind`/`rawInput` preserve the prior
`tool_call` values. `AgyACPSession` retains only that protocol-level translation metadata keyed by
`toolCallId` (never an admission-decision cache) so sparse status-only updates such as
`{toolCallId, status: "in_progress"}` emit STREAM observations and `TOOL_EXECUTION_START`/`COMPLETE` with the
original tool identity and arguments. Programmatic `name` and display `title` are stored separately: a
title-only delta (or a delta that nulls/omits `name`) never replaces a previously reported programmatic name;
`title` is only a fallback when no programmatic name has been reported. Metadata is forgotten on terminal
`completed`/`failed` and cleared at turn start.

## Acceptance

- `grep -r "mcp_sofa_\|SOFA_HARNESS_PLUGIN" plugins/sofa-harness-agy/src` → 0 matches.
- `python -m sofa_harness_agy.hook_bridge` standalone subprocess import → zero `ModuleNotFoundError`.
- `cd plugins/sofa-harness-agy && uv run pytest` green.
- `nib harness verify --skip-llm-chaos` (via plugin integration `verify.RunVerify`) green.
- `go run ./scripts/check-go-quality.go` green; `go test -race -count=1 ./internal/worker/runner` green.
- Never touch `plugins/sofa-harness-codex/` or `plugins/sofa-harness-copilot/`.

## Parallel Sibling Isolation

Forbidden to modify `plugins/sofa-harness-codex/` and `plugins/sofa-harness-copilot/`.


## ACP Permission Metadata Resolution Contract (AGY_PERMISSION_DELTA_METADATA)

`session/request_permission` may reference a previously announced `tool_call` by `toolCallId` only. The plugin
resolves it through the same protocol-only `_merged_acp_tool_call` delta metadata store used for `session/update`
before host-tool classification or forwarding, retaining the native `toolCallId`, merged programmatic `name`,
`kind`, and `rawInput` arguments. Metadata remains protocol translation state only, never an admission cache.

## External MCP Namespace Isolation Contract (AGY_EXTERNAL_MCP_NAMESPACE_COLLISION)

Host-tool classification requires exact advertised host-tool membership (`NIB_HOST_TOOL_NAMES` / `host_tools`)
or structured `call_mcp_tool` server identity, and excludes configured external MCP servers
(`NIB_EXTERNAL_MCP_SERVERS` / `params.mcp_servers`). The single-underscore prefix `mcp_<namespace>_` alone never
makes a tool host-owned in either the managed hook subprocess or the ACP permission gate.

## Cross-Channel Normalized Argument Equivalence Contract (AGY_CORRELATION_RAW_ARGUMENT_EQUIVALENCE)

For `ProtocolVersion >= 2` sessions, cross-channel correlation (HOOK vs PERMISSION/STREAM) matches a normalized
operation fingerprint: recognized path argument keys are canonicalized to one path subject with relative/absolute
forms normalized against the session workDir, while all other material arguments (including line ranges) are
retained. Same-channel distinct calls, distinct material arguments, and legacy v1 sessions never alias.
