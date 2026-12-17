"""TDD unit tests for AgyACPBackend (agy acp + MCP host tools) and dual-mode HybridBackend."""

from __future__ import annotations

import asyncio
import json
import os
import sys
from pathlib import Path
from typing import Any

import pytest
from google.antigravity import types as ag_types
from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.acp_backend import (
    AgyACPBackend,
    AgyACPSession,
    _DualObserverDecisionCache,
)
from sofa_harness_agy.backend import (
    GoogleAntigravityBackend,
    GoogleAntigravitySession,
    HybridBackend,
    SessionOpenParams,
    classify_agy_tool,
)


def _make_params(**overrides: Any) -> SessionOpenParams:
    base: dict[str, Any] = {
        "session_id": "sess-acp-1",
        "resume_session_id": "",
        "model": "gemini-4-carbon-medium",
        "profile": "",
        "reasoning_effort": "",
        "system_prompt": "Follow sofa QC rules strictly.",
        "working_directory": "",
        "session_store_directory": "",
        "permission_mode": "read_only",
        "harness_env": {},
        "harness_options": {},
        "host_tools": [],
        "available_tools_configured": False,
        "available_tools": [],
        "excluded_tools_configured": False,
        "excluded_tools": [],
        "skill_directories": [],
        "skills": [],
        "disabled_skills": [],
        "mcp_servers": [],
    }
    base.update(overrides)
    return SessionOpenParams(**base)


def test_sdk_key_mode_maps_reasoning_effort_to_thinking_level() -> None:
    backend = GoogleAntigravityBackend()
    params = _make_params(
        model="gemini-4-carbon",
        reasoning_effort="medium",
        permission_mode="approve_all",
        harness_env={"GEMINI_API_KEY": "gm-key-test"},
    )
    cfg = backend.build_agent_config(params, tool_callables=[], hooks=[])
    assert cfg.models is not None and len(cfg.models) >= 1
    text_target = next(m for m in cfg.models if m.name == "gemini-4-carbon")
    assert text_target.endpoint is not None
    assert text_target.endpoint.options is not None
    assert text_target.endpoint.options.thinking_level == ag_types.ThinkingLevel.MEDIUM


