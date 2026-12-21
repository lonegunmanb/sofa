"""Issue #146: TurnForwarder choke-point scrubs all outbound SessionEvents."""

from __future__ import annotations

import json

import pytest
from nib_harness_sdk import harness_pb2

from sofa_harness_claude.backend import ScriptedFakeBackend
from sofa_harness_claude.scrub import REDACTED, Scrubber
from sofa_harness_claude.servicer import MAX_EVENT_FIELD_BYTES, AgentHarnessServicer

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
