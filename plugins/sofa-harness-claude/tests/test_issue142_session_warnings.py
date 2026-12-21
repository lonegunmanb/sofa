"""Regression and adversarial tests for Issue #142 session warnings."""

from __future__ import annotations

import asyncio
import json
import logging

import httpx
import pytest
from conftest import RecordingCallbacks, open_params, provider_config
from nib_harness_sdk import harness_pb2

from sofa_harness_claude.auth import ProxyConfig, resolve_auth
from sofa_harness_claude.backend import TurnOutcome
from sofa_harness_claude.proxy import AuthProxy
from sofa_harness_claude.scrub import REDACTED, Scrubber
from sofa_harness_claude.sdk_backend import (
    STDERR_TAIL_MAX_LINES,
    WARNING_TEXT_MAX_CHARS,
    ClaudeAgentBackend,
    ClaudeAgentSession,
    RuntimeDiagnostics,
    build_claude_runtime,
    stderr_indicates_upstream_error,
    system_message_warning_text,
)

ALWAYS_CONTAINER = lambda _store: True
SECRET = "sk-ant-issue142-secret-value"
OPAQUE_SECRET = "opaque-gateway-key-123456"
WARNING_KIND = harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING
COMPACTION_KIND = harness_pb2.SESSION_EVENT_KIND_COMPACTION_COMPLETED
DELTA_KIND = harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA


def _scrubber() -> Scrubber:
    scrubber = Scrubber()
    scrubber.register(SECRET)
    scrubber.register(OPAQUE_SECRET)
    return scrubber


def _make_session(*, scrubber=None, client_factory=None, proxy=None) -> ClaudeAgentSession:
    scrubber = scrubber or _scrubber()
    params = open_params(
        session_id="sess-warn",
        provider=provider_config(bearer=SECRET),
    )
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    runtime = build_claude_runtime(
        params,
        resolution,
        "http://127.0.0.1:1/s/cap",
        scrubber=scrubber,
    )
    return ClaudeAgentSession(
        "sess-warn",
        params,
        runtime,
        proxy=proxy,
        client_factory=client_factory,
        scrubber=scrubber,
    )


def _warnings(callbacks: RecordingCallbacks) -> list[harness_pb2.SessionEvent]:
    return [event for event in callbacks.events if event.kind == WARNING_KIND]


def _events(callbacks: RecordingCallbacks, kind: int) -> list[harness_pb2.SessionEvent]:
    return [event for event in callbacks.events if event.kind == kind]


def _assert_no_secrets(text: str) -> None:
    assert SECRET not in text
    assert OPAQUE_SECRET not in text
    assert "opaque-token-xyz" not in text
    assert "sk-ant-" not in text


class _StreamClient:
    def __init__(self, *messages: object) -> None:
        self.messages = list(messages)

    async def receive_response(self):
        for message in self.messages:
            yield message


class _ChunkStream(httpx.AsyncByteStream):
    def __init__(self, data: bytes = b"") -> None:
        self.data = data

    async def __aiter__(self):
        if self.data:
            yield self.data


class _StreamingTransport(httpx.AsyncBaseTransport):
    def __init__(self, handler) -> None:
        self.handler = handler

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        result = self.handler(request)
        if asyncio.iscoroutine(result):
            result = await result
        return result


async def _install_mock_client(proxy: AuthProxy, handler) -> None:
    old = proxy._client
    if old is not None:
        await old.aclose()
    proxy._client = httpx.AsyncClient(
        transport=_StreamingTransport(handler),
        follow_redirects=False,
    )


async def _closed_loopback_port() -> int:
    listener = await asyncio.start_server(lambda _r, _w: None, "127.0.0.1", 0)
    port = listener.sockets[0].getsockname()[1]
    listener.close()
    await listener.wait_closed()
    return port


# --------------------------------------------------------------------- proxy


