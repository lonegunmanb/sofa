"""Regression tests for Issue #98 Step 3 UTF-8, ACP loop, and bridge hardening."""

from __future__ import annotations

import asyncio
import json
import os
import sys
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import pytest
from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.acp_backend import (
    AgyACPBackend,
    AgyACPSession,
    _write_json_atomic,
)
from sofa_harness_agy.backend import (
    GoogleAntigravityBackend,
    GoogleAntigravitySession,
    SessionOpenParams,
    TurnOutcome,
    classify_exception,
)
from sofa_harness_agy.servicer import AgentHarnessServicer

_PACKAGE_ROOT = Path(__file__).resolve().parents[1] / "src" / "sofa_harness_agy"
_HOOK_BRIDGE_PATH = _PACKAGE_ROOT / "hook_bridge.py"
_MCP_BRIDGE_PATH = _PACKAGE_ROOT / "mcp_stdio_bridge.py"


def _make_params(**overrides) -> SessionOpenParams:
    defaults: dict[str, Any] = {
        "session_id": "sess-utf8",
        "resume_session_id": "",
        "model": "gemini-2.5-pro",
        "profile": "",
        "reasoning_effort": "",
        "system_prompt": "",
        "working_directory": "/workspace",
        "session_store_directory": "",
        "permission_mode": "default",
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
    defaults.update(overrides)
    return SessionOpenParams(**defaults)


class _RecordingCallbacks:
    def __init__(self) -> None:
        self.events: list[harness_pb2.SessionEvent] = []
        self.pre_calls: list[tuple[str, str, bytes]] = []

    async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
        self.events.append(event)

    async def invoke_host_tool(self, tool_call_id, tool_name, arguments_json):
        return harness_pb2.InvokeHostToolResponse(text_result_for_llm="ok")

    async def pre_tool_use(
        self,
        tool_call_id,
        tool_name,
        arguments_json,
        tool_category=harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        command_preview="",
    ):
        self.pre_calls.append((tool_call_id, tool_name, arguments_json))
        return harness_pb2.PreToolUseDecision(allow=True)

    async def post_tool_use(
        self,
        tool_call_id,
        tool_name,
        succeeded,
        error_message,
        command_preview="",
        exit_code=None,
    ) -> str:
        return ""


class _OneSessionBackend:
    def __init__(self, session) -> None:
        self.session = session

    async def open_session(self, params):
        return params.session_id or "sess-utf8", False, self.session


class _FixedOutcomeSession:
    def __init__(self, outcome: TurnOutcome) -> None:
        self.outcome = outcome

    async def run_turn(self, turn_id, prompt, callbacks):
        return self.outcome

    async def resume(self) -> None:
        return None

    async def read_mcp_resource(self, server_name, uri):
        return []

    async def close(self) -> None:
        return None


class _BlockingSession:
    def __init__(self) -> None:
        self.started = asyncio.Event()

    async def run_turn(self, turn_id, prompt, callbacks):
        self.started.set()
        await asyncio.sleep(60)

    async def resume(self) -> None:
        return None

    async def read_mcp_resource(self, server_name, uri):
        return []

    async def close(self) -> None:
        return None


def _start_frame(session_id: str, turn_id: str = "turn-1", prompt: str = "hello"):
    return harness_pb2.HostTurnFrame(
        start_turn=harness_pb2.StartTurnRequest(
            session_id=session_id,
            turn_id=turn_id,
            prompt=prompt,
        )
    )


async def _open_session(servicer: AgentHarnessServicer, session_id: str) -> None:
    response = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(session_id=session_id),
        None,
    )
    assert response.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED


async def _collect_turn(
    servicer: AgentHarnessServicer,
    session_id: str,
    turn_id: str = "turn-1",
) -> list[harness_pb2.PluginTurnFrame]:
    async def requests():
        yield _start_frame(session_id, turn_id=turn_id)

    frames: list[harness_pb2.PluginTurnFrame] = []
    async for frame in servicer.RunTurn(requests(), None):
        frames.append(frame)
    return frames


def _turn_result(frames: list[harness_pb2.PluginTurnFrame]) -> harness_pb2.TurnResult:
    results = [
        frame.turn_result
        for frame in frames
        if frame.WhichOneof("payload") == "turn_result"
    ]
    assert len(results) == 1
    return results[0]


def _clean_bridge_env(overrides: dict[str, str]) -> dict[str, str]:
    env = dict(os.environ)
    for key in (
        "SOFA_MCP_BRIDGE_PORT",
        "SOFA_HOOK_BRIDGE_PORT",
        "SOFA_MCP_BRIDGE_TOKEN",
        "SOFA_HOOK_BRIDGE_TOKEN",
        "SOFA_HOST_TOOL_NAMES",
        "SOFA_HOOK_BRIDGE_TIMEOUT",
    ):
        env.pop(key, None)
    env.update(overrides)
    return env