async def test_hybrid_backend_routes_between_acp_and_key_modes(monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[str] = []

    async def _fake_key_open(self: GoogleAntigravityBackend, params: SessionOpenParams):
        calls.append("key")
        return params.session_id, False, None  # type: ignore[return-value]

    async def _fake_acp_open(self: AgyACPBackend, params: SessionOpenParams):
        calls.append("acp")
        return params.session_id, False, None  # type: ignore[return-value]

    monkeypatch.setattr(GoogleAntigravityBackend, "open_session", _fake_key_open)
    monkeypatch.setattr(AgyACPBackend, "open_session", _fake_acp_open)

    hybrid = HybridBackend()

    # 1. Default auto without GEMINI_API_KEY -> acp mode
    await hybrid.open_session(_make_params(harness_env={}))
    # 2. Default auto with GEMINI_API_KEY -> key mode
    await hybrid.open_session(_make_params(harness_env={"GEMINI_API_KEY": "k1"}))
    # 3. Explicit options.mode = "acp" even with GEMINI_API_KEY -> acp mode
    await hybrid.open_session(
        _make_params(harness_env={"GEMINI_API_KEY": "k1"}, harness_options={"mode": "acp"})
    )
    # 4. Explicit options.mode = "key" -> key mode
    await hybrid.open_session(_make_params(harness_options={"mode": "key"}))

    assert calls == ["acp", "key", "acp", "key"]


def _write_mock_agy_script(script_path: Path) -> None:
    """Write a deterministic mock `agy` CLI implementing `agy acp` JSON-RPC + MCP client call."""
    script_path.write_text(
        '''import json, os, subprocess, sys

log_file = os.environ["MOCK_AGY_LOG"]
events = []
mcp_servers = []
session_id = "acp-conv-999"

def log(item):
    events.append(item)
    with open(log_file, "w", encoding="utf-8") as fh:
        json.dump(events, fh)

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\\n")
    sys.stdout.flush()

req_seq = 100
def ask_permission(sid, call_id, name, kind, raw_in):
    global req_seq
    req_seq += 1
    rid = req_seq
    send({
        "jsonrpc": "2.0",
        "id": rid,
        "method": "session/request_permission",
        "params": {
            "sessionId": sid,
            "toolCall": {
                "toolCallId": call_id,
                "title": f"Run {name}",
                "name": name,
                "kind": kind,
                "rawInput": raw_in,
            },
            "options": [
                {"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
                {"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
            ],
        },
    })
    while True:
        line = sys.stdin.readline()
        if not line:
            return "cancelled"
        msg = json.loads(line)
        if msg.get("method") == "session/cancel":
            log({"cancel": msg["params"]})
            return "cancelled"
        if msg.get("id") == rid:
            outcome = msg.get("result", {}).get("outcome", {})
            if outcome.get("outcome") == "selected":
                return outcome.get("optionId")
            return "cancelled"

def call_sofa_mcp(tool_name, arguments):
    srv = next(s for s in mcp_servers if s["name"] == "sofa")
    env = dict(os.environ)
    for item in srv.get("env", []):
        env[item["name"]] = item["value"]
    proc = subprocess.Popen(
        [srv["command"], *srv.get("args", [])],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        env=env,
    )
    def mcp_rpc(i, method, params):
        proc.stdin.write(json.dumps({"jsonrpc": "2.0", "id": i, "method": method, "params": params}) + "\\n")
        proc.stdin.flush()
        return json.loads(proc.stdout.readline())

    init_r = mcp_rpc(1, "initialize", {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "agy", "version": "1.0"}})
    proc.stdin.write(json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized", "params": {}}) + "\\n")
    proc.stdin.flush()
    tools_r = mcp_rpc(2, "tools/list", {})
    call_r = mcp_rpc(3, "tools/call", {"name": tool_name, "arguments": arguments})
    proc.terminate()
    return tools_r, call_r

for raw in sys.stdin:
    msg = json.loads(raw)
    method = msg.get("method")
    mid = msg.get("id")
    params = msg.get("params") or {}
    log({"method": method, "params": params, "argv": sys.argv[1:]})

    if method == "initialize":
        send({
            "jsonrpc": "2.0",
            "id": mid,
            "result": {
                "protocolVersion": 1,
                "agentCapabilities": {
                    "loadSession": True,
                    "sessionCapabilities": {"resume": {}, "close": {}, "additionalDirectories": {}},
                    "_meta": {"antigravity": {"systemPrompt": {"append": True}}},
                },
            },
        })
    elif method == "session/new":
        mcp_servers = params.get("mcpServers", [])
        send({
            "jsonrpc": "2.0",
            "id": mid,
            "result": {
                "sessionId": session_id,
                "models": {
                    "availableModels": [
                        {"modelId": "gemini-4-carbon-medium", "name": "Gemini 4 Carbon (Medium)"},
                        {"modelId": "gemini-4-carbon-high", "name": "Gemini 4 Carbon (High)"},
                    ],
                    "currentModelId": "gemini-4-carbon-high",
                },
                "configOptions": [
                    {"id": "model", "options": [{"value": "gemini-4-carbon", "name": "Gemini 4 Carbon"}]},
                    {"id": "thought_level", "options": [{"value": "medium", "name": "Medium"}]},
                ],
            },
        })
    elif method == "session/resume":
        mcp_servers = params.get("mcpServers", [])
        session_id = params["sessionId"]
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
    elif method in ("session/set_model", "session/set_config_option", "session/close"):
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
    elif method == "session/prompt":
        # Write >128KB to stderr to verify the ACP client drains stderr continuously without OS pipe deadlock.
        sys.stderr.write(("AGY_STDERR_BURST_" * 200) + "\\n")
        for _ in range(40):
            sys.stderr.write(("D" * 4096) + "\\n")
        sys.stderr.flush()
        prompt_text = params["prompt"][0]["text"]
        if prompt_text == "WAIT_FOR_CANCEL":
            # Block on permission until cancelled
            dec = ask_permission(session_id, "tc-hang", "read_file", "read", {"Path": "a.go"})
            send({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "cancelled" if dec == "cancelled" else "end_turn"}})
            continue

        # 1. Thought + text delta
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "agent_thought_chunk", "content": {"type": "text", "text": "Auditing diff..."}}}})
        # 2. Attempt mutating write_file (must be rejected in read_only!)
        w_dec = ask_permission(session_id, "tc-write-1", "write_file", "edit", {"Path": "x.go"})
        log({"write_decision": w_dec})
        # 3. Allowed read_file tool call (goes through pre_tool_use + post_tool_use)
        r_dec = ask_permission(session_id, "tc-read-1", "read_file", "read", {"Path": "README.md"})
        log({"read_decision": r_dec})
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "tool_call", "toolCallId": "tc-read-1", "title": "Read README", "name": "read_file", "kind": "read", "status": "in_progress", "rawInput": {"Path": "README.md"}}}})
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "tool_call_update", "toolCallId": "tc-read-1", "status": "completed"}}})
        # 4. Invoke sofa host tool `sofa_qc_submit_verdict` over the stdio MCP server!
        tools_r, call_r = call_sofa_mcp("sofa_qc_submit_verdict", {"decision": "pass", "summary": "All clean"})
        log({"mcp_tools": tools_r, "mcp_call": call_r})
        # 5. Final text + usage + prompt result
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "agent_message_chunk", "messageId": "m-1", "content": {"type": "text", "text": "QC Audit passed."}}}})
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "usage_update", "used": 120, "size": 100000}}})
        send({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}})
''',
        encoding="utf-8",
    )


async def test_agy_acp_backend_end_to_end_qc_tools_hooks_resume_and_cancel(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    mock_script = tmp_path / "mock_agy.py"
    log_path = tmp_path / "agy_log.json"
    work_dir = tmp_path / "workspace"
    store_dir = tmp_path / "session-store"
    monkeypatch.setenv("HOME", str(tmp_path / "isolated-home"))
    monkeypatch.delenv("SOFA_ISOLATED_HOME", raising=False)
    work_dir.mkdir()
    store_dir.mkdir()
    _write_mock_agy_script(mock_script)
    monkeypatch.setenv("MOCK_AGY_LOG", str(log_path))

    emitted: list[harness_pb2.SessionEvent] = []
    pre_calls: list[tuple[str, str]] = []
    post_calls: list[tuple[str, str, bool]] = []
    host_calls: list[tuple[str, dict[str, Any]]] = []
    hang_entered = asyncio.Event()
    hang_release = asyncio.Event()

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            emitted.append(event)

        async def invoke_host_tool(
            self, tool_call_id: str, tool_name: str, arguments_json: bytes
        ) -> harness_pb2.InvokeHostToolResponse:
            host_calls.append((tool_name, json.loads(arguments_json.decode("utf-8"))))
            return harness_pb2.InvokeHostToolResponse(
                tool_call_id=tool_call_id,
                result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
                text_result_for_llm="verdict recorded",
            )

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append((tool_call_id, tool_name))
            if tool_call_id == "tc-hang":
                hang_entered.set()
                await hang_release.wait()
            return harness_pb2.PreToolUseDecision(hook_call_id="h1", allow=True)

        async def post_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            succeeded: bool,
            error_message: str,
            command_preview: str = "",
            exit_code: int | None = None,
        ) -> str:
            post_calls.append((tool_call_id, tool_name, succeeded))
            return ""

    backend = AgyACPBackend()
    open_params = _make_params(
        session_id="sofa-sess-qc-1",
        model="gemini-4-carbon",
        reasoning_effort="medium",
        working_directory=str(work_dir),
        session_store_directory=str(store_dir),
        permission_mode="read_only",
        harness_options={
            "cli_path": sys.executable,
            "cli_args": [str(mock_script)],
        },
        host_tools=[
            harness_pb2.HostToolSpec(
                name="sofa_qc_submit_verdict",
                description="Submit QC verdict",
                parameters_json_schema=b'{"type":"object","properties":{"decision":{"type":"string"}}}',
            )
        ],
    )

    sid, resumed, sess = await backend.open_session(open_params)
    assert sid == "sofa-sess-qc-1"
    assert resumed is False

    cb = _Callbacks()
    outcome = await sess.run_turn("turn-1", "Audit this slice", cb)
    assert outcome.final_content == "QC Audit passed."

    # Verify host tool was invoked via MCP stdio bridge without double-intercepting pre/post hooks!
    assert host_calls == [("sofa_qc_submit_verdict", {"decision": "pass", "summary": "All clean"})]
    assert ("tc-read-1", "read_file") in pre_calls
    assert ("tc-read-1", "read_file", True) in post_calls
    assert all(name != "write_file" for _, name in pre_calls), "read_only mode must block write_file before pre_tool_use"

    logged = json.loads(log_path.read_text(encoding="utf-8"))
    set_model_calls = [e for e in logged if e.get("method") == "session/set_model"]
    assert set_model_calls and set_model_calls[0]["params"]["modelId"] == "gemini-4-carbon-medium"
    assert any(e.get("write_decision") == "reject-once" for e in logged)
    assert any(e.get("read_decision") == "allow-once" for e in logged)

    await sess.close()

    # Cross-process resume via persisted .acp.json in session_store_directory:
    backend2 = AgyACPBackend()
    resume_params = _make_params(
        session_id="sofa-sess-qc-1",
        resume_session_id="sofa-sess-qc-1",
        model="gemini-4-carbon-medium",
        working_directory=str(work_dir),
        session_store_directory=str(store_dir),
        permission_mode="read_only",
        harness_options={
            "cli_path": sys.executable,
            "cli_args": [str(mock_script)],
        },
    )
    sid2, resumed2, sess2 = await backend2.open_session(resume_params)
    assert sid2 == "sofa-sess-qc-1"
    assert resumed2 is True

    # Test cancellation (abort_turn -> session/cancel)
    turn_task = asyncio.create_task(sess2.run_turn("turn-cancel", "WAIT_FOR_CANCEL", cb))
    await asyncio.wait_for(hang_entered.wait(), timeout=3.0)
    await sess2.abort_turn()
    hang_release.set()
    await turn_task
    await sess2.close()

    logged2 = json.loads(log_path.read_text(encoding="utf-8"))
    assert any(e.get("method") == "session/resume" and e["params"]["sessionId"] == "acp-conv-999" for e in logged2)
    assert any(e.get("method") == "session/cancel" or "cancel" in e for e in logged2)


def test_classify_agy_tool_and_command_preview() -> None:
    assert classify_agy_tool("read_file", {"Path": "x"}, "read") == (
        harness_pb2.TOOL_CATEGORY_READ,
        "",
    )
    assert classify_agy_tool("view_file", {}, "")[0] == harness_pb2.TOOL_CATEGORY_READ
    assert classify_agy_tool("grep_search", {}, "")[0] == harness_pb2.TOOL_CATEGORY_READ
    assert classify_agy_tool("find_by_name", {}, "")[0] == harness_pb2.TOOL_CATEGORY_READ
    assert classify_agy_tool("list_dir", {}, "")[0] == harness_pb2.TOOL_CATEGORY_READ
    assert classify_agy_tool("write_file", {"Path": "x"}, "")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("edit_file", {"Path": "x"}, "")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("create_file", {}, "")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("delete_file", {}, "")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("custom", {}, "edit")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("custom", {}, "delete")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("custom", {}, "move")[0] == harness_pb2.TOOL_CATEGORY_WRITE
    assert classify_agy_tool("run_command", {"CommandLine": "go test ./..."}, "execute") == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "go test ./...",
    )
    assert classify_agy_tool("bash", {"command": "ls -la"}, "") == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "ls -la",
    )
    assert classify_agy_tool("sh", {"command": "pwd"}, "") == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "pwd",
    )
    assert classify_agy_tool("custom", {"command": "echo hi"}, "execute") == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "echo hi",
    )
    assert classify_agy_tool("unknown_tool", {}, "") == (
        harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        "",
    )