@pytest.mark.asyncio
async def test_proxy_connect_error_emits_scrubbed_warning_during_active_turn():
    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    port = await _closed_loopback_port()
    proxy = AuthProxy(
        ProxyConfig(
            upstream_base_url=f"http://127.0.0.1:{port}",
            secret=SECRET,
            header_name="authorization",
        ),
        on_upstream_error=session._on_upstream_error,
    )
    base_url = await proxy.start()
    try:
        async with httpx.AsyncClient(timeout=10.0) as client:
            response = await client.post(
                base_url + "/v1/messages",
                json={"model": "claude-test"},
                headers={"authorization": "Bearer loopback-local"},
            )
        assert response.status_code == 502
    finally:
        await proxy.aclose()

    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    text = warnings[0].text
    assert "ConnectError" in text
    assert len(text) <= WARNING_TEXT_MAX_CHARS
    _assert_no_secrets(text)


@pytest.mark.asyncio
async def test_proxy_read_timeout_scrubs_secret_before_callback_and_warning():
    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    seen_callback_messages: list[str] = []

    async def capture_and_forward(message: str) -> None:
        seen_callback_messages.append(message)
        await session._on_upstream_error(message)

    proxy = AuthProxy(
        ProxyConfig(
            upstream_base_url="https://upstream.test.invalid",
            secret=SECRET,
            header_name="authorization",
        ),
        on_upstream_error=capture_and_forward,
    )
    base_url = await proxy.start()
    try:
        async def timeout_handler(request: httpx.Request) -> httpx.Response:
            raise httpx.ReadTimeout(
                "read timed out while forwarding "
                "Authorization: Bearer opaque-token-xyz "
                f"x-api-key: {OPAQUE_SECRET}",
                request=request,
            )

        await _install_mock_client(proxy, timeout_handler)
        async with httpx.AsyncClient(timeout=10.0) as client:
            response = await client.post(base_url + "/v1/messages", json={})
        assert response.status_code == 502
    finally:
        await proxy.aclose()

    assert len(seen_callback_messages) == 1
    raw_callback = seen_callback_messages[0]
    assert "ReadTimeout" in raw_callback
    assert len(raw_callback) <= WARNING_TEXT_MAX_CHARS
    _assert_no_secrets(raw_callback)
    assert "Bearer opaque-token-xyz" not in raw_callback
    assert "x-api-key: " + OPAQUE_SECRET not in raw_callback
    assert REDACTED in raw_callback

    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    assert "ReadTimeout" in warnings[0].text
    assert len(warnings[0].text) <= WARNING_TEXT_MAX_CHARS
    _assert_no_secrets(warnings[0].text)


@pytest.mark.asyncio
@pytest.mark.parametrize(("status", "expected_fragment"), [(429, "429"), (503, "503")])
async def test_proxy_429_and_503_emit_warning_without_leaking_response_headers(
    status: int, expected_fragment: str
):
    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    proxy = AuthProxy(
        ProxyConfig(
            upstream_base_url="https://upstream.test.invalid",
            secret=SECRET,
            header_name="authorization",
        ),
        on_upstream_error=session._on_upstream_error,
    )
    base_url = await proxy.start()
    try:
        async def status_handler(_request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                status,
                headers={
                    "authorization": "Bearer upstream-secret-header-token",
                    "x-upstream-secret": "must-never-appear-in-warning",
                    "content-type": "application/json",
                },
                stream=_ChunkStream(b'{"error": "upstream failed"}'),
            )

        await _install_mock_client(proxy, status_handler)
        async with httpx.AsyncClient(timeout=10.0) as client:
            response = await client.post(base_url + "/v1/messages", json={})
        assert response.status_code == status
    finally:
        await proxy.aclose()

    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    text = warnings[0].text
    assert expected_fragment in text
    assert len(text) <= WARNING_TEXT_MAX_CHARS
    _assert_no_secrets(text)
    assert "upstream-secret-header-token" not in text
    assert "must-never-appear-in-warning" not in text


@pytest.mark.asyncio
async def test_proxy_200_does_not_emit_warning():
    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    proxy = AuthProxy(
        ProxyConfig(
            upstream_base_url="https://upstream.test.invalid",
            secret=SECRET,
            header_name="authorization",
        ),
        on_upstream_error=session._on_upstream_error,
    )
    base_url = await proxy.start()
    try:
        async def ok_handler(_request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                200,
                headers={"content-type": "application/json"},
                stream=_ChunkStream(b'{"ok": true}'),
            )

        await _install_mock_client(proxy, ok_handler)
        async with httpx.AsyncClient(timeout=10.0) as client:
            response = await client.post(base_url + "/v1/messages", json={})
        assert response.status_code == 200
        assert response.json() == {"ok": True}
    finally:
        await proxy.aclose()

    assert _warnings(callbacks) == []


