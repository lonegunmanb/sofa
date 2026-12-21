"""Offline end-to-end tests for the 7-RPC AgentHarnessServicer (no SDK, no network)."""

from __future__ import annotations

import asyncio

import pytest
from nib_harness_sdk import harness_pb2

from sofa_harness_claude.backend import (
    AuthenticationError,
    ScriptedFakeBackend,
    ScriptedFakeSession,
    TurnOutcome,
    UnsupportedCapabilityError,
)
from sofa_harness_claude.scrub import REDACTED
from sofa_harness_claude.servicer import AgentHarnessServicer

LIVE_TOKEN = "sk-ant-api03-QWERTYUIOPASDFGHJKLzxcvbnm1234567890"


def _start_frame(session_id: str, turn_id: str = "turn-1", prompt: str = "hello"):
    return harness_pb2.HostTurnFrame(
        start_turn=harness_pb2.StartTurnRequest(
            session_id=session_id, turn_id=turn_id, prompt=prompt
        )
    )


def _event(kind: harness_pb2.SessionEventKind.ValueType, text: str):
    return harness_pb2.SessionEvent(
        event_id=f"ev-{kind}-{text}", timestamp_unix_nano=1, kind=kind, text=text
    )


async def _single_frame_requests(*frames):
    for frame in frames:
        yield frame


async def _drive_turn(
    servicer: AgentHarnessServicer,
    start_frame,
    *,
    host_text='{"ok":true}',
    post_context: str = "",
):
    """Run one turn while answering every host callback the servicer emits.

    The host frame iterator is fed from the plugin outbound stream, which is the
    same coupling the real host uses inside the bidirectional RunTurn stream.
    """
    outbound: asyncio.Queue = asyncio.Queue()

    async def requests():
        yield start_frame
        while True:
            frame = await outbound.get()
            if frame is None:
                return
            which = frame.WhichOneof("payload")
            if which == "pre_tool_use":
                request = frame.pre_tool_use
                yield harness_pb2.HostTurnFrame(
                    pre_tool_use_decision=harness_pb2.PreToolUseDecision(
                        hook_call_id=request.hook_call_id, allow=True
                    )
                )
            elif which == "post_tool_use":
                yield harness_pb2.HostTurnFrame(
                    post_tool_use_ack=harness_pb2.PostToolUseAck(
                        hook_call_id=frame.post_tool_use.hook_call_id,
                        additional_context=post_context,
                    )
                )
            elif which == "invoke_host_tool":
                request = frame.invoke_host_tool
                yield harness_pb2.HostTurnFrame(
                    invoke_host_tool_response=harness_pb2.InvokeHostToolResponse(
                        tool_call_id=request.tool_call_id, text_result_for_llm=host_text
                    )
                )

    frames: list[harness_pb2.PluginTurnFrame] = []
    async for frame in servicer.RunTurn(requests(), None):
        frames.append(frame)
        await outbound.put(frame)
    await outbound.put(None)
    return frames


def _result_of(frames: list[harness_pb2.PluginTurnFrame]) -> harness_pb2.TurnResult:
    results = [f.turn_result for f in frames if f.WhichOneof("payload") == "turn_result"]
    assert len(results) == 1, f"expected exactly one TurnResult, got {len(results)}"
    return results[0]


@pytest.mark.asyncio
async def test_capabilities_declare_anthropic_and_no_mcp_resources():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend(), version="9.9.9")
    caps = await servicer.GetCapabilities(harness_pb2.GetCapabilitiesRequest(), None)

    assert caps.harness_name == "claude"
    assert caps.harness_version == "9.9.9"
    assert caps.protocol_version == 2
    assert list(caps.supported_provider_types) == ["anthropic"]
    assert caps.supports_session_resume is True
    assert caps.supports_session_fork is True
    assert caps.supports_mcp_servers is True
    assert caps.supports_mcp_resources is False
    assert caps.supports_skills is True
    assert caps.deny_feedback_mode == harness_pb2.DENY_FEEDBACK_MODE_INLINE
    assert caps.supports_post_tool_context is True