def test_classify_agy_tool_complete_sets_kinds_and_default_api_prefix() -> None:
    write_names = (
        "write_to_file",
        "replace_file_content",
        "multi_replace_file_content",
        "client_create_file",
        "edit_notebook",
        "notebook_edit",
        "delete_directory",
        "move",
    )
    for name in write_names:
        assert classify_agy_tool(name, {}, "")[0] == harness_pb2.TOOL_CATEGORY_WRITE
        assert (
            classify_agy_tool(f"default_api:{name}", {}, "")[0]
            == harness_pb2.TOOL_CATEGORY_WRITE
        )

    read_names = (
        "list_directory",
        "search_directory",
        "find_file",
        "view_file_outline",
        "view_code_item",
        "view_content_chunk",
        "command_status",
        "read_terminal",
        "read_notebook",
        "read_url_content",
        "search_web",
        "list_resources",
        "read_resource",
        "tool_search",
        "skill_lookup",
    )
    for name in read_names:
        assert classify_agy_tool(name, {}, "")[0] == harness_pb2.TOOL_CATEGORY_READ
        assert (
            classify_agy_tool(f"default_api:{name}", {}, "")[0]
            == harness_pb2.TOOL_CATEGORY_READ
        )

    exec_names = (
        "send_command_input",
        "shell_exec",
        "execute_notebook",
        "notebook_execution",
    )
    for name in exec_names:
        assert classify_agy_tool(name, {"command": "echo hi"}, "") == (
            harness_pb2.TOOL_CATEGORY_EXEC,
            "echo hi",
        )
        assert classify_agy_tool(
            f"default_api:{name}", {"CommandLine": "ls -la"}, ""
        ) == (harness_pb2.TOOL_CATEGORY_EXEC, "ls -la")

    for kind in ("read", "search", "fetch"):
        assert (
            classify_agy_tool("unknown_kind_tool", {}, kind)[0]
            == harness_pb2.TOOL_CATEGORY_READ
        )
    assert classify_agy_tool("default_api:unknown_kind_tool", {}, "edit")[0] == (
        harness_pb2.TOOL_CATEGORY_WRITE
    )
    assert classify_agy_tool("default_api:unknown_kind_tool", {}, "execute") == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "",
    )