@pytest.mark.asyncio
async def test_proxy_warning_callback_failure_and_inactive_turn_never_crash_proxy():
    async def exploding_callback(_message: str) -> None:
        raise RuntimeError("warning sink exploded")

    proxy = AuthProxy(
        ProxyConfig(
            upstream_base_url="https://upstream.test.invalid",
            secret=SECRET,
            header_name="authorization",
        ),
        on_upstream_error=exploding_callback,
    )
    base_url = await proxy.start()
    try:
        async def unavailable_handler(_request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                503,
                headers={"content-type": "application/json"},
                stream=_ChunkStream(b'{"error": "down"}'),
            )

        await _install_mock_client(proxy, unavailable_handler)
        async with httpx.AsyncClient(timeout=10.0) as client:
            response = await client.post(base_url + "/v1/messages", json={})
        assert response.status_code == 503
    finally:
        await proxy.aclose()

    # No active turn: callback itself must be a harmless no-op.
    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = None
    await session._on_upstream_error("upstream HTTP 503 Service Unavailable")
    await session.drain_warnings()
    assert callbacks.events == []
    assert session._warning_tasks == set()


# ------------------------------------------------------------- SDK messages


@pytest.mark.asyncio
async def test_system_message_api_retry_warns_and_compact_boundary_still_compacts():
    import claude_agent_sdk as sdk

    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    messages = [
        sdk.SystemMessage(
            subtype="api_retry",
            data={
                "message": f"Retrying API request after 429 with Authorization: Bearer opaque-token-xyz {SECRET}",
                "attempt": 2,
                "status_code": 429,
            },
        ),
        sdk.SystemMessage(subtype="init", data={"model": "claude-test"}),
        sdk.SystemMessage(
            subtype="status",
            data={"error": "connection reset; retry pending"},
        ),
        sdk.SystemMessage(subtype="compact_boundary", data={}),
    ]

    await session._consume(_StreamClient(*messages), callbacks)

    warnings = _warnings(callbacks)
    assert len(warnings) == 2
    assert "api_retry" in warnings[0].text
    assert "429" in warnings[0].text
    assert "status" in warnings[1].text
    assert "connection reset" in warnings[1].text
    for warning in warnings:
        assert len(warning.text) <= WARNING_TEXT_MAX_CHARS
        _assert_no_secrets(warning.text)
        assert "Bearer opaque-token-xyz" not in warning.text

    compact = _events(callbacks, COMPACTION_KIND)
    assert len(compact) == 1
    assert all("compact_boundary" not in warning.text for warning in warnings)


def test_system_message_warning_classifier_ignores_benign_payloads():
    import claude_agent_sdk as sdk

    assert system_message_warning_text(sdk.SystemMessage(subtype="init", data={"model": "x"})) is None
    assert system_message_warning_text(sdk.SystemMessage(subtype="compact_boundary", data={})) is None
    warning = system_message_warning_text(
        sdk.SystemMessage(
            subtype="error",
            data={"message": "rate_limit", "authorization": "Bearer opaque-token-xyz"},
        )
    )
    assert warning is not None
    assert "error" in warning
    assert "rate_limit" in warning


@pytest.mark.asyncio
async def test_stream_event_error_and_assistant_error_emit_scrubbed_warnings():
    import claude_agent_sdk as sdk

    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    messages = [
        sdk.StreamEvent(
            uuid="uuid-1",
            session_id="sess-warn",
            event={
                "type": "error",
                "error": {
                    "type": "overloaded_error",
                    "message": f"upstream overloaded {SECRET} Authorization: Bearer opaque-token-xyz",
                },
            },
        ),
        sdk.StreamEvent(
            uuid="uuid-2",
            session_id="sess-warn",
            event={"type": "content_block_delta", "delta": {"type": "text_delta", "text": "delta"}},
        ),
        sdk.AssistantMessage(
            content=[sdk.TextBlock(text="partial answer")],
            model="claude-test",
            error="rate_limit",
        ),
        sdk.AssistantMessage(content=[sdk.TextBlock(text=" done")], model="claude-test"),
    ]

    await session._consume(_StreamClient(*messages), callbacks)

    warnings = _warnings(callbacks)
    assert len(warnings) == 2
    assert "stream error" in warnings[0].text
    assert "overloaded_error" in warnings[0].text
    assert "assistant error" in warnings[1].text
    assert "rate_limit" in warnings[1].text
    for warning in warnings:
        assert len(warning.text) <= WARNING_TEXT_MAX_CHARS
        _assert_no_secrets(warning.text)
        assert "Bearer opaque-token-xyz" not in warning.text

    assert len(_events(callbacks, DELTA_KIND)) == 1
    assert _events(callbacks, DELTA_KIND)[0].text == "delta"


