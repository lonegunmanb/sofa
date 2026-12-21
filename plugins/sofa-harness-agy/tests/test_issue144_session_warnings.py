"""Issue #144: surface scrubbed, bounded SESSION_WARNING events for provider/proxy failures."""

from __future__ import annotations

import asyncio
import json
import sys
import time
from types import SimpleNamespace
from typing import Any

import pytest
from nib_harness_sdk import harness_pb2

from sofa_harness_agy.acp_backend import AgyACPBackend, AgyACPSession
from sofa_harness_agy.backend import (
    WARNING_TEXT_MAX_CHARS,
    GoogleAntigravityBackend,
    GoogleAntigravitySession,
    SessionOpenParams,
)

_SECRET_ENV = {
    "GEMINI_API_KEY": "gm-secret-env-123",
    "GOOGLE_API_KEY": "AIzaSyA123456789012345678901234567890",
    "AUTHORIZATION": "Bearer author-token-987654",
    "SOME_API_KEY": "custom-key-abc",
    "EXTRA_SECRET": "extra-secret-xyz",
}


def _make_params(**overrides: Any) -> SessionOpenParams:
    base: dict[str, Any] = {
        "session_id": "sess-issue144",
        "resume_session_id": "",
        "model": "gemini-4-carbon-medium",
        "profile": "",
        "reasoning_effort": "",
        "system_prompt": "",
        "working_directory": "",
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
    base.update(overrides)
    return SessionOpenParams(**base)


class _RecordingCallbacks:
    def __init__(self) -> None:
        self.events: list[harness_pb2.SessionEvent] = []

    async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
        self.events.append(event)


class _RecordingQueue:
    def __init__(self) -> None:
        self.items: list[tuple[str, harness_pb2.SessionEvent]] = []

    async def push(self, item: tuple[str, harness_pb2.SessionEvent]) -> None:
        self.items.append(item)


class _QueueCallbacks(_RecordingCallbacks):
    def __init__(self) -> None:
        super().__init__()
        self.stream_queue = _RecordingQueue()


def _reader(payload: bytes) -> asyncio.StreamReader:
    reader = asyncio.StreamReader()
    reader.feed_data(payload)
    reader.feed_eof()
    return reader


async def _feed_stderr_subprocess(session: AgyACPSession, payload: str) -> None:
    script = (
        "import sys\n"
        f"sys.stderr.write({payload!r})\n"
        "sys.stderr.flush()\n"
    )
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        "-c",
        script,
        stderr=asyncio.subprocess.PIPE,
    )
    session._proc = proc
    try:
        await asyncio.wait_for(session._stderr_loop(), timeout=2.0)
    finally:
        await proc.wait()


def _warning_events(events: list[harness_pb2.SessionEvent]) -> list[harness_pb2.SessionEvent]:
    return [
        event
        for event in events
        if event.kind == harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING
    ]


@pytest.mark.parametrize(
    "update",
    [
        {"sessionUpdate": "error", "message": "upstream 503"},
        {"sessionUpdate": "warning", "message": "proxy degraded"},
        {"sessionUpdate": "retry", "message": "retrying provider request"},
        {"sessionUpdate": "session_warning", "message": "session warning detail"},
        {"sessionUpdate": "api_retry", "message": "api retry scheduled"},
        {"sessionUpdate": "status", "error": {"message": "gateway 502 bad gateway"}},
        {"sessionUpdate": "unknown_kind", "warning": "rate limit approaching"},
    ],
)
async def test_acp_session_update_warning_kinds_emit_scrubbed_warning(update: dict[str, Any]) -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-issue144"

    await session._handle_session_update({"update": update})

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    warning = warnings[0]
    assert warning.message_id == "msg-issue144"
    assert len(warning.text) <= WARNING_TEXT_MAX_CHARS
    assert warning.text
    if "message" in update:
        assert str(update["message"]) in warning.text
    elif "error" in update:
        assert "gateway 502 bad gateway" in warning.text


