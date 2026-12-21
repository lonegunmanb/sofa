"""Issue #146: TurnForwarder choke-point scrubs all outbound SessionEvents."""

from __future__ import annotations

import json

import pytest
from conftest import open_params, provider_config
from nib_harness_sdk import harness_pb2
from nib_harness_sdk.forwarder import AsyncTurnForwarder

from sofa_harness_claude.auth import resolve_auth
from sofa_harness_claude.backend import ScriptedFakeBackend
from sofa_harness_claude.scrub import REDACTED, Scrubber
from sofa_harness_claude.sdk_backend import (
    TOOL_ARGUMENT_SUMMARY_MAX_CHARS,
    TOOL_RESULT_SUMMARY_MAX_CHARS,
    ClaudeAgentSession,
    build_claude_runtime,
)
from sofa_harness_claude.servicer import (
    MAX_EVENT_FIELD_BYTES,
    AgentHarnessServicer,
    _ForwarderTurnCallbacks,
)

SECRET = "sk-ant-issue146-chokepoint-secret-123456"


def _scrubber() -> Scrubber:
    scrubber = Scrubber()
    scrubber.register(SECRET)
    return scrubber


async def _run_scripted_turn(
    servicer: AgentHarnessServicer,
    backend: ScriptedFakeBackend,
    events: list[harness_pb2.SessionEvent],
):
    resp = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(session_id="sess-146"), None
    )
    assert resp.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    backend.sessions[0].prompt_events.extend(events)

    async def requests():
        yield harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(
                session_id="sess-146", turn_id="turn-146", prompt="go"
            )
        )

    frames = [frame async for frame in servicer.RunTurn(requests(), None)]
    return [frame.event for frame in frames if frame.WhichOneof("payload") == "event"]


@pytest.mark.asyncio
async def test_issue146_claude_forwarder_scrubs_json_payloads_value_only():
    scrubber = _scrubber()
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend, scrubber=scrubber)
    args = json.dumps({"token": SECRET, "safe": "keep"}).encode()
    result = json.dumps({"output": SECRET, "count": 2}).encode()
    raw = json.dumps({"sdk": {"secret": SECRET}, "ok": True}).encode()
    events = [
        harness_pb2.SessionEvent(
            event_id="args",
            kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
            tool_call_id="tc-1",
            tool_name="tool",
            arguments_json=args,
        ),
        harness_pb2.SessionEvent(
            event_id="result",
            kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
            tool_call_id="tc-1",
            tool_name="tool",
            result_json=result,
        ),
        harness_pb2.SessionEvent(
            event_id="raw",
            kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE,
            raw_sdk_event_json=raw,
        ),
    ]
    out = await _run_scripted_turn(servicer, backend, events)
    by_id = {event.event_id: event for event in out}
    args_out = json.loads(by_id["args"].arguments_json)
    assert args_out["token"] == REDACTED
    assert args_out["safe"] == "keep"
    result_out = json.loads(by_id["result"].result_json)
    assert result_out["output"] == REDACTED
    assert result_out["count"] == 2
    raw_out = json.loads(by_id["raw"].raw_sdk_event_json)
    assert raw_out["sdk"]["secret"] == REDACTED
    assert raw_out["ok"] is True


@pytest.mark.asyncio
async def test_issue146_claude_forwarder_scrubs_before_truncation():
    scrubber = _scrubber()
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend, scrubber=scrubber)
    long_text = "x" * (MAX_EVENT_FIELD_BYTES - 5) + SECRET + " tail"
    events = [
        harness_pb2.SessionEvent(
            event_id="warn",
            kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
            text=long_text,
            error_message=long_text,
        )
    ]
    out = await _run_scripted_turn(servicer, backend, events)
    warning = next(event for event in out if event.event_id == "warn")
    for value in (warning.text, warning.error_message):
        assert len(value) <= MAX_EVENT_FIELD_BYTES
        assert SECRET not in value
        assert SECRET[:8] not in value