# -------------------------------------------------------------------- stderr


@pytest.mark.asyncio
async def test_stderr_callback_warns_rate_limited_scrubbed_only_during_active_turn():
    session = _make_session()
    options = session.runtime.options
    assert callable(options.stderr)
    callbacks = RecordingCallbacks()

    # Inactive turn: line is captured in the bounded tail, but never emitted.
    options.stderr(
        f"connection error: retrying request Authorization: Bearer opaque-token-xyz {SECRET}"
    )
    await session.drain_warnings()
    assert callbacks.events == []
    assert session._warning_tasks == set()
    assert len(session.runtime.stderr_tail) == 1
    assert SECRET not in session.runtime.stderr_tail[0]
    assert "opaque-token-xyz" not in session.runtime.stderr_tail[0]

    session._callbacks = callbacks
    options.stderr(
        f"connection error: retrying request after ECONNREFUSED Authorization: Bearer opaque-token-xyz {SECRET}"
    )
    await session.drain_warnings()
    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    assert "stderr" in warnings[0].text
    assert "ECONNREFUSED" in warnings[0].text
    assert len(warnings[0].text) <= WARNING_TEXT_MAX_CHARS
    _assert_no_secrets(warnings[0].text)
    assert "Bearer opaque-token-xyz" not in warnings[0].text

    # Rapid retry/error lines are rate-limited to one warning per interval.
    options.stderr("429 Too Many Requests; retrying")
    options.stderr("connection reset by peer; retry")
    options.stderr("HTTP 503 Service Unavailable")
    await session.drain_warnings()
    assert len(_warnings(callbacks)) == 1

    # Noisy/benign lines do not warn and the tail stays bounded and scrubbed.
    for index in range(STDERR_TAIL_MAX_LINES * 3):
        options.stderr(f"debug noise line {index} sk-ant-leak-should-be-scrubbed {SECRET}")
    await session.drain_warnings()
    assert len(_warnings(callbacks)) == 1
    assert len(session.runtime.stderr_tail) <= STDERR_TAIL_MAX_LINES
    assert all(SECRET not in line for line in session.runtime.stderr_tail)
    assert all("sk-ant-" not in line for line in session.runtime.stderr_tail)

    # After the interval elapses a new upstream error line warns again.
    session.runtime.diagnostics._last_warning_at = None
    options.stderr("HTTP 503 Service Unavailable")
    await session.drain_warnings()
    assert len(_warnings(callbacks)) == 2
    assert "503" in _warnings(callbacks)[1].text


@pytest.mark.asyncio
async def test_run_turn_wires_options_stderr_and_drains_warning_before_return():
    import claude_agent_sdk as sdk

    class _StderrClient:
        def __init__(self, options) -> None:
            self.options = options

        async def query(self, _prompt: str) -> None:
            assert callable(self.options.stderr)
            self.options.stderr(
                f"connection error: retrying Claude request after 503 {SECRET}"
            )

        async def receive_response(self):
            yield sdk.AssistantMessage(
                content=[sdk.TextBlock(text="finished")], model="claude-test"
            )

        async def disconnect(self) -> None:
            return None

        async def interrupt(self) -> None:
            return None

    session = _make_session(client_factory=lambda options: _StderrClient(options))
    callbacks = RecordingCallbacks()

    outcome = await session.run_turn("turn-1", "hello", callbacks)

    assert isinstance(outcome, TurnOutcome)
    assert outcome.final_content == "finished"
    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    assert "stderr" in warnings[0].text
    _assert_no_secrets(warnings[0].text)
    assert session._warning_tasks == set()