async def test_acp_session_update_warning_scrubs_all_secret_shapes_and_bounds() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-secret"

    secret_text = (
        "Authorization: Bearer bearer-secret-123456 "
        "GEMINI_API_KEY=gm-secret-env-123 "
        "GOOGLE_API_KEY=AIzaSyA123456789012345678901234567890 "
        "custom=custom-key-abc extra=extra-secret-xyz "
        "sk=sk-abcdef1234567890 "
        "https://proxy.example/v1?key=query-secret-555 "
        "password=pw-secret-777 "
        "Bearer standalone-bearer-abc123"
    )
    await session._handle_session_update(
        {"update": {"sessionUpdate": "error", "message": secret_text}}
    )

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    text = warnings[0].text
    assert len(text) <= WARNING_TEXT_MAX_CHARS
    for leaked in (
        "bearer-secret-123456",
        "gm-secret-env-123",
        "AIzaSyA123456789012345678901234567890",
        "custom-key-abc",
        "extra-secret-xyz",
        "sk-abcdef1234567890",
        "query-secret-555",
        "pw-secret-777",
        "standalone-bearer-abc123",
    ):
        assert leaked not in text
    assert "[REDACTED]" in text


async def test_acp_session_update_warning_is_bounded() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-bounded"

    huge = "gm-secret-env-123 " + ("X" * 10_000)
    await session._handle_session_update(
        {"update": {"sessionUpdate": "error", "message": huge}}
    )

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    assert len(warnings[0].text) <= WARNING_TEXT_MAX_CHARS
    assert "gm-secret-env-123" not in warnings[0].text
    assert "[REDACTED]" in warnings[0].text


async def test_acp_session_update_scrubs_quoted_json_and_short_bearer_tokens() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-json-secret"

    await session._handle_session_update(
        {
            "update": {
                "sessionUpdate": "error",
                "message": '{"api_key": "json-key-secret", "Authorization": "Bearer json-bearer-secret", '
                '"password": "json-pass-secret", "token": "json-token-secret"} '
                "inline GOOGLE_API_KEY=inline-google-secret "
                "standalone Bearer abc",
            }
        }
    )

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    text = warnings[0].text
    for leaked in (
        "json-key-secret",
        "json-bearer-secret",
        "json-pass-secret",
        "json-token-secret",
        "inline-google-secret",
        "Bearer abc",
    ):
        assert leaked not in text
    assert '"api_key": "[REDACTED]"' in text
    assert '"Authorization": "[REDACTED]"' in text
    assert '"password": "[REDACTED]"' in text
    assert '"token": "[REDACTED]"' in text


async def test_acp_session_update_uses_stream_queue_when_present() -> None:
    callbacks = _QueueCallbacks()
    session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    session._callbacks = callbacks
    session._turn_message_id = "msg-queue"

    await session._handle_session_update(
        {"update": {"sessionUpdate": "warning", "message": "queued warning"}}
    )

    assert callbacks.events == []
    assert len(callbacks.stream_queue.items) == 1
    kind, event = callbacks.stream_queue.items[0]
    assert kind == "event"
    assert event.kind == harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING
    assert "queued warning" in event.text


async def test_acp_session_update_benign_or_standard_updates_do_not_emit_warning() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    session._callbacks = callbacks
    session._turn_message_id = "msg-benign"

    await session._handle_session_update(
        {"update": {"sessionUpdate": "agent_thought_chunk", "content": {"type": "text", "text": "thinking"}}}
    )
    await session._handle_session_update(
        {"update": {"sessionUpdate": "unknown_benign_kind", "status": "ok"}}
    )

    assert _warning_events(callbacks.events) == []
    assert len(callbacks.events) == 1
    assert callbacks.events[0].kind == harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA


async def test_acp_tool_call_update_with_error_still_emits_tool_complete_and_warning() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    session._callbacks = callbacks
    session._turn_message_id = "msg-tool"

    await session._handle_session_update(
        {
            "update": {
                "sessionUpdate": "tool_call_update",
                "toolCallId": "tc-1",
                "status": "failed",
                "error": "tool exploded",
            }
        }
    )

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    assert "tool exploded" in warnings[0].text
    assert any(
        event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
        for event in callbacks.events
    )