async def _run_process(
    script: Path,
    args: list[str],
    stdin_bytes: bytes,
    env: dict[str, str],
) -> tuple[int, bytes, bytes]:
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        str(script),
        *args,
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        env=env,
    )
    out, err = await asyncio.wait_for(proc.communicate(stdin_bytes), timeout=10.0)
    assert proc.returncode is not None
    return proc.returncode, out, err


def _pre_payload() -> str:
    return json.dumps(
        {
            "hookEventName": "PreToolUse",
            "conversationId": "conv-1",
            "toolCall": {
                "id": "tc-1",
                "name": "read_file",
                "args": {"Path": "README.md"},
            },
        }
    )


async def _one_shot_bridge_bytes(
    response_bytes: bytes,
) -> tuple[asyncio.AbstractServer, int]:
    async def _handle(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            await reader.readline()
            writer.write(response_bytes)
            await writer.drain()
        finally:
            writer.close()
            try:
                await writer.wait_closed()
            except OSError:
                pass

    server = await asyncio.start_server(_handle, "127.0.0.1", 0)
    port = server.sockets[0].getsockname()[1]
    return server, port


def test_utf8_guard_sanitizes_strings_and_json_bytes():
    from sofa_harness_agy.utf8_guard import dumps_utf8_bytes, sanitize_utf8

    assert sanitize_utf8("a\ud83db") == "a\ufffdb"
    raw = dumps_utf8_bytes({"nested": ["x\ud83d", {"k\ud83d": "v\ud83d"}]})
    assert b"\xef\xbf\xbd" in raw
    assert json.loads(raw.decode("utf-8")) == {
        "nested": ["x\ufffd", {"k\ufffd": "v\ufffd"}]
    }


def test_classify_exception_sanitizes_and_falls_back_safely():
    detail = classify_exception(RuntimeError("context window limit \ud83d"))
    assert detail.category == harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert "\ufffd" in detail.message

    class _HostileStringError(Exception):
        def __str__(self) -> str:
            raise UnicodeEncodeError("utf-8", "\ud83d", 0, 1, "bad")

    fallback = classify_exception(_HostileStringError())
    assert fallback.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert fallback.http_status_code == 0
    assert fallback.message.encode("ascii")


def test_write_json_atomic_sanitizes_lone_surrogates(tmp_path):
    target = tmp_path / "hooks.json"
    _write_json_atomic(target, {"value": "bad-\ud83d"})
    assert json.loads(target.read_text(encoding="utf-8")) == {"value": "bad-\ufffd"}


async def test_acp_session_update_sanitizes_events_and_arguments():
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(AgyACPBackend(), "sess-utf8", _make_params())
    session._callbacks = callbacks
    session._acp_session_id = "acp-1"
    session._turn_message_id = "msg-1"

    await session._handle_session_update(
        {
            "sessionId": "acp-1",
            "update": {
                "sessionUpdate": "agent_message_chunk",
                "messageId": "msg-\ud83d",
                "content": {"type": "text", "text": "hello-\ud83d"},
            },
        }
    )
    assert callbacks.events[-1].message_id == "msg-\ufffd"
    assert callbacks.events[-1].text == "hello-\ufffd"
    assert session._turn_text_parts == ["hello-\ufffd"]

    await session._handle_session_update(
        {
            "sessionId": "acp-1",
            "update": {
                "sessionUpdate": "tool_call",
                "toolCallId": "tc-\ud83d",
                "name": "read_file-\ud83d",
                "kind": "read",
                "rawInput": {"path": "\ud83d"},
            },
        }
    )
    tool_event = callbacks.events[-1]
    assert tool_event.tool_call_id == "tc-\ufffd"
    assert tool_event.tool_name == "read_file-\ufffd"
    assert json.loads(tool_event.arguments_json.decode("utf-8")) == {"path": "\ufffd"}

    await session._handle_session_update(
        {
            "sessionId": "acp-1",
            "update": {
                "sessionUpdate": "tool_call_update",
                "toolCallId": "tc-\ud83d",
                "status": "failed",
                "error": "failed-\ud83d",
            },
        }
    )
    assert callbacks.events[-1].error_message == "failed-\ufffd"


async def test_acp_pre_tool_encoding_failure_is_fail_closed():
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(AgyACPBackend(), "sess-utf8", _make_params())
    session._callbacks = callbacks

    decision = await session._compute_pre_tool_decision(
        "tc-bad",
        "read_file",
        {"unserializable": object()},
        "read",
    )
    assert decision["allow"] is False
    assert "sofa pre_tool_use error" in decision["reason"]


async def test_acp_stdout_loop_survives_malformed_session_update():
    session = AgyACPSession(AgyACPBackend(), "sess-utf8", _make_params())
    session._callbacks = _RecordingCallbacks()
    reader = asyncio.StreamReader()
    reader.feed_data(
        b'{"jsonrpc":"2.0","method":"session/update","params":123}\n'
        b'{"jsonrpc":"2.0","id":42,"result":{"ok":true}}\n'
    )
    reader.feed_eof()
    session._proc = SimpleNamespace(stdout=reader)
    pending = asyncio.get_running_loop().create_future()
    session._pending_rpcs[42] = pending

    await asyncio.wait_for(session._stdout_loop(), timeout=2.0)

    assert pending.done()
    assert pending.exception() is None
    assert pending.result() == {"jsonrpc": "2.0", "id": 42, "result": {"ok": True}}


async def test_google_antigravity_run_turn_sanitizes_events_and_outcome(monkeypatch):
    from google.antigravity import types as ag_types

    class _Thought:
        def __init__(self, text: str) -> None:
            self.text = text

    class _Text:
        def __init__(self, text: str) -> None:
            self.text = text

    class _ToolCall:
        def __init__(self) -> None:
            self.id = "tc-\ud83d"
            self.name = "read_file-\ud83d"
            self.args = {"path": "\ud83d"}

    class _ToolResult:
        def __init__(self) -> None:
            self.id = "tc-\ud83d"
            self.name = "read_file-\ud83d"
            self.error = "err-\ud83d"

    monkeypatch.setattr(ag_types, "Thought", _Thought)
    monkeypatch.setattr(ag_types, "Text", _Text)
    monkeypatch.setattr(ag_types, "ToolCall", _ToolCall)
    monkeypatch.setattr(ag_types, "ToolResult", _ToolResult)

    class _Response:
        def __init__(self) -> None:
            self.chunks = [
                _Thought("think-\ud83d"),
                _Text("answer-\ud83d"),
                _ToolCall(),
                _ToolResult(),
            ]
            self.usage_metadata = SimpleNamespace(
                prompt_token_count=1,
                candidates_token_count=2,
                thoughts_token_count=0,
                cached_content_token_count=0,
            )

        async def cancel(self) -> None:
            return None

    class _Agent:
        async def chat(self, prompt):
            return _Response()

    callbacks = _RecordingCallbacks()
    session = GoogleAntigravitySession(
        GoogleAntigravityBackend(),
        _make_params(model="gemini-\ud83d"),
    )
    session._agent = _Agent()

    outcome = await session.run_turn("turn-1", "prompt", callbacks)

    assert callbacks.events[0].text == "think-\ufffd"
    assert callbacks.events[1].text == "answer-\ufffd"
    assert callbacks.events[2].tool_name == "read_file-\ufffd"
    assert json.loads(callbacks.events[2].arguments_json.decode("utf-8")) == {
        "path": "\ufffd"
    }
    assert callbacks.events[3].error_message == "err-\ufffd"
    usage_events = [
        event
        for event in callbacks.events
        if event.kind == harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE
    ]
    assert usage_events[0].usage.model == "gemini-\ufffd"
    assert outcome.final_content == "answer-\ufffd"


async def test_run_turn_with_lone_surrogate_final_content_completes():
    session = _FixedOutcomeSession(
        TurnOutcome(assistant_message_id="msg-\ud83d", final_content="final-\ud83d")
    )
    servicer = AgentHarnessServicer(backend=_OneSessionBackend(session))
    await _open_session(servicer, "sess-surrogate")

    frames = await asyncio.wait_for(
        _collect_turn(servicer, "sess-surrogate"),
        timeout=2.0,
    )
    result = _turn_result(frames)
    assert result.assistant_message_id == "msg-\ufffd"
    assert result.final_content == "final-\ufffd"
    assert result.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED


async def test_abort_turn_finalizer_uses_synchronous_queue_and_emits_none(monkeypatch):
    session = _BlockingSession()
    servicer = AgentHarnessServicer(backend=_OneSessionBackend(session))
    await _open_session(servicer, "sess-abort")

    original_put = asyncio.Queue.put

    async def _cancelling_put(queue, item):
        if (
            isinstance(item, harness_pb2.PluginTurnFrame)
            and item.WhichOneof("payload") == "turn_result"
        ):
            raise asyncio.CancelledError()
        return await original_put(queue, item)

    monkeypatch.setattr(asyncio.Queue, "put", _cancelling_put)

    collector = asyncio.create_task(_collect_turn(servicer, "sess-abort", "turn-abort"))
    try:
        await asyncio.wait_for(session.started.wait(), timeout=1.0)
        abort = await servicer.AbortTurn(
            harness_pb2.AbortTurnRequest(session_id="sess-abort", turn_id="turn-abort"),
            None,
        )
        assert abort.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
        frames = await asyncio.wait_for(collector, timeout=1.0)
    finally:
        if not collector.done():
            collector.cancel()
            await asyncio.gather(collector, return_exceptions=True)

    result = _turn_result(frames)
    assert result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL


async def test_abort_turn_before_execution_starts_publishes_result_and_none():
    session = _BlockingSession()
    servicer = AgentHarnessServicer(backend=_OneSessionBackend(session))
    await _open_session(servicer, "sess-pre-start")

    collector = asyncio.create_task(
        _collect_turn(servicer, "sess-pre-start", "turn-pre-start")
    )
    try:
        await asyncio.sleep(0)
        turn = servicer._sessions["sess-pre-start"].active_turn
        assert turn is not None
        assert turn.turn_task is not None
        assert not turn.turn_task.done()
        assert not session.started.is_set()

        abort = await servicer.AbortTurn(
            harness_pb2.AbortTurnRequest(
                session_id="sess-pre-start", turn_id="turn-pre-start"
            ),
            None,
        )
        assert abort.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED

        frames = await asyncio.wait_for(collector, timeout=1.0)
    finally:
        if not collector.done():
            collector.cancel()
            await asyncio.gather(collector, return_exceptions=True)

    assert not session.started.is_set()
    assert turn.turn_task.cancelled()
    assert turn.outbound_queue.empty()
    assert servicer._sessions["sess-pre-start"].active_turn is None
    result = _turn_result(frames)
    assert result.turn_id == "turn-pre-start"
    assert result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL


async def test_hook_bridge_emits_ascii_fail_closed_json_under_non_utf8_stdout():
    response = {"allow": False, "reason": "blocked \ud83d café"}
    response_bytes = (json.dumps(response) + "\n").encode("utf-8")
    server, port = await _one_shot_bridge_bytes(response_bytes)
    try:
        env_variants = (
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
                "PYTHONIOENCODING": "cp1252",
                "LC_ALL": "C",
                "LANG": "C",
            },
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
                "LC_ALL": "C",
                "LANG": "C",
                "PYTHONUTF8": "0",
                "PYTHONCOERCECLOCALE": "0",
            },
        )
        for overrides in env_variants:
            rc, out, err = await _run_process(
                _HOOK_BRIDGE_PATH,
                [],
                _pre_payload().encode("utf-8"),
                _clean_bridge_env(overrides),
            )
            assert rc == 0, err
            ascii_text = out.decode("ascii")
            data = json.loads(ascii_text)
            assert data == {"decision": "deny", "reason": "blocked \ufffd café"}
    finally:
        server.close()
        await server.wait_closed()