def test_compute_agy_context_pressure_caps_1m_and_respects_explicit_overrides() -> None:
    from sofa_harness_agy.acp_backend import compute_agy_context_pressure

    params = _make_params()
    capped = compute_agy_context_pressure({"used": 409600, "size": 1048576}, params)
    assert capped is not None
    assert capped.known is True
    assert capped.current_context_tokens == 409600
    assert capped.reported_window_tokens == 1048576
    assert capped.effective_auto_compact_limit == 512000
    assert capped.fill_ratio == pytest.approx(0.80)

    compact = compute_agy_context_pressure(
        {"used": 350000, "size": 1048576},
        _make_params(auto_compact_token_limit=700000),
    )
    assert compact is not None
    assert compact.effective_auto_compact_limit == 700000

    window = compute_agy_context_pressure(
        {"used": 400000, "size": 1048576},
        _make_params(context_window_tokens=800000),
    )
    assert window is not None
    assert window.effective_auto_compact_limit == 800000
    assert window.reported_window_tokens == 800000

    from_options = compute_agy_context_pressure(
        {"used": 300000, "size": 1048576},
        _make_params(harness_options={"context_window": 600000}),
    )
    assert from_options is not None
    assert from_options.effective_auto_compact_limit == 600000

    small = compute_agy_context_pressure(
        {"used": 40000, "size": 200000},
        _make_params(),
    )
    assert small is not None
    assert small.effective_auto_compact_limit == 200000
    assert small.fill_ratio == pytest.approx(0.20)

    unknown = compute_agy_context_pressure({"used": 100, "size": 0}, _make_params())
    assert unknown is not None
    assert unknown.known is False
    assert unknown.current_context_tokens == 100


async def test_acp_usage_update_caps_1m_at_512k_and_filters_other_session_id() -> None:
    emitted: list[harness_pb2.SessionEvent] = []

    class _CollectCallbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            emitted.append(event)

    params = _make_params(permission_mode="approve_all")
    sess = AgyACPSession(AgyACPBackend(), "sess-usage", params)
    sess._acp_session_id = "main-conv"
    sess._callbacks = _CollectCallbacks()  # type: ignore[assignment]

    await sess._handle_session_update(
        {
            "sessionId": "main-conv",
            "update": {"sessionUpdate": "usage_update", "used": 409600, "size": 1048576},
        }
    )
    pressure_events = [
        e for e in emitted if e.kind == harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE
    ]
    assert len(pressure_events) == 1
    cp = pressure_events[0].context_pressure
    assert cp.known is True
    assert cp.current_context_tokens == 409600
    assert cp.reported_window_tokens == 1048576
    assert cp.effective_auto_compact_limit == 512000
    assert cp.fill_ratio == pytest.approx(0.80)

    emitted.clear()
    await sess._handle_session_update(
        {
            "sessionId": "sub-conv-2",
            "update": {"sessionUpdate": "usage_update", "used": 12000, "size": 1048576},
        }
    )
    assert [
        e for e in emitted if e.kind == harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE
    ] == []

    emitted.clear()
    await sess._handle_session_update(
        {
            "sessionId": "main-conv",
            "update": {
                "sessionUpdate": "usage_update",
                "used": 12000,
                "size": 1048576,
                "conversationId": "sub-conv-2",
            },
        }
    )
    assert [
        e for e in emitted if e.kind == harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE
    ] == []


