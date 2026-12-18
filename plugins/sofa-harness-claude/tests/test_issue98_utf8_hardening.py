"""Regression tests for Issue #98 Step 3 UTF-8 and turn-finalizer hardening."""

from __future__ import annotations

import asyncio
import json
from types import SimpleNamespace

import pytest
from conftest import open_params
from sofa.harness.v1 import harness_pb2

from sofa_harness_claude.backend import TurnOutcome, classify_exception
from sofa_harness_claude.scrub import Scrubber
from sofa_harness_claude.sdk_backend import (
    TOOL_ARGUMENTS_JSON_MAX_BYTES,
    ClaudeAgentSession,
    _event,
    _tool_event,
)
from sofa_harness_claude.servicer import AgentHarnessServicer


def _start_frame(session_id: str, turn_id: str = "turn-1", prompt: str = "hello"):
    return harness_pb2.HostTurnFrame(
        start_turn=harness_pb2.StartTurnRequest(
            session_id=session_id,
            turn_id=turn_id,
            prompt=prompt,
        )
    )


def _claude_session() -> ClaudeAgentSession:
    runtime = SimpleNamespace(host_tool_names={}, bridge=None)
    return ClaudeAgentSession(
        "sess-utf8",
        open_params(session_id="sess-utf8"),
        runtime,
        scrubber=Scrubber(),
    )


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


def test_classify_exception_context_limit_sanitizes_and_falls_back_safely():
    context_error = classify_exception(RuntimeError("context length exceeded"))
    assert context_error.category == harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert context_error.http_status_code == 400

    surrogate_error = classify_exception(RuntimeError("context limit \ud83d"))
    assert surrogate_error.category == harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert "\ufffd" in surrogate_error.message

    class _HostileStringError(Exception):
        def __str__(self) -> str:
            raise RuntimeError("stringification exploded")

    fallback = classify_exception(_HostileStringError())
    assert fallback.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert fallback.http_status_code == 0
    assert fallback.message.encode("ascii")


def test_scrubber_sanitizes_lone_surrogates():
    scrubber = Scrubber()
    assert scrubber.scrub("prefix-\ud83d-suffix") == "prefix-\ufffd-suffix"


def test_sdk_event_helpers_sanitize_lone_surrogates():
    event = _event(
        harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
        message_id="msg-\ud83d",
        text="text-\ud83d",
    )
    assert event.message_id == "msg-\ufffd"
    assert event.text == "text-\ufffd"

    tool_event = _tool_event(
        harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
        tool_call_id="call-\ud83d",
        tool_name="Bash-\ud83d",
        text="output-\ud83d",
        error_message="error-\ud83d",
    )
    assert tool_event.tool_call_id == "call-\ufffd"
    assert tool_event.tool_name == "Bash-\ufffd"
    assert tool_event.text == "output-\ufffd"
    assert tool_event.error_message == "error-\ufffd"


def test_arguments_json_sanitizes_lone_surrogates_in_normal_branch():
    session = _claude_session()
    raw = session._arguments_json({"path": "dir/\ud83d/file.py"}, "read file")
    parsed = json.loads(raw.decode("utf-8"))
    assert parsed == {"path": "dir/\ufffd/file.py"}


def test_arguments_json_sanitizes_lone_surrogates_in_truncated_branch():
    session = _claude_session()
    huge = "x" * (TOOL_ARGUMENTS_JSON_MAX_BYTES + 64)
    raw = session._arguments_json({"huge": huge}, "summary-\ud83d")
    parsed = json.loads(raw.decode("utf-8"))
    assert parsed == {"summary": "summary-\ufffd", "truncated": True}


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


async def test_finalizer_degrades_to_ascii_internal_result_when_put_nowait_fails(monkeypatch):
    session = _FixedOutcomeSession(
        TurnOutcome(assistant_message_id="msg-ok", final_content="ok")
    )
    servicer = AgentHarnessServicer(backend=_OneSessionBackend(session))
    await _open_session(servicer, "sess-fallback")

    original_put_nowait = asyncio.Queue.put_nowait
    failed_once = False

    def _fail_first_result(queue, item):
        nonlocal failed_once
        if (
            not failed_once
            and isinstance(item, harness_pb2.PluginTurnFrame)
            and item.WhichOneof("payload") == "turn_result"
        ):
            failed_once = True
            raise RuntimeError("simulated finalizer failure")
        return original_put_nowait(queue, item)

    monkeypatch.setattr(asyncio.Queue, "put_nowait", _fail_first_result)

    frames = await asyncio.wait_for(
        _collect_turn(servicer, "sess-fallback"),
        timeout=2.0,
    )
    result = _turn_result(frames)
    assert result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert result.error.message.encode("ascii")