async def test_acp_session_update_warning_noops_without_active_callbacks() -> None:
    session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    session._callbacks = None

    await session._handle_session_update(
        {"update": {"sessionUpdate": "error", "message": "idle error"}}
    )
    await session._emit_warning(None, None, "direct no-op warning")


async def test_acp_stdout_notifications_error_and_warning_emit_scrubbed() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-notify"
    payload = (
        b'{"jsonrpc":"2.0","method":"error","params":{"message":"upstream 503 Bearer bearer-secret-123456"}}\n'
        b'{"jsonrpc":"2.0","method":"warning","params":{"warning":"rate limit hit for gm-secret-env-123"}}\n'
        b'{"jsonrpc":"2.0","method":"session/error","params":{"message":"session connection refused"}}\n'
        b'{"jsonrpc":"2.0","method":"session/warning","params":{"message":"session proxy timeout"}}\n'
        b'{"jsonrpc":"2.0","method":"session/retry","params":{"message":"session retrying"}}\n'
        b'{"jsonrpc":"2.0","method":"session/progress","params":{"message":"working"}}\n'
        b'{"jsonrpc":"2.0","method":"custom/unknown","params":{"value":1}}\n'
        b'{"jsonrpc":"2.0","method":"heartbeat"}\n'
    )
    session._proc = SimpleNamespace(stdout=_reader(payload))

    await asyncio.wait_for(session._stdout_loop(), timeout=2.0)

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 5
    combined = "\n".join(event.text for event in warnings)
    assert "upstream 503" in combined
    assert "rate limit hit" in combined
    assert "session connection refused" in combined
    assert "session proxy timeout" in combined
    assert "session retrying" in combined
    assert "bearer-secret-123456" not in combined
    assert "gm-secret-env-123" not in combined
    assert "[REDACTED]" in combined
    assert all(len(event.text) <= WARNING_TEXT_MAX_CHARS for event in warnings)
    assert all(event.message_id == "msg-notify" for event in warnings)


async def test_acp_stdout_nested_unregistered_credentials_are_not_leaked() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-nested-secret"
    messages = [
        {
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "update": {
                    "sessionUpdate": "error",
                    "error": {
                        "message": "upstream 503 update failure",
                        "data": {
                            "requestHeaders": {
                                "x-api-key": "opaque-unregistered-header-cred-9f3a",
                                "x-proxy-opaque": "opaque-unregistered-custom-7d1e",
                            }
                        },
                    },
                }
            },
        },
        {
            "jsonrpc": "2.0",
            "method": "session/error",
            "params": {
                "message": "session gateway failure",
                "error": {
                    "data": {
                        "requestHeaders": {
                            "x-api-key": "opaque-unregistered-notify-cred-8b2c",
                        }
                    }
                },
            },
        },
    ]
    payload = "".join(json.dumps(message) + "\n" for message in messages).encode()
    session._proc = SimpleNamespace(stdout=_reader(payload))

    await asyncio.wait_for(session._stdout_loop(), timeout=2.0)

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 2
    combined = "\n".join(event.text for event in warnings)
    assert "upstream 503 update failure" in combined
    assert "session gateway failure" in combined
    for leaked in (
        "opaque-unregistered-header-cred-9f3a",
        "opaque-unregistered-custom-7d1e",
        "opaque-unregistered-notify-cred-8b2c",
    ):
        assert leaked not in combined
    assert all(event.message_id == "msg-nested-secret" for event in warnings)


async def test_acp_stdout_notifications_idle_session_does_not_emit_or_crash() -> None:
    session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    session._callbacks = None
    session._proc = SimpleNamespace(
        stdout=_reader(
            b'{"jsonrpc":"2.0","method":"error","params":{"message":"idle upstream error"}}\n'
            b'{"jsonrpc":"2.0","method":"warning","params":{"message":"idle warning"}}\n'
        )
    )

    await asyncio.wait_for(session._stdout_loop(), timeout=2.0)