@pytest.mark.asyncio
async def test_capabilities_publish_the_full_claude_builtin_manifest():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    caps = await servicer.GetCapabilities(harness_pb2.GetCapabilitiesRequest(), None)
    tools = {tool.name: tool for tool in caps.builtin_tools}

    assert len(tools) >= 33
    assert "Read" in tools and tools["Read"].category == harness_pb2.TOOL_CATEGORY_READ
    assert tools["Read"].path_arg_keys == ["file_path"]
    assert "Bash" in tools and tools["Bash"].category == harness_pb2.TOOL_CATEGORY_EXEC
    assert "Write" in tools and tools["Write"].category == harness_pb2.TOOL_CATEGORY_WRITE
    assert "Task" in tools and tools["Task"].category == harness_pb2.TOOL_CATEGORY_META
    assert all(tool.expects_stream_start is False for tool in tools.values())


@pytest.mark.asyncio
async def test_open_session_mints_a_session_id_when_the_host_sends_none():
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(harness_pb2.OpenSessionRequest(), None)

    assert response.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    assert response.session_id == "sess-fake"
    assert response.resumed is False


@pytest.mark.asyncio
async def test_open_session_forwards_every_option_field_to_the_backend():
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend)

    request = harness_pb2.OpenSessionRequest(
        model="model-from-request",
        profile="profile-1",
        reasoning_effort="high",
        system_prompt="be terse",
        working_directory="/tmp/work",
        session_store_directory="/tmp/store",
        permission_mode="read_only",
        harness_env={"ANTHROPIC_BASE_URL": "https://anthropic.test.local"},
        harness_options_json=b'{"max_turns": 2}',
        host_tools=[harness_pb2.HostToolSpec(name="sofa_ping", description="ping")],
        skill_directories=["/skills"],
        skills=["run"],
        disabled_skills=["merge"],
        mcp_servers=[
            harness_pb2.MCPServerConfig(
                name="ext",
                stdio=harness_pb2.MCPStdioTransport(command="/bin/ext"),
            )
        ],
        provider=harness_pb2.ProviderConfig(
            type="anthropic", base_url="https://anthropic.test.local", wire_model="wire-x"
        ),
        context_window_tokens=1000000,
        auto_compact_token_limit=800000,
    )

    await servicer.OpenSession(request, None)

    params = backend.last_params
    assert params is not None
    assert params.model == "model-from-request"
    assert params.profile == "profile-1"
    assert params.reasoning_effort == "high"
    assert params.working_directory == "/tmp/work"
    assert params.session_store_directory == "/tmp/store"
    assert params.harness_env == {"ANTHROPIC_BASE_URL": "https://anthropic.test.local"}
    assert params.harness_options == {"max_turns": 2}
    assert [spec.name for spec in params.host_tools] == ["sofa_ping"]
    assert params.skills == ["run"]
    assert params.disabled_skills == ["merge"]
    assert [server.name for server in params.mcp_servers] == ["ext"]
    assert params.provider is not None and params.provider.wire_model == "wire-x"
    assert params.is_read_only is True
    assert params.context_window_tokens == 1000000
    assert params.auto_compact_token_limit == 800000


@pytest.mark.asyncio
async def test_open_session_rejects_malformed_harness_options_json():
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(harness_options_json=b"{not json"), None
    )

    assert response.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert "harness_options_json" in response.error.message
    assert backend.last_params is None


@pytest.mark.asyncio
async def test_open_session_maps_an_unsupported_provider_to_a_capability_error():
    backend = ScriptedFakeBackend(
        open_error=UnsupportedCapabilityError("provider type 'openai' is not supported")
    )
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(harness_pb2.OpenSessionRequest(), None)

    assert response.error.category == harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
    assert response.error.http_status_code == 400
    assert response.session_id == ""


@pytest.mark.asyncio
async def test_open_session_scrubs_credentials_out_of_backend_errors():
    backend = ScriptedFakeBackend(
        open_error=AuthenticationError(f"401 invalid x-api-key: {LIVE_TOKEN}")
    )
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(harness_pb2.OpenSessionRequest(), None)

    assert response.error.category == harness_pb2.ERROR_CATEGORY_AUTHENTICATION
    assert LIVE_TOKEN not in response.error.message
    assert REDACTED in response.error.message