class _RecordingFrameWriter:
    def __init__(self) -> None:
        self.frames: list[harness_pb2.PluginTurnFrame] = []

    async def __call__(self, frame: harness_pb2.PluginTurnFrame) -> None:
        copy = harness_pb2.PluginTurnFrame()
        copy.CopyFrom(frame)
        self.frames.append(copy)


@pytest.mark.asyncio
async def test_issue146_claude_sdk_tool_producers_scrub_before_summary_cut():
    scrubber = _scrubber()
    params = open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        host_tools=[],
        harness_options={},
    )
    resolution = resolve_auth(params, is_container_fn=lambda _store: True, environ={})
    runtime = build_claude_runtime(params, resolution, "http://127.0.0.1:1/s/cap", scrubber=scrubber)
    session = ClaudeAgentSession("sess-real-producer", params, runtime, scrubber=scrubber)
    writer = _RecordingFrameWriter()
    forwarder = AsyncTurnForwarder(
        writer, scrubber=scrubber, max_field_bytes=MAX_EVENT_FIELD_BYTES
    )
    session._callbacks = _ForwarderTurnCallbacks(forwarder, scrubber)

    command = "a" * (TOOL_ARGUMENT_SUMMARY_MAX_CHARS - 5) + SECRET + " tail"
    await session._emit_tool_start("tc-start", "Bash", {"command": command})
    output = "b" * (TOOL_RESULT_SUMMARY_MAX_CHARS - 10) + SECRET + " tail"
    await session._emit_tool_complete(
        "tc-start", "Bash", {"stdout": output}, succeeded=True
    )

    events = [frame.event for frame in writer.frames if frame.WhichOneof("payload") == "event"]
    by_kind = {event.kind: event for event in events}
    start = by_kind[harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START]
    complete = by_kind[harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE]
    shell = by_kind[harness_pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT]

    for value in (start.text, complete.text, shell.text, complete.error_message):
        assert SECRET not in value
        assert SECRET[:5] not in value
        assert SECRET[:8] not in value
    args_out = json.loads(start.arguments_json)
    assert args_out["command"].endswith(" tail")
    assert SECRET not in args_out["command"]
    assert SECRET[:8] not in args_out["command"]
    assert len(complete.text) <= TOOL_RESULT_SUMMARY_MAX_CHARS
    assert complete.text.endswith("...")
    assert "[REDACTED]" in shell.text
    assert "tail" in shell.text


@pytest.mark.asyncio
async def test_issue146_claude_generic_json_summary_scrubs_escaped_value_before_cap():
    escaped = "leftpart\\middlepart\\rightpart999"
    scrubber = Scrubber()
    scrubber.register(escaped)
    params = open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        host_tools=[],
        harness_options={},
    )
    resolution = resolve_auth(params, is_container_fn=lambda _store: True, environ={})
    runtime = build_claude_runtime(params, resolution, "http://127.0.0.1:1/s/cap", scrubber=scrubber)
    session = ClaudeAgentSession("sess-escaped-producer", params, runtime, scrubber=scrubber)
    writer = _RecordingFrameWriter()
    forwarder = AsyncTurnForwarder(
        writer, scrubber=scrubber, max_field_bytes=MAX_EVENT_FIELD_BYTES
    )
    session._callbacks = _ForwarderTurnCallbacks(forwarder, scrubber)

    padding = "x" * 370
    payload = padding + escaped + " tail"
    await session._emit_tool_start(
        "tc-escaped", "mcp__custom__gateway_probe", {"payload": payload}
    )
    await session._emit_tool_complete(
        "tc-escaped",
        "mcp__custom__gateway_probe",
        {"payload": payload},
        succeeded=True,
    )

    events = [frame.event for frame in writer.frames if frame.WhichOneof("payload") == "event"]
    start = next(
        event
        for event in events
        if event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START
    )
    complete = next(
        event
        for event in events
        if event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
    )

    for text, limit in (
        (start.text, TOOL_ARGUMENT_SUMMARY_MAX_CHARS),
        (complete.text, TOOL_RESULT_SUMMARY_MAX_CHARS),
    ):
        assert len(text) <= limit
        assert "[REDACTED]" in text
        for fragment in ("leftpart", "middlepart", "rightpart"):
            assert fragment not in text