async def test_acp_stderr_loop_emits_rate_limited_scrubbed_warning_and_records_tail() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-stderr"
    payload = (
        b"WARNING: connection refused to proxy Bearer bearer-secret-123456\n"
        b"retrying request after 429 for gm-secret-env-123\n"
        b"HTTP 503 from upstream proxy\n"
        b"benign server listening\n"
    )
    session._proc = SimpleNamespace(stderr=_reader(payload))

    await asyncio.wait_for(session._stderr_loop(), timeout=2.0)

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    warning = warnings[0]
    assert len(warning.text) <= WARNING_TEXT_MAX_CHARS
    assert "connection refused" in warning.text
    assert "bearer-secret-123456" not in warning.text
    assert "gm-secret-env-123" not in warning.text
    assert "[REDACTED]" in warning.text
    tail = list(session._stderr_tail)
    assert len(tail) == 4
    assert any("retrying request after 429" in line for line in tail)
    assert any("benign server listening" in line for line in tail)
    assert all("bearer-secret-123456" not in line for line in tail)
    assert all("gm-secret-env-123" not in line for line in tail)

    # Immediate second loop stays rate-limited.
    session._proc = SimpleNamespace(
        stderr=_reader(b"proxy error: connection reset\n")
    )
    await asyncio.wait_for(session._stderr_loop(), timeout=2.0)
    assert len(_warning_events(callbacks.events)) == 1

    # After the interval elapses another warning is emitted.
    session._last_stderr_warning_at = time.monotonic() - 10.0
    session._proc = SimpleNamespace(
        stderr=_reader(b"proxy error: connection reset\n")
    )
    await asyncio.wait_for(session._stderr_loop(), timeout=2.0)
    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 2
    assert "connection reset" in warnings[1].text


async def test_acp_stderr_loop_redacts_structured_and_plaintext_cookies() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-cookie"
    secrets = (
        "opaque-structured-cookie-4c1d2e",
        "opaque-structured-set-cookie-5e2f3a",
        "opaque-structured-x-proxy-6a7b8c",
        "opaque-plain-cookie-9d0e1f",
        "opaque-plain-set-cookie-1a2b3c",
    )
    structured_line = json.dumps(
        {
            "level": "warning",
            "status": 503,
            "message": "upstream 503 proxy failure",
            "requestHeaders": {
                "Cookie": "session=opaque-structured-cookie-4c1d2e",
                "x-proxy-opaque": "opaque-structured-x-proxy-6a7b8c",
            },
            "responseHeaders": {
                "Set-Cookie": "sid=opaque-structured-set-cookie-5e2f3a; HttpOnly; Secure"
            },
        }
    )
    cases = [
        (structured_line, "upstream 503 proxy failure", False),
        (
            "HTTP 503 proxy error Cookie: session=opaque-plain-cookie-9d0e1f; Path=/",
            "proxy error",
            True,
        ),
        (
            "HTTP 503 proxy response Set-Cookie: sid=opaque-plain-set-cookie-1a2b3c; HttpOnly",
            "proxy response",
            True,
        ),
    ]
    for index, (line, expected, expects_redaction_marker) in enumerate(cases):
        session._last_stderr_warning_at = None
        await _feed_stderr_subprocess(session, line + "\n")
        warnings = _warning_events(callbacks.events)
        assert len(warnings) == index + 1
        warning_text = warnings[-1].text
        assert expected in warning_text
        if expects_redaction_marker:
            assert "[REDACTED]" in warning_text
        for leaked in secrets:
            assert leaked not in warning_text
            assert all(leaked not in tail_line for tail_line in session._stderr_tail)
    assert len(session._stderr_tail) == len(cases)


async def test_acp_stderr_loop_emits_warnings_for_dns_and_tls_certificate_errors() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._turn_message_id = "msg-transport"
    cases = [
        (
            "ERROR dial tcp: lookup api.provider.example: no such host\n",
            "no such host",
        ),
        (
            (
                "ERROR tls: failed to verify certificate: "
                "x509: certificate signed by unknown authority\n"
            ),
            "certificate signed by unknown authority",
        ),
    ]
    for index, (line, expected) in enumerate(cases):
        session._last_stderr_warning_at = None
        await _feed_stderr_subprocess(session, line)
        warnings = _warning_events(callbacks.events)
        assert len(warnings) == index + 1
        assert expected in warnings[-1].text
    session._last_stderr_warning_at = None
    await _feed_stderr_subprocess(
        session,
        "resolver lookup cache warmed\ncertificate cache loaded\n",
    )
    assert len(_warning_events(callbacks.events)) == len(cases)