@pytest.mark.asyncio
async def test_run_turn_streams_events_then_a_terminal_result():
    session = ScriptedFakeSession(
        session_id="sess-1",
        prompt_events=[
            _event(harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA, "hel"),
            _event(harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA, "lo"),
        ],
    )
    servicer = _servicer_with(session)

    frames = await _drive_turn(servicer, _start_frame("sess-1", prompt="hi"))

    events = [f.event for f in frames if f.WhichOneof("payload") == "event"]
    assert [e.text for e in events] == ["hel", "lo"]
    result = _result_of(frames)
    assert result.turn_id == "turn-1"
    assert result.assistant_message_id == "msg-fake"
    assert result.final_content == "fake:hi"
    assert result.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED


@pytest.mark.asyncio
async def test_run_turn_round_trips_host_tool_and_pre_post_hooks():
    session = ScriptedFakeSession(
        session_id="sess-1", tool_requests=[("sofa_complete_work", "tc-1")]
    )
    servicer = _servicer_with(session)

    frames = await _drive_turn(servicer, _start_frame("sess-1"))

    which = [f.WhichOneof("payload") for f in frames]
    # Host callback order: pre hook -> host tool -> post hook -> turn result.
    assert which[-1] == "turn_result"
    assert which.index("pre_tool_use") < which.index("invoke_host_tool") < which.index("post_tool_use")
    host_call = next(f.invoke_host_tool for f in frames if f.WhichOneof("payload") == "invoke_host_tool")
    assert host_call.tool_name == "sofa_complete_work"
    assert _result_of(frames).error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED


class _HookEchoSession:
    """Minimal session that exercises PreToolUse metadata and PostToolUse ack round-trips."""

    def __init__(self, session_id: str = "sess-hooks") -> None:
        self.session_id = session_id
        self.pre_decision: harness_pb2.PreToolUseDecision | None = None
        self.post_ack_context = ""

    async def run_turn(self, turn_id, prompt, callbacks):
        self.pre_decision = await callbacks.pre_tool_use(
            "toolu_bash",
            "Bash",
            b'{"command":"ls -la"}',
            tool_category=harness_pb2.TOOL_CATEGORY_EXEC,
            command_preview="ls -la",
        )
        self.post_ack_context = await callbacks.post_tool_use(
            "toolu_bash", "Bash", True, ""
        )
        return TurnOutcome(assistant_message_id="msg-hooks", final_content="done")

    async def resume(self) -> None:
        return None

    async def read_mcp_resource(self, server_name, uri):
        return []

    async def close(self) -> None:
        return None


@pytest.mark.asyncio
async def test_run_turn_forwards_pre_tool_category_and_post_tool_context():
    session = _HookEchoSession()
    servicer = _servicer_with(session)

    frames = await _drive_turn(
        servicer,
        _start_frame(session.session_id),
        post_context="stay within the read quota",
    )

    pre_frames = [f.pre_tool_use for f in frames if f.WhichOneof("payload") == "pre_tool_use"]
    assert len(pre_frames) == 1
    assert pre_frames[0].tool_name == "Bash"
    assert pre_frames[0].tool_category == harness_pb2.TOOL_CATEGORY_EXEC
    assert pre_frames[0].command_preview == "ls -la"
    assert session.pre_decision is not None and session.pre_decision.allow is True
    assert session.post_ack_context == "stay within the read quota"
    assert _result_of(frames).error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED


class _ClaudePostToolHookSession:
    """Runs the real Claude post-tool hook across the RunTurn stream."""

    def __init__(self, session_id: str = "sess-claude-post-hook") -> None:
        from types import SimpleNamespace

        from conftest import open_params

        from sofa_harness_claude.scrub import Scrubber
        from sofa_harness_claude.sdk_backend import ClaudeAgentSession

        self.session_id = session_id
        self._claude = ClaudeAgentSession(
            session_id,
            open_params(session_id=session_id),
            SimpleNamespace(host_tool_names={}, bridge=None),
            scrubber=Scrubber(),
        )
        self.hook_output: dict | None = None

    async def run_turn(self, turn_id, prompt, callbacks):
        self._claude._callbacks = callbacks
        try:
            self.hook_output = await self._claude._on_post_tool_use(
                {"tool_name": "Read", "tool_response": "ok"}, "toolu-order", None
            )
        finally:
            self._claude._callbacks = None
        return TurnOutcome(assistant_message_id="msg-claude-hook", final_content="done")

    async def resume(self) -> None:
        return None

    async def read_mcp_resource(self, server_name, uri):
        return []

    async def close(self) -> None:
        return None


@pytest.mark.asyncio
async def test_run_turn_awaits_post_tool_ack_before_finishing_turn():
    session = _ClaudePostToolHookSession()
    servicer = _servicer_with(session)

    frames = await _drive_turn(
        servicer,
        _start_frame(session.session_id),
        post_context="budget tail",
    )

    payloads = [frame.WhichOneof("payload") for frame in frames]
    ack_index = payloads.index("post_tool_use")
    result_index = payloads.index("turn_result")
    assert ack_index < result_index
    assert session.hook_output == {
        "hookSpecificOutput": {
            "hookEventName": "PostToolUse",
            "additionalContext": "budget tail",
        }
    }


@pytest.mark.asyncio
async def test_run_turn_rejects_an_unknown_session_with_404():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())

    frames = await _drive_turn(servicer, _start_frame("sess-missing"))
    result = _result_of(frames)

    assert result.error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND
    assert result.error.http_status_code == 404
    assert result.turn_id == "turn-1"


@pytest.mark.asyncio
async def test_run_turn_requires_start_turn_as_the_first_frame():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    stray = harness_pb2.HostTurnFrame(
        post_tool_use_ack=harness_pb2.PostToolUseAck(hook_call_id="hk-1")
    )

    frames = [frame async for frame in servicer.RunTurn(_single_frame_requests(stray), None)]

    result = _result_of(frames)
    assert result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert "StartTurnRequest" in result.error.message


@pytest.mark.asyncio
async def test_run_turn_reports_an_empty_stream_as_an_internal_error():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())

    async def empty():
        return
        yield  # pragma: no cover - keeps this an async generator

    frames = [frame async for frame in servicer.RunTurn(empty(), None)]

    result = _result_of(frames)
    assert result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL


@pytest.mark.asyncio
async def test_run_turn_scrubs_credentials_out_of_a_failed_turn():
    session = ScriptedFakeSession(
        session_id="sess-1",
        fail_with=RuntimeError(f"stream failed for token {LIVE_TOKEN}"),
    )
    servicer = _servicer_with(session)

    frames = await _drive_turn(servicer, _start_frame("sess-1"))
    result = _result_of(frames)

    assert result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert LIVE_TOKEN not in result.error.message
    assert REDACTED in result.error.message


@pytest.mark.asyncio
async def test_abort_turn_cancels_the_active_turn():
    started = asyncio.Event()

    class _BlockingSession(ScriptedFakeSession):
        async def run_turn(self, turn_id, prompt, callbacks):
            started.set()
            await asyncio.sleep(3600)  # pragma: no cover - always cancelled
            return TurnOutcome()

    session = _BlockingSession(session_id="sess-1")
    backend = ScriptedFakeBackend()
    servicer = _servicer_with(session)

    async def requests():
        yield _start_frame("sess-1")
        await asyncio.sleep(3600)

    frames: list[harness_pb2.PluginTurnFrame] = []
    stream = servicer.RunTurn(requests(), None)
    pump = asyncio.create_task(_collect(stream, frames))
    await asyncio.wait_for(started.wait(), timeout=5)

    abort = await servicer.AbortTurn(
        harness_pb2.AbortTurnRequest(session_id="sess-1", turn_id="turn-1"), None
    )
    assert abort.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    await asyncio.wait_for(pump, timeout=5)

    result = _result_of(frames)
    assert result.turn_id == "turn-1"
    assert result.final_content == ""
    assert backend.last_params is None