async def test_hook_bridge_replaces_invalid_utf8_in_bridge_response_and_stdin():
    server, port = await _one_shot_bridge_bytes(
        b'{"allow":false,"reason":"bad \xff"}\n'
    )
    try:
        rc, out, err = await _run_process(
            _HOOK_BRIDGE_PATH,
            [],
            _pre_payload().encode("utf-8"),
            _clean_bridge_env(
                {
                    "SOFA_HOOK_BRIDGE_PORT": str(port),
                    "SOFA_MCP_BRIDGE_TOKEN": "tok",
                }
            ),
        )
    finally:
        server.close()
        await server.wait_closed()

    assert rc == 0, err
    assert json.loads(out.decode("ascii")) == {
        "decision": "deny",
        "reason": "bad \ufffd",
    }

    stdin_payload = (
        b'{"hookEventName":"PreToolUse","toolCall":{'
        b'"id":"tc-host","name":"mcp_sofa_sofa_checkpoint","args":{"x":"\xff"}}}\n'
    )
    rc, out, err = await _run_process(
        _HOOK_BRIDGE_PATH,
        [],
        stdin_payload,
        _clean_bridge_env({}),
    )
    assert rc == 0, err
    assert json.loads(out.decode("ascii")) == {"decision": "allow"}


async def test_mcp_stdio_bridge_survives_malformed_json_and_invalid_utf8():
    stdin_bytes = (
        b"{not valid json\n"
        b'{"jsonrpc":"2.0","id":2,"method":"ping","params":{"x":"\xff"}}\n'
        b'{"jsonrpc":"2.0","id":3,"method":"ping"}\n'
    )
    rc, out, err = await _run_process(
        _MCP_BRIDGE_PATH,
        ["--port", "1"],
        stdin_bytes,
        _clean_bridge_env({}),
    )

    assert rc == 0, err
    lines = [line for line in out.splitlines() if line.strip()]
    assert [json.loads(line.decode("utf-8")) for line in lines] == [
        {"jsonrpc": "2.0", "id": 2, "result": {}},
        {"jsonrpc": "2.0", "id": 3, "result": {}},
    ]