async def test_acp_stderr_loop_benign_and_idle_sessions_do_not_emit() -> None:
    callbacks = _RecordingCallbacks()
    active_session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    active_session._callbacks = callbacks
    active_session._proc = SimpleNamespace(
        stderr=_reader(b"server listening\nstartup complete\n")
    )
    await asyncio.wait_for(active_session._stderr_loop(), timeout=2.0)
    assert _warning_events(callbacks.events) == []
    assert list(active_session._stderr_tail) == ["server listening", "startup complete"]

    idle_session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    idle_session._callbacks = None
    idle_session._proc = SimpleNamespace(
        stderr=_reader(b"ERROR: connection refused\nretrying in 5s\n")
    )
    await asyncio.wait_for(idle_session._stderr_loop(), timeout=2.0)
    assert len(list(idle_session._stderr_tail)) == 2


async def test_acp_stderr_loop_bounds_huge_line_and_survives_malformed_utf8() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-issue144",
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = callbacks
    session._proc = SimpleNamespace(
        stderr=_reader(
            b"\xff\xfe connection refused gm-secret-env-123 "
            + (b"Z" * 8000)
            + b"\n"
        )
    )

    await asyncio.wait_for(session._stderr_loop(), timeout=2.0)

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    assert len(warnings[0].text) <= WARNING_TEXT_MAX_CHARS
    assert "gm-secret-env-123" not in warnings[0].text
    assert "[REDACTED]" in warnings[0].text


async def test_acp_stderr_loop_long_benign_lines_do_not_stall_event_loop() -> None:
    callbacks = _RecordingCallbacks()
    session = AgyACPSession(AgyACPBackend(), "sess-issue144", _make_params())
    session._callbacks = callbacks
    session._proc = SimpleNamespace(
        stderr=_reader((b"D" * 4096 + b"\n") * 40)
    )

    await asyncio.wait_for(session._stderr_loop(), timeout=2.0)

    assert _warning_events(callbacks.events) == []
    assert len(session._stderr_tail) == 32


async def test_sdk_run_turn_forwards_error_warning_and_status_chunks_scrubbed() -> None:
    class _ErrorChunk:
        error = "upstream 503 Authorization: Bearer bearer-secret-123456"

    class _WarningChunk:
        warning = "rate limited for gm-secret-env-123"

    class _StatusChunk:
        status = "retrying"
        message = "proxy timeout"

    class _BenignUnknownChunk:
        status = "ok"
        message = "all good"

    class _Response:
        def __init__(self) -> None:
            self.chunks = [
                _ErrorChunk(),
                _WarningChunk(),
                _StatusChunk(),
                SimpleNamespace(error={"message": "api key gm-secret-env-123 rejected"}),
                _BenignUnknownChunk(),
                SimpleNamespace(status="ok", message="healthy"),
                object(),
            ]
            self.usage_metadata = None

        async def cancel(self) -> None:
            return None

    class _Agent:
        async def chat(self, prompt: str) -> _Response:
            return _Response()

    callbacks = _RecordingCallbacks()
    session = GoogleAntigravitySession(
        GoogleAntigravityBackend(),
        _make_params(harness_env=_SECRET_ENV),
    )
    session._agent = _Agent()

    outcome = await session.run_turn("turn-issue144", "prompt", callbacks)

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 4
    combined = "\n".join(event.text for event in warnings)
    assert "upstream 503" in combined
    assert "rate limited" in combined
    assert "proxy timeout" in combined
    assert "rejected" in combined
    assert "bearer-secret-123456" not in combined
    assert "gm-secret-env-123" not in combined
    assert "[REDACTED]" in combined
    assert all(len(event.text) <= WARNING_TEXT_MAX_CHARS for event in warnings)
    assert callbacks.events[-1].kind == harness_pb2.SESSION_EVENT_KIND_SESSION_IDLE
    assert outcome.final_content == ""