async def _collect(stream, sink: list) -> None:
    async for frame in stream:
        sink.append(frame)


@pytest.mark.asyncio
async def test_abort_turn_is_harmless_for_unknown_sessions():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())

    abort = await servicer.AbortTurn(
        harness_pb2.AbortTurnRequest(session_id="nope"), None
    )

    assert abort.error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND
    assert abort.error.http_status_code == 404


@pytest.mark.asyncio
async def test_resume_session_delegates_and_404s_unknown_sessions():
    session = ScriptedFakeSession(session_id="sess-1")
    servicer = _servicer_with(session)

    resumed = await servicer.ResumeSession(
        harness_pb2.ResumeSessionRequest(session_id="sess-1"), None
    )
    assert resumed.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    assert session.resumed is True

    missing = await servicer.ResumeSession(
        harness_pb2.ResumeSessionRequest(session_id="sess-missing"), None
    )
    assert missing.error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND
    assert missing.error.http_status_code == 404


@pytest.mark.asyncio
async def test_read_mcp_resource_proxies_to_the_backend():
    session = ScriptedFakeSession(session_id="sess-1")
    servicer = _servicer_with(session)

    response = await servicer.ReadMCPResource(
        harness_pb2.ReadMCPResourceRequest(
            session_id="sess-1", server_name="ext", uri="file:///a.txt"
        ),
        None,
    )
    assert response.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    assert [content.uri for content in response.contents] == ["file:///a.txt"]

    missing = await servicer.ReadMCPResource(
        harness_pb2.ReadMCPResourceRequest(session_id="gone", uri="file:///b.txt"), None
    )
    assert missing.error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND


@pytest.mark.asyncio
async def test_close_session_closes_the_backend_session_and_is_idempotent():
    session = ScriptedFakeSession(session_id="sess-1")
    servicer = _servicer_with(session)

    first = await servicer.CloseSession(harness_pb2.CloseSessionRequest(session_id="sess-1"), None)
    assert first.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    assert session.closed is True

    again = await servicer.CloseSession(harness_pb2.CloseSessionRequest(session_id="sess-1"), None)
    assert again.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED

    # The session is gone from the registry after CloseSession.
    frames = await _drive_turn(servicer, _start_frame("sess-1"))
    assert _result_of(frames).error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND


@pytest.mark.asyncio
async def test_close_all_closes_every_managed_session():
    first = ScriptedFakeSession(session_id="sess-1")
    second = ScriptedFakeSession(session_id="sess-2")
    servicer = _servicer_with(first, second)

    await servicer.close_all()

    assert first.closed is True
    assert second.closed is True


@pytest.mark.asyncio
async def test_close_all_survives_a_backend_that_fails_to_close():
    class _BrokenClose(ScriptedFakeSession):
        async def close(self) -> None:
            raise RuntimeError("close failed")

    servicer = _servicer_with(_BrokenClose(session_id="sess-1"))

    await servicer.close_all()


def _servicer_with(*sessions: ScriptedFakeSession) -> AgentHarnessServicer:
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    for session in sessions:
        servicer._sessions[session.session_id] = _managed(session)
    return servicer


def _managed(session: ScriptedFakeSession):
    from sofa_harness_claude.servicer import _ManagedSession

    return _ManagedSession(
        session_id=session.session_id,
        backend_session=session,
        host_tool_names={"sofa_complete_work"},
    )


@pytest.mark.asyncio
async def test_open_session_forwards_the_native_fork_source():
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(fork_from_session_id="2f1c9a3e-1111-4111-8111-aaaaaaaaaaaa"),
        None,
    )

    assert response.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    assert backend.last_params is not None
    assert backend.last_params.fork_from_session_id == "2f1c9a3e-1111-4111-8111-aaaaaaaaaaaa"
    assert backend.last_params.resume_session_id == ""