@pytest.mark.asyncio
async def test_stderr_warning_is_bounded_and_sink_failures_never_raise():
    session = _make_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    session.runtime.options.stderr("connection error: " + "x" * 5000 + f" {SECRET}")
    await session.drain_warnings()
    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    assert len(warnings[0].text) <= WARNING_TEXT_MAX_CHARS
    _assert_no_secrets(warnings[0].text)

    huge = "retry " + "y" * 5000 + f" {SECRET}"
    await session._emit_warning(huge, callbacks)
    assert len(_warnings(callbacks)[-1].text) <= WARNING_TEXT_MAX_CHARS
    assert all(SECRET not in event.text for event in _warnings(callbacks))

    assert stderr_indicates_upstream_error("connection error: ECONNREFUSED")
    assert stderr_indicates_upstream_error("HTTP 429 Too Many Requests")
    assert stderr_indicates_upstream_error("api_retry attempt 2")
    assert not stderr_indicates_upstream_error("model initialized successfully")
    assert not stderr_indicates_upstream_error("200 OK")

    diagnostics = RuntimeDiagnostics(_scrubber(), min_warning_interval=0)

    def explode(_message: str) -> None:
        raise RuntimeError("sink exploded")

    diagnostics.bind_warning_sink(explode)
    diagnostics.handle_stderr("connection error: retrying " + SECRET)
    diagnostics.handle_stderr("")
    diagnostics.handle_stderr("debug noise")
    assert len(diagnostics.stderr_tail) >= 1
    assert all(SECRET not in line for line in diagnostics.stderr_tail)

    # A non-string warning payload must not crash the diagnostics path.
    assert diagnostics.emit_warning(None) is False  # type: ignore[arg-type]
    await session.drain_warnings()
    assert all(len(warning.text) <= WARNING_TEXT_MAX_CHARS for warning in _warnings(callbacks))
    assert all(isinstance(event.text, str) for event in callbacks.events)


class _RawArgumentsCallbacks(RecordingCallbacks):
    def __init__(self) -> None:
        super().__init__()
        self.raw_pre_arguments: list[bytes] = []

    async def pre_tool_use(
        self,
        tool_call_id,
        tool_name,
        arguments_json,
        *,
        tool_category=0,
        command_preview="",
        channel=1,
        subagent_id="",
    ):
        self.raw_pre_arguments.append(arguments_json)
        return harness_pb2.PreToolUseDecision(allow=True, deny_reason="")


@pytest.mark.asyncio
async def test_quoted_authorization_bash_arguments_remain_valid_json_on_hook_and_event():
    import claude_agent_sdk as sdk

    session = _make_session()
    callbacks = _RawArgumentsCallbacks()
    session._callbacks = callbacks
    command = (
        "curl -s https://gateway.example/v1/messages "
        '-H "Authorization: Bearer opaque-token-xyz"'
    )

    context = sdk.ToolPermissionContext(tool_use_id="toolu_perm", agent_id="")
    await session._allow_after_pre_hook("Bash", {"command": command}, context)
    message = sdk.AssistantMessage(
        content=[
            sdk.ToolUseBlock(
                id="toolu_stream",
                name="Bash",
                input={"command": command},
            )
        ],
        model="claude-test",
    )
    await session._consume(_StreamClient(message), callbacks)

    starts = _events(callbacks, harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START)
    assert len(callbacks.raw_pre_arguments) == 2
    assert len(starts) == 1
    for raw in (*callbacks.raw_pre_arguments, starts[0].arguments_json):
        decoded = json.loads(raw.decode("utf-8"))
        assert isinstance(decoded, dict)
        assert decoded["command"].startswith("curl -s ")
        assert "opaque-token-xyz" not in raw.decode("utf-8")
        assert REDACTED in decoded["command"]