async def test_sdk_run_turn_warning_bound_and_scrub_before_truncation() -> None:
    class _ErrorChunk:
        error = "gm-secret-env-123 " + ("Y" * 10_000)

    class _Response:
        def __init__(self) -> None:
            self.chunks = [_ErrorChunk()]
            self.usage_metadata = None

        async def cancel(self) -> None:
            return None

    class _Agent:
        async def chat(self, prompt: str) -> _Response:
            return _Response()

    callbacks = _RecordingCallbacks()
    session = GoogleAntigravitySession(
        GoogleAntigravityBackend(),
        _make_params(harness_env=_SECRET_ENV),
    )
    session._agent = _Agent()

    await session.run_turn("turn-bound", "prompt", callbacks)

    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    assert len(warnings[0].text) <= WARNING_TEXT_MAX_CHARS
    assert "gm-secret-env-123" not in warnings[0].text
    assert "[REDACTED]" in warnings[0].text


async def test_sdk_real_conversation_recoverable_error_step_emits_warning() -> None:
    from google.antigravity import Agent
    from google.antigravity import types as ag_types
    from google.antigravity.connections.connection import Connection
    from google.antigravity.conversation.conversation import Conversation

    class _RecoverableErrorConnection(Connection):
        def __init__(self, steps: list[Any]) -> None:
            self._steps = steps

        async def send(self, prompt: Any, **kwargs: Any) -> None:
            return None

        async def receive_steps(self):
            for step in self._steps:
                yield step

        async def send_trigger_notification(self, content: str) -> None:
            return None

    error_step = ag_types.Step(
        id="step-error",
        step_index=0,
        source=ag_types.StepSource.SYSTEM,
        target=ag_types.StepTarget.USER,
        status=ag_types.StepStatus.ERROR,
        error="HTTP 503 upstream unavailable for gm-secret-env-123",
        content="",
    )
    reply_step = ag_types.Step(
        id="step-reply",
        step_index=1,
        source=ag_types.StepSource.MODEL,
        target=ag_types.StepTarget.USER,
        status=ag_types.StepStatus.DONE,
        content="recovered reply",
        content_delta="recovered reply",
    )
    conversation = Conversation(_RecoverableErrorConnection([error_step, reply_step]))
    agent = Agent.__new__(Agent)
    agent._conversation = conversation

    callbacks = _RecordingCallbacks()
    session = GoogleAntigravitySession(
        GoogleAntigravityBackend(),
        _make_params(harness_env=_SECRET_ENV),
    )
    session._agent = agent

    outcome = await session.run_turn("turn-sdk-error", "prompt", callbacks)

    assert outcome.final_content == "recovered reply"
    assert [step.status for step in conversation.history] == [
        ag_types.StepStatus.ERROR,
        ag_types.StepStatus.DONE,
    ]
    warnings = _warning_events(callbacks.events)
    assert len(warnings) == 1
    assert warnings[0].message_id == "msg-turn-sdk-error"
    assert "HTTP 503" in warnings[0].text
    assert "gm-secret-env-123" not in warnings[0].text
    assert "[REDACTED]" in warnings[0].text
    assert any(
        event.kind == harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA
        and event.text == "recovered reply"
        for event in callbacks.events
    )


async def test_sdk_warning_chunk_helper_handles_no_active_turn_safely() -> None:
    session = GoogleAntigravitySession(
        GoogleAntigravityBackend(),
        _make_params(harness_env=_SECRET_ENV),
    )
    session._callbacks = None

    chunk = SimpleNamespace(
        error="connection refused for gm-secret-env-123",
        warning="retrying",
        status="error",
        message="proxy unavailable",
    )
    text = session._warning_text_from_chunk(chunk)
    assert "connection refused" in text
    assert "gm-secret-env-123" not in text
    assert "[REDACTED]" in text
    assert len(text) <= WARNING_TEXT_MAX_CHARS
    assert session._callbacks is None