@pytest.mark.asyncio
async def test_open_session_rejects_resume_and_fork_together():
    backend = ScriptedFakeBackend()
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(
            resume_session_id="11111111-1111-4111-8111-111111111111",
            fork_from_session_id="22222222-2222-4222-8222-222222222222",
        ),
        None,
    )

    assert response.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert response.error.http_status_code == 400
    assert response.session_id == ""
    assert backend.last_params is None, "mutual exclusion must be rejected before opening a session"


@pytest.mark.asyncio
async def test_open_session_maps_a_session_not_found_fork_to_404():
    from sofa_harness_claude.backend import SessionNotFoundError

    backend = ScriptedFakeBackend(open_error=SessionNotFoundError("no transcript for fork source"))
    servicer = AgentHarnessServicer(backend=backend)

    response = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(fork_from_session_id="33333333-3333-4333-8333-333333333333"),
        None,
    )

    assert response.error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND
    assert response.error.http_status_code == 404


@pytest.mark.asyncio
async def test_run_turn_answers_leading_idle_flush_and_closes_cleanly():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    flush = harness_pb2.HostTurnFrame(
        flush_request=harness_pb2.FlushRequest(flush_id="flush-idle-1")
    )

    frames = [frame async for frame in servicer.RunTurn(_single_frame_requests(flush), None)]

    assert len(frames) == 1
    assert frames[0].WhichOneof("payload") == "flush_ack"
    assert frames[0].flush_ack.flush_id == "flush-idle-1"


@pytest.mark.asyncio
async def test_run_turn_accepts_a_leading_flush_before_start_turn():
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    response = await servicer.OpenSession(harness_pb2.OpenSessionRequest(), None)

    flush = harness_pb2.HostTurnFrame(
        flush_request=harness_pb2.FlushRequest(flush_id="flush-lead-1")
    )
    frames = [
        frame
        async for frame in servicer.RunTurn(
            _single_frame_requests(flush, _start_frame(response.session_id)), None
        )
    ]

    assert frames[0].WhichOneof("payload") == "flush_ack"
    assert frames[0].flush_ack.flush_id == "flush-lead-1"
    result = _result_of(frames)
    assert result.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    assert result.final_content == "fake:hello"


@pytest.mark.asyncio
async def test_abort_then_new_turn_on_same_session_uses_fresh_sdk_client():
    import claude_agent_sdk as sdk
    from conftest import open_params

    from sofa_harness_claude.scrub import Scrubber
    from sofa_harness_claude.sdk_backend import ClaudeAgentSession

    first_started = asyncio.Event()
    clients = []
    options_seen = []

    class _BlockedClient:
        def __init__(self):
            self.queries = []
            self.interrupted = False
            self.disconnected = False

        async def query(self, prompt):
            self.queries.append(prompt)

        async def receive_response(self):
            first_started.set()
            await asyncio.sleep(3600)
            yield None

        async def interrupt(self):
            self.interrupted = True

        async def disconnect(self):
            self.disconnected = True

    class _FreshClient:
        def __init__(self):
            self.queries = []

        async def query(self, prompt):
            self.queries.append(prompt)

        async def receive_response(self):
            yield sdk.AssistantMessage(
                content=[sdk.TextBlock(text="fresh-second-turn")], model="claude-test"
            )

        async def interrupt(self):
            pass

        async def disconnect(self):
            pass

    def factory(options):
        options_seen.append(options)
        client = _BlockedClient() if not clients else _FreshClient()
        clients.append(client)
        return client

    runtime = type(
        "Runtime",
        (),
        {
            "options": sdk.ClaudeAgentOptions(model="claude-test"),
            "host_tool_names": {},
            "bridge": None,
            "reported_window_tokens": 0,
            "effective_auto_compact_limit": 0,
        },
    )()
    session = ClaudeAgentSession(
        "sess-abort",
        open_params(session_id="sess-abort"),
        runtime,
        client_factory=factory,
        scrubber=Scrubber(),
    )
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    servicer._sessions["sess-abort"] = _managed(session)

    async def requests():
        yield _start_frame("sess-abort", "turn-1", "first")
        await asyncio.sleep(3600)

    frames = []
    stream = servicer.RunTurn(requests(), None)
    pump = asyncio.create_task(_collect(stream, frames))
    await asyncio.wait_for(first_started.wait(), timeout=5)
    abort = await servicer.AbortTurn(
        harness_pb2.AbortTurnRequest(session_id="sess-abort", turn_id="turn-1"), None
    )
    assert abort.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    await asyncio.wait_for(pump, timeout=5)
    first_result = _result_of(frames)
    assert first_result.turn_id == "turn-1"
    assert first_result.final_content == ""
    assert clients[0].interrupted is True
    assert clients[0].disconnected is True

    frames_two = await _drive_turn(servicer, _start_frame("sess-abort", "turn-2", "second"))
    second_result = _result_of(frames_two)
    assert second_result.final_content == "fresh-second-turn"
    assert len(clients) == 2
    assert clients[1].queries == ["second"]
    assert options_seen[1].resume == "sess-abort"
    assert options_seen[1].session_id is None