async def test_permission_request_forwards_tool_category_and_command_preview(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    params = _make_params(permission_mode="approve_all")
    sess = AgyACPSession(AgyACPBackend(), "sess-cat", params)
    sess._acp_session_id = "main-conv"
    seen: list[tuple[str, int, str]] = []

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            return None

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            seen.append((tool_name, tool_category, command_preview))
            return harness_pb2.PreToolUseDecision(hook_call_id="h", allow=True)

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    sent: list[dict[str, Any]] = []

    async def _send(payload: dict[str, Any]) -> None:
        sent.append(payload)

    monkeypatch.setattr(sess, "_send_json", _send)
    await sess._handle_permission_request(
        7,
        {
            "toolCall": {
                "toolCallId": "tc-run",
                "name": "run_command",
                "kind": "execute",
                "rawInput": {"CommandLine": "go test ./..."},
            },
            "options": [
                {"optionId": "allow-once", "kind": "allow_once"},
                {"optionId": "reject-once", "kind": "reject_once"},
            ],
        },
    )
    assert seen == [("run_command", harness_pb2.TOOL_CATEGORY_EXEC, "go test ./...")]
    assert sent[0]["result"]["outcome"]["optionId"] == "allow-once"


async def test_parallel_tool_calls_single_deny_does_not_abort_turn(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    params = _make_params(permission_mode="approve_all")
    sess = AgyACPSession(AgyACPBackend(), "sess-parallel", params)
    sess._acp_session_id = "main-conv"
    seen: list[tuple[str, str]] = []

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            return None

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            seen.append((tool_call_id, tool_name))
            await asyncio.sleep(0.01)
            if tool_call_id == "tc-read-deny":
                return harness_pb2.PreToolUseDecision(
                    hook_call_id="h-read",
                    allow=False,
                    deny_reason="read quota exhausted",
                )
            return harness_pb2.PreToolUseDecision(hook_call_id="h-edit", allow=True)

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    aborts = 0

    async def _abort() -> None:
        nonlocal aborts
        aborts += 1

    monkeypatch.setattr(sess, "abort_turn", _abort)
    sent: list[dict[str, Any]] = []

    async def _send(payload: dict[str, Any]) -> None:
        sent.append(payload)

    monkeypatch.setattr(sess, "_send_json", _send)
    options = [
        {"optionId": "allow-once", "kind": "allow_once"},
        {"optionId": "reject-once", "kind": "reject_once"},
    ]
    read_params = {
        "toolCall": {
            "toolCallId": "tc-read-deny",
            "name": "read_file",
            "kind": "read",
            "rawInput": {"Path": "a.go"},
        },
        "options": options,
    }
    edit_params = {
        "toolCall": {
            "toolCallId": "tc-edit-allow",
            "name": "edit_file",
            "kind": "edit",
            "rawInput": {"Path": "b.go"},
        },
        "options": options,
    }
    await asyncio.gather(
        sess._handle_permission_request(11, read_params),
        sess._handle_permission_request(12, edit_params),
    )
    outcomes = {frame["id"]: frame["result"]["outcome"]["optionId"] for frame in sent}
    assert outcomes == {11: "reject-once", 12: "allow-once"}
    assert aborts == 0
    assert sorted(seen) == sorted(
        [("tc-read-deny", "read_file"), ("tc-edit-allow", "edit_file")]
    )


async def test_managed_hooks_installed_only_in_isolated_home(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from sofa_harness_agy import acp_backend
    from sofa_harness_agy.acp_backend import install_managed_hooks, is_isolated_home_env

    isolated_home = tmp_path / "iso-home"
    work_dir = tmp_path / "workspace"
    isolated_home.mkdir()
    work_dir.mkdir()
    monkeypatch.setattr(acp_backend, "_container_markers_present", lambda: True)
    assert is_isolated_home_env({"HOME": str(isolated_home)}) is True

    paths = install_managed_hooks(
        {"HOME": str(isolated_home)},
        working_directory=str(work_dir),
        python_executable=sys.executable,
    )
    expected = [
        isolated_home / ".gemini" / "antigravity" / "hooks.json",
        isolated_home / ".gemini" / "config" / "hooks.json",
    ]
    assert sorted(paths) == sorted(expected)
    for hook_path in expected:
        assert hook_path.is_file()
        data = json.loads(hook_path.read_text(encoding="utf-8"))
        managed = data["sofa-managed-gate"]
        assert managed["enabled"] is True
        for event in ("PreToolUse", "PostToolUse"):
            assert managed[event][0]["matcher"] == "*"
            hook = managed[event][0]["hooks"][0]
            assert hook["type"] == "command"
            assert "sofa_harness_agy.hook_bridge" in hook["command"]
    assert not (work_dir / ".agents" / "hooks.json").exists()
    assert not list(work_dir.rglob("*"))

    # Refuse to write hooks into a HOME located inside the git workspace.
    inside_paths = install_managed_hooks(
        {"HOME": str(work_dir)},
        working_directory=str(work_dir),
        python_executable=sys.executable,
    )
    assert inside_paths == []
    assert not (work_dir / ".gemini").exists()

    # Host-mode detection is false when no container marker/env isolation exists.
    monkeypatch.setattr(acp_backend, "_container_markers_present", lambda: False)
    assert is_isolated_home_env({"HOME": str(isolated_home)}) is False
    assert is_isolated_home_env({"HOME": "/tmp/sofa-home"}) is True
    assert is_isolated_home_env({"HOME": "/home/operator", "SOFA_ISOLATED_HOME": "1"}) is True


async def _bridge_request(port: int, payload: dict[str, Any]) -> dict[str, Any]:
    reader, writer = await asyncio.open_connection("127.0.0.1", port)
    try:
        writer.write((json.dumps(payload) + "\n").encode("utf-8"))
        await writer.drain()
        line = await reader.readline()
        return json.loads(line.decode("utf-8"))
    finally:
        writer.close()
        try:
            await writer.wait_closed()
        except OSError:
            pass


async def test_acp_managed_hooks_dual_stack_dedup(monkeypatch: pytest.MonkeyPatch) -> None:
    params = _make_params(permission_mode="approve_all")
    sess = AgyACPSession(AgyACPBackend(), "sess-dedup", params)
    sess._acp_session_id = "main-conv"
    pre_calls: list[str] = []
    post_calls: list[str] = []

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            return None

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append(tool_call_id)
            return harness_pb2.PreToolUseDecision(
                hook_call_id="h",
                allow=False,
                deny_reason="denied once",
            )

        async def post_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            succeeded: bool,
            error_message: str,
            command_preview: str = "",
            exit_code: int | None = None,
        ) -> str:
            post_calls.append(tool_call_id)
            return "tail context"

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    await sess._start_host_tool_bridge()
    try:
        assert sess._bridge_server is not None
        resp = await _bridge_request(
            sess._bridge_port,
            {
                "token": sess._bridge_token,
                "op": "pre_tool_use",
                "tool_call_id": "tc-dedup-1",
                "tool_name": "read_file",
                "arguments": {"Path": "a.go"},
                "tool_kind": "read",
            },
        )
        assert resp["allow"] is False
        assert resp["reason"] == "denied once"

        sent: list[dict[str, Any]] = []

        async def _send(payload: dict[str, Any]) -> None:
            sent.append(payload)

        monkeypatch.setattr(sess, "_send_json", _send)
        await sess._handle_permission_request(
            1,
            {
                "toolCall": {
                    "toolCallId": "tc-dedup-1",
                    "name": "read_file",
                    "kind": "read",
                    "rawInput": {"Path": "a.go"},
                },
                "options": [
                    {"optionId": "allow-once", "kind": "allow_once"},
                    {"optionId": "reject-once", "kind": "reject_once"},
                ],
            },
        )
        assert sent[0]["result"]["outcome"]["optionId"] == "reject-once"
        assert pre_calls == ["tc-dedup-1"]

        presp = await _bridge_request(
            sess._bridge_port,
            {
                "token": sess._bridge_token,
                "op": "post_tool_use",
                "tool_call_id": "tc-dedup-1",
                "tool_name": "read_file",
                "succeeded": True,
                "error_message": "",
                "command_preview": "",
            },
        )
        assert presp["additional_context"] == "tail context"
        await sess._handle_session_update(
            {
                "sessionId": "main-conv",
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": "tc-dedup-1",
                    "name": "read_file",
                    "status": "completed",
                },
            }
        )
        assert post_calls == ["tc-dedup-1"]
    finally:
        sess._bridge_server.close()
        await sess._bridge_server.wait_closed()


async def test_acp_managed_hooks_signature_dedup_with_different_ids(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    params = _make_params(permission_mode="approve_all")
    sess = AgyACPSession(AgyACPBackend(), "sess-sig-dedup", params)
    sess._acp_session_id = "main-conv"
    pre_calls: list[str] = []

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            return None

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append(tool_call_id)
            return harness_pb2.PreToolUseDecision(hook_call_id="h", allow=True)

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    await sess._start_host_tool_bridge()
    sent: list[dict[str, Any]] = []

    async def _send(payload: dict[str, Any]) -> None:
        sent.append(payload)

    monkeypatch.setattr(sess, "_send_json", _send)
    options = [
        {"optionId": "allow-once", "kind": "allow_once"},
        {"optionId": "reject-once", "kind": "reject_once"},
    ]
    try:
        resp = await _bridge_request(
            sess._bridge_port,
            {
                "token": sess._bridge_token,
                "op": "pre_tool_use",
                "tool_call_id": "hook-diff-1",
                "tool_name": "read_file",
                "arguments": {"Path": "a.go"},
                "tool_kind": "read",
            },
        )
        assert resp["allow"] is True

        await sess._handle_permission_request(
            1,
            {
                "toolCall": {
                    "toolCallId": "acp-diff-1",
                    "name": "read_file",
                    "kind": "read",
                    "rawInput": {"Path": "a.go"},
                },
                "options": options,
            },
        )
        assert sent[0]["result"]["outcome"]["optionId"] == "allow-once"
        assert pre_calls == ["hook-diff-1"]

        # A separate identical later invocation must still consume host quota.
        await sess._handle_permission_request(
            2,
            {
                "toolCall": {
                    "toolCallId": "acp-diff-2",
                    "name": "read_file",
                    "kind": "read",
                    "rawInput": {"Path": "a.go"},
                },
                "options": options,
            },
        )
        assert len(pre_calls) == 2
    finally:
        sess._bridge_server.close()
        await sess._bridge_server.wait_closed()


def _write_minimal_mock_agy(script_path: Path) -> None:
    script_path.write_text(
        '''import json, os, sys
log_path = sys.argv[1]
with open(log_path, "w", encoding="utf-8") as fh:
    json.dump({
        k: os.environ.get(k, "")
        for k in [
            "HOME",
            "AGY_CLI_AUTO_COMPACT_OVERRIDE",
            "SOFA_MCP_BRIDGE_PORT",
            "SOFA_MCP_BRIDGE_TOKEN",
        ]
    }, fh)
sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"protocolVersion": 1, "agentCapabilities": {}}}) + "\\n")
sys.stdout.flush()
session_id = "acp-minimal-1"
for raw in sys.stdin:
    msg = json.loads(raw)
    method = msg.get("method")
    mid = msg.get("id")
    if method == "session/new":
        res = {"sessionId": session_id}
    else:
        res = {}
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": mid, "result": res}) + "\\n")
    sys.stdout.flush()
''',
        encoding="utf-8",
    )


async def test_acp_start_injects_window_override_bridge_env_and_hooks(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from sofa_harness_agy import acp_backend

    monkeypatch.setattr(acp_backend, "_container_markers_present", lambda: True)
    isolated_home = tmp_path / "iso-home"
    work_dir = tmp_path / "workspace"
    isolated_home.mkdir()
    work_dir.mkdir()
    env_log = tmp_path / "env.json"
    mock_script = tmp_path / "mock_agy_minimal.py"
    _write_minimal_mock_agy(mock_script)

    backend = AgyACPBackend()
    params = _make_params(
        session_id="sess-start-env",
        permission_mode="approve_all",
        working_directory=str(work_dir),
        context_window_tokens=900000,
        auto_compact_token_limit=700000,
        harness_env={"HOME": str(isolated_home)},
        harness_options={"cli_path": sys.executable, "cli_args": [str(mock_script), str(env_log)]},
    )
    sid, resumed, sess = await backend.open_session(params)
    try:
        assert sid == "sess-start-env"
        assert resumed is False
        logged = json.loads(env_log.read_text(encoding="utf-8"))
        assert logged["HOME"] == str(isolated_home)
        assert logged["AGY_CLI_AUTO_COMPACT_OVERRIDE"] == "700000"
        assert logged["SOFA_MCP_BRIDGE_PORT"]
        assert logged["SOFA_MCP_BRIDGE_TOKEN"]
        assert (
            isolated_home / ".gemini" / "antigravity" / "hooks.json"
        ).is_file()
        assert (isolated_home / ".gemini" / "config" / "hooks.json").is_file()
        assert not (work_dir / ".agents").exists()
    finally:
        await sess.close()


async def test_acp_host_mode_start_never_touches_gemini_home(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from sofa_harness_agy import acp_backend

    monkeypatch.setattr(acp_backend, "_container_markers_present", lambda: False)
    monkeypatch.setenv("HOME", str(tmp_path / "host-home"))
    monkeypatch.delenv("SOFA_ISOLATED_HOME", raising=False)
    host_home = tmp_path / "host-home"
    work_dir = tmp_path / "workspace"
    host_home.mkdir()
    work_dir.mkdir()
    env_log = tmp_path / "env.json"
    mock_script = tmp_path / "mock_agy_host_mode.py"
    _write_minimal_mock_agy(mock_script)

    backend = AgyACPBackend()
    params = _make_params(
        session_id="sess-host-mode",
        permission_mode="approve_all",
        working_directory=str(work_dir),
        harness_options={"cli_path": sys.executable, "cli_args": [str(mock_script), str(env_log)]},
    )
    sid, resumed, sess = await backend.open_session(params)
    try:
        assert sid == "sess-host-mode"
        assert resumed is False
        assert getattr(sess, "_managed_hooks_active", None) is False
        assert not (host_home / ".gemini").exists()
        assert not (work_dir / ".agents").exists()
        logged = json.loads(env_log.read_text(encoding="utf-8"))
        assert logged["HOME"] == str(host_home)
    finally:
        await sess.close()


def test_normalized_tool_signature_strips_default_api_and_file_uri_paths() -> None:
    sig_a = AgyACPSession._normalized_tool_signature(
        "default_api:write_to_file",
        {"Path": "file:///workspace/src/a.py", "Content": "file:///literal-content"},
    )
    sig_b = AgyACPSession._normalized_tool_signature(
        "write_to_file",
        {"Path": "/workspace/src/a.py", "Content": "file:///literal-content"},
    )
    assert sig_a == sig_b
    assert sig_a.startswith("write_to_file\x00")

    nested_a = AgyACPSession._normalized_tool_signature(
        "move",
        {
            "Files": [
                {
                    "Source": "file:///workspace/a.py",
                    "Destination": "file:///workspace/b.py",
                }
            ]
        },
    )
    nested_b = AgyACPSession._normalized_tool_signature(
        "move",
        {
            "Files": [
                {
                    "Source": "/workspace/a.py",
                    "Destination": "/workspace/b.py",
                }
            ]
        },
    )
    assert nested_a == nested_b


async def test_dual_observer_decision_cache_three_sources_and_completion_eviction() -> None:
    cache = _DualObserverDecisionCache()
    calls: list[str] = []

    async def factory() -> dict[str, Any]:
        calls.append("called")
        return {"allow": True, "n": len(calls)}

    first = await cache.resolve("hook-1", "sig", "hook", factory)
    second = await cache.resolve("acp-1", "sig", "acp_perm", factory)
    assert first is second and len(calls) == 1
    # Two claimed sources must not evict from _by_signature yet.
    assert len(cache._by_signature["sig"]) == 1

    # Same-source repeat is a distinct invocation and must re-enter the host gate.
    second_invocation = await cache.resolve("hook-2", "sig", "hook", factory)
    assert len(calls) == 2 and second_invocation is not first

    # The third distinct source claims the original entry, which evicts it from _by_signature.
    third = await cache.resolve("acp-1", "sig", "acp_update", factory)
    assert third is first and len(calls) == 2
    assert all(entry is not first for entry in cache._by_signature.get("sig", ()))

    # Completion evicts the entry from both indexes (including aliases).
    cache.evict("acp-1", "sig")
    assert "acp-1" not in cache._by_id
    assert "hook-1" not in cache._by_id
    cache.evict("hook-2", "sig")
    assert "sig" not in cache._by_signature
    assert "hook-2" not in cache._by_id

    # Unhooked external MCP tool: only acp_update + acp_perm claim; entry stays until completion,
    # and a second invocation still calls the host gate (fail-closed).
    ext_calls: list[int] = []

    async def ext_factory() -> int:
        ext_calls.append(len(ext_calls) + 1)
        return len(ext_calls)

    ext1 = await cache.resolve("m1", "msig", "acp_update", ext_factory)
    ext2 = await cache.resolve("m2", "msig", "acp_perm", ext_factory)
    assert ext1 == ext2 == 1
    assert len(cache._by_signature["msig"]) == 1
    ext3 = await cache.resolve("m3", "msig", "acp_perm", ext_factory)
    assert ext3 == 2 and len(ext_calls) == 2


async def test_read_only_blocks_mutating_tools_and_never_poisons_pre_cache(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    params = _make_params(permission_mode="read_only")
    sess = AgyACPSession(AgyACPBackend(), "sess-ro", params)
    sess._acp_session_id = "main-conv"
    pre_calls: list[str] = []

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            return None

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append(tool_name)
            return harness_pb2.PreToolUseDecision(hook_call_id="h", allow=True)

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    await sess._start_host_tool_bridge()
    sent: list[dict[str, Any]] = []

    async def _send(payload: dict[str, Any]) -> None:
        sent.append(payload)

    monkeypatch.setattr(sess, "_send_json", _send)
    options = [
        {"optionId": "allow-once", "kind": "allow_once"},
        {"optionId": "reject-once", "kind": "reject_once"},
    ]
    mutating_tools = (
        "write_to_file",
        "replace_file_content",
        "multi_replace_file_content",
        "client_create_file",
        "edit_notebook",
        "notebook_edit",
        "delete_directory",
        "move",
        "send_command_input",
        "shell_exec",
        "execute_notebook",
        "notebook_execution",
    )
    try:
        for idx, tool_name in enumerate(mutating_tools, start=1):
            hook_resp = await _bridge_request(
                sess._bridge_port,
                {
                    "token": sess._bridge_token,
                    "op": "pre_tool_use",
                    "tool_call_id": f"hook-ro-{idx}",
                    "tool_name": f"default_api:{tool_name}",
                    "arguments": {"Path": "file:///workspace/a.py"},
                    "tool_kind": "",
                },
            )
            assert hook_resp["allow"] is False
            assert "read-only" in hook_resp["reason"]

            await sess._handle_permission_request(
                100 + idx,
                {
                    "toolCall": {
                        "toolCallId": f"acp-ro-{idx}",
                        "name": tool_name,
                        "kind": "",
                        "rawInput": {"Path": "/workspace/a.py"},
                    },
                    "options": options,
                },
            )
            assert sent[-1]["result"]["outcome"]["optionId"] == "reject-once"

            # A brand-new identical invocation must still be denied, never served by a cached allow.
            await sess._handle_permission_request(
                200 + idx,
                {
                    "toolCall": {
                        "toolCallId": f"acp-ro-dup-{idx}",
                        "name": tool_name,
                        "kind": "",
                        "rawInput": {"Path": "/workspace/a.py"},
                    },
                    "options": options,
                },
            )
            assert sent[-1]["result"]["outcome"]["optionId"] == "reject-once"

        assert pre_calls == []
        cached_entries = list(sess._pre_cache._by_id.values())
        for entries in sess._pre_cache._by_signature.values():
            cached_entries.extend(entries)
        assert cached_entries
        for entry in cached_entries:
            assert entry.task.done()
            assert entry.task.result()["allow"] is False
    finally:
        sess._bridge_server.close()
        await sess._bridge_server.wait_closed()


async def test_tool_call_update_completion_evicts_dual_observer_entries(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    params = _make_params(permission_mode="approve_all")
    sess = AgyACPSession(AgyACPBackend(), "sess-evict", params)
    sess._acp_session_id = "main-conv"
    pre_calls: list[str] = []

    class _Callbacks:
        async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
            return None

        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append(tool_call_id)
            return harness_pb2.PreToolUseDecision(hook_call_id="h", allow=True)

        async def post_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            succeeded: bool,
            error_message: str,
            command_preview: str = "",
            exit_code: int | None = None,
        ) -> str:
            return ""

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    sent: list[dict[str, Any]] = []

    async def _send(payload: dict[str, Any]) -> None:
        sent.append(payload)

    monkeypatch.setattr(sess, "_send_json", _send)
    await sess._handle_session_update(
        {
            "sessionId": "main-conv",
            "update": {
                "sessionUpdate": "tool_call",
                "toolCallId": "tc-ev-1",
                "name": "read_file",
                "kind": "read",
                "rawInput": {"Path": "file:///workspace/a.go"},
            },
        }
    )
    assert pre_calls == ["tc-ev-1"]
    await sess._handle_permission_request(
        1,
        {
            "toolCall": {
                "toolCallId": "tc-ev-1",
                "name": "read_file",
                "kind": "read",
                "rawInput": {"Path": "/workspace/a.go"},
            },
            "options": [
                {"optionId": "allow-once", "kind": "allow_once"},
                {"optionId": "reject-once", "kind": "reject_once"},
            ],
        },
    )
    assert sent[-1]["result"]["outcome"]["optionId"] == "allow-once"
    assert pre_calls == ["tc-ev-1"]

    await sess._handle_session_update(
        {
            "sessionId": "main-conv",
            "update": {
                "sessionUpdate": "tool_call_update",
                "toolCallId": "tc-ev-1",
                "name": "read_file",
                "status": "completed",
            },
        }
    )
    assert "tc-ev-1" not in sess._pre_cache._by_id
    assert "tc-ev-1" not in sess._post_cache._by_id
    assert sess._pre_cache._by_signature == {}
    assert sess._post_cache._by_signature == {}

    # Next identical invocation must re-enter the host gate.
    await sess._handle_session_update(
        {
            "sessionId": "main-conv",
            "update": {
                "sessionUpdate": "tool_call",
                "toolCallId": "tc-ev-2",
                "name": "read_file",
                "kind": "read",
                "rawInput": {"Path": "/workspace/a.go"},
            },
        }
    )
    assert pre_calls == ["tc-ev-1", "tc-ev-2"]


async def test_sdk_key_mode_correlates_fallback_call_id_and_command_preview() -> None:
    backend = GoogleAntigravityBackend()
    params = _make_params(
        model="gemini-4-carbon",
        permission_mode="approve_all",
        harness_env={"GEMINI_API_KEY": "gm-key-test"},
    )
    sess = GoogleAntigravitySession(backend, params)
    pre_calls: list[tuple[str, str, int, str]] = []
    post_calls: list[tuple[str, str, bool, str]] = []

    class _Callbacks:
        async def pre_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            arguments_json: bytes,
            tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            command_preview: str = "",
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append((tool_call_id, tool_name, tool_category, command_preview))
            return harness_pb2.PreToolUseDecision(hook_call_id="h", allow=True)

        async def post_tool_use(
            self,
            tool_call_id: str,
            tool_name: str,
            succeeded: bool,
            error_message: str,
            command_preview: str = "",
            exit_code: int | None = None,
        ) -> str:
            post_calls.append((tool_call_id, tool_name, succeeded, command_preview))
            return ""

    sess._callbacks = _Callbacks()  # type: ignore[assignment]
    hooks = sess._build_hooks()
    pre_hook, post_hook = hooks[0], hooks[1]

    await pre_hook(
        ag_types.ToolCall(name="run_command", args={"CommandLine": "go test ./..."}, id=None)
    )
    await post_hook(ag_types.ToolResult(name="run_command", id=None, result="ok"))

    assert len(pre_calls) == 1
    assert len(post_calls) == 1
    assert pre_calls[0][0] == post_calls[0][0]
    assert pre_calls[0][2] == harness_pb2.TOOL_CATEGORY_EXEC
    assert pre_calls[0][3] == "go test ./..."
    assert post_calls[0][3] == "go test ./..."
