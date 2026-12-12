"""TDD unit tests for AgyACPBackend (agy acp + MCP host tools) and dual-mode HybridBackend."""

from __future__ import annotations

import asyncio
import json
import sys
from pathlib import Path
from typing import Any

import pytest
from google.antigravity import types as ag_types
from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.acp_backend import AgyACPBackend
from sofa_harness_agy.backend import (
    GoogleAntigravityBackend,
    HybridBackend,
    SessionOpenParams,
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
            self, tool_call_id: str, tool_name: str, arguments_json: bytes
        ) -> harness_pb2.PreToolUseDecision:
            pre_calls.append((tool_call_id, tool_name))
            if tool_call_id == "tc-hang":
                hang_entered.set()
                await hang_release.wait()
            return harness_pb2.PreToolUseDecision(hook_call_id="h1", allow=True)

        async def post_tool_use(
            self, tool_call_id: str, tool_name: str, succeeded: bool, error_message: str
        ) -> None:
            post_calls.append((tool_call_id, tool_name, succeeded))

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