@pytest.mark.asyncio
async def test_arguments_json_redacts_credential_fields_by_key_and_stays_valid_json():
    session = _make_session()
    raw = session._arguments_json(
        {
            "command": "echo ok",
            "api_key": OPAQUE_SECRET,
            "nested": {
                "auth_token": "opaque-token-xyz",
                "label": "keep",
            },
        },
        "credential arguments",
    )
    decoded = json.loads(raw.decode("utf-8"))
    assert decoded["command"] == "echo ok"
    assert decoded["api_key"] == REDACTED
    assert decoded["nested"]["auth_token"] == REDACTED
    assert decoded["nested"]["label"] == "keep"
    assert OPAQUE_SECRET not in raw.decode("utf-8")
    assert "opaque-token-xyz" not in raw.decode("utf-8")


@pytest.mark.asyncio
async def test_stderr_diagnostics_log_startup_and_nonmatching_lines_independently(caplog):
    session = _make_session()
    options = session.runtime.options
    callbacks = RecordingCallbacks()
    assert session._callbacks is None

    with caplog.at_level(logging.WARNING, logger="sofa_harness_claude.sdk_backend"):
        options.stderr(f"startup configuration error: invalid transcript {SECRET}")
        options.stderr(f"debug noise nonmatching line {SECRET}")

    session._callbacks = callbacks
    with caplog.at_level(logging.WARNING, logger="sofa_harness_claude.sdk_backend"):
        options.stderr(f"fatal transcript parse failure {SECRET}")
        options.stderr(f"connection error: retrying request after ECONNREFUSED {SECRET}")
    await session.drain_warnings()

    messages = [
        record.getMessage()
        for record in caplog.records
        if record.name == "sofa_harness_claude.sdk_backend"
    ]
    joined = "\n".join(messages)
    assert len(messages) >= 4
    assert "startup configuration error: invalid transcript" in joined
    assert "debug noise nonmatching line" in joined
    assert "fatal transcript parse failure" in joined
    assert "connection error: retrying request after ECONNREFUSED" in joined
    assert SECRET not in joined
    assert REDACTED in joined

    warnings = _warnings(callbacks)
    assert len(warnings) == 1
    assert "ECONNREFUSED" in warnings[0].text
    _assert_no_secrets(warnings[0].text)


@pytest.mark.asyncio
async def test_production_session_redacts_extra_provider_header_credentials_in_warnings(
    tmp_path, caplog
):
    import claude_agent_sdk as sdk

    custom = "opaque-custom-gateway-header-987654"
    params = open_params(
        session_id="sess-custom-header",
        session_store_directory=str(tmp_path / "store"),
        provider=provider_config(
            bearer=SECRET,
            headers={"x-gateway-auth": custom},
        ),
    )
    backend = ClaudeAgentBackend(is_container_fn=ALWAYS_CONTAINER, scrubber=Scrubber())
    _, _, session = await backend.open_session(params)
    try:
        callbacks = RecordingCallbacks()
        session._callbacks = callbacks

        await session._consume(
            _StreamClient(
                sdk.StreamEvent(
                    uuid="uuid-custom-header",
                    session_id="sess-custom-header",
                    event={
                        "type": "error",
                        "error": {
                            "type": "authentication_error",
                            "message": f"gateway rejected header {custom} token {SECRET}",
                        },
                    },
                )
            ),
            callbacks,
        )

        with caplog.at_level(logging.WARNING, logger="sofa_harness_claude.sdk_backend"):
            session.runtime.options.stderr(
                f"HTTP 503 provider rejected header {custom} token {SECRET}"
            )
        await session.drain_warnings()

        proxy = session._proxy
        assert proxy is not None

        async def fail(_request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError(f"gateway rejected header {custom}")

        await _install_mock_client(proxy, fail)
        async with httpx.AsyncClient(timeout=10.0) as client:
            response = await client.post(proxy.base_url + "/v1/messages", json={})
        assert response.status_code == 502
        await session.drain_warnings()

        warnings = _warnings(callbacks)
        assert len(warnings) == 3
        for warning in warnings:
            assert len(warning.text) <= WARNING_TEXT_MAX_CHARS
            assert custom not in warning.text
            assert SECRET not in warning.text
            assert REDACTED in warning.text

        log_text = "\n".join(
            record.getMessage()
            for record in caplog.records
            if record.name == "sofa_harness_claude.sdk_backend"
        )
        assert "provider rejected header" in log_text
        assert custom not in log_text
        assert SECRET not in log_text
        assert REDACTED in log_text
    finally:
        await session.close()