@pytest.mark.asyncio
async def test_flush_request_waits_for_second_tool_observation_before_ack():
    import claude_agent_sdk as sdk
    from conftest import open_params

    from sofa_harness_claude.scrub import Scrubber
    from sofa_harness_claude.sdk_backend import ClaudeAgentSession

    class _TwoToolClient:
        async def query(self, prompt):
            pass

        async def receive_response(self):
            yield sdk.AssistantMessage(
                content=[
                    sdk.ToolUseBlock(id="toolu_one", name="Bash", input={"command": "one"}),
                    sdk.ToolUseBlock(id="toolu_two", name="Bash", input={"command": "two"}),
                ],
                model="claude-test",
            )

        async def interrupt(self):
            pass

        async def disconnect(self):
            pass

    runtime = type(
        "Runtime",
        (),
        {
            "options": sdk.ClaudeAgentOptions(model="claude-test"),
            "host_tool_names": {},
            "bridge": None,
            "reported_window_tokens": 0,
            "effective_auto_compact_limit": 0,
        },
    )()
    session = ClaudeAgentSession(
        "sess-flush",
        open_params(session_id="sess-flush"),
        runtime,
        client_factory=lambda _options: _TwoToolClient(),
        scrubber=Scrubber(),
    )
    servicer = AgentHarnessServicer(backend=ScriptedFakeBackend())
    servicer._sessions["sess-flush"] = _managed(session)

    outbound: asyncio.Queue = asyncio.Queue()
    frames: list[harness_pb2.PluginTurnFrame] = []

    async def requests():
        yield _start_frame("sess-flush", "turn-1", "run")
        sent_flush = False
        pre_seen = 0
        while True:
            frame = await outbound.get()
            if frame is None:
                return
            which = frame.WhichOneof("payload")
            if which == "pre_tool_use":
                request = frame.pre_tool_use
                pre_seen += 1
                yield harness_pb2.HostTurnFrame(
                    pre_tool_use_decision=harness_pb2.PreToolUseDecision(
                        hook_call_id=request.hook_call_id, allow=True
                    )
                )
                if pre_seen == 1 and not sent_flush:
                    sent_flush = True
                    yield harness_pb2.HostTurnFrame(
                        flush_request=harness_pb2.FlushRequest(flush_id="flush-during-tools")
                    )
            elif which == "post_tool_use":
                yield harness_pb2.HostTurnFrame(
                    post_tool_use_ack=harness_pb2.PostToolUseAck(
                        hook_call_id=frame.post_tool_use.hook_call_id
                    )
                )
            elif which == "turn_result":
                return

    async for frame in servicer.RunTurn(requests(), None):
        frames.append(frame)
        await outbound.put(frame)
    await outbound.put(None)

    pre_frames = [
        (index, frame.pre_tool_use)
        for index, frame in enumerate(frames)
        if frame.WhichOneof("payload") == "pre_tool_use"
    ]
    assert [request.tool_call_id for _, request in pre_frames[:2]] == [
        "toolu_one",
        "toolu_two",
    ]
    ack_indices = [
        index for index, frame in enumerate(frames) if frame.WhichOneof("payload") == "flush_ack"
    ]
    assert len(ack_indices) == 1
    assert pre_frames[1][0] < ack_indices[0]
