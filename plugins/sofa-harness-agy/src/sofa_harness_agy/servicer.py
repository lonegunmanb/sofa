"""Async 7-RPC AgentHarnessServicer implementation over grpc.aio."""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import uuid
from collections.abc import AsyncIterator
from dataclasses import dataclass, field
from typing import Any

from sofa.harness.v1 import harness_pb2, harness_pb2_grpc

from sofa_harness_agy import __version__
from sofa_harness_agy.acp_backend import is_isolated_home_env, resolve_window_settings
from sofa_harness_agy.backend import (
    AgentBackend,
    AgentSession,
    HybridBackend,
    SessionOpenParams,
    TurnOutcome,
    classify_exception,
)
from sofa_harness_agy.utf8_guard import sanitize_proto_strings, sanitize_utf8


def _error_detail(
    category: int,
    message: str,
    *,
    http_status_code: int = 0,
) -> harness_pb2.ErrorDetail:
    return harness_pb2.ErrorDetail(
        category=category,
        http_status_code=http_status_code,
        message=sanitize_utf8(message),
    )


@dataclass
class _ActiveTurn:
    turn_id: str
    outbound_queue: asyncio.Queue[harness_pb2.PluginTurnFrame | None] = field(default_factory=asyncio.Queue)
    pending_hooks: dict[str, asyncio.Future[harness_pb2.HostTurnFrame]] = field(default_factory=dict)
    pending_tools: dict[str, asyncio.Future[harness_pb2.InvokeHostToolResponse]] = field(default_factory=dict)
    turn_task: asyncio.Task[None] | None = None
    aborted: bool = False


@dataclass
class _ManagedSession:
    session_id: str
    backend_session: AgentSession
    host_tool_names: set[str]
    turn_lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    active_turn: _ActiveTurn | None = None


class _StreamTurnCallbacks:
    """TurnCallbacks bridging backend events, hooks, and host tools onto RunTurn queue."""

    def __init__(self, turn: _ActiveTurn, loop: asyncio.AbstractEventLoop) -> None:
        self._turn = turn
        self._loop = loop

    async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
        sanitize_proto_strings(event)
        await self._turn.outbound_queue.put(harness_pb2.PluginTurnFrame(event=event))

    async def invoke_host_tool(
        self, tool_call_id: str, tool_name: str, arguments_json: bytes
    ) -> harness_pb2.InvokeHostToolResponse:
        call_id = sanitize_utf8(tool_call_id) or f"tc-{uuid.uuid4().hex[:12]}"
        fut: asyncio.Future[harness_pb2.InvokeHostToolResponse] = self._loop.create_future()
        self._turn.pending_tools[call_id] = fut
        try:
            await self._turn.outbound_queue.put(
                harness_pb2.PluginTurnFrame(
                    invoke_host_tool=harness_pb2.InvokeHostToolRequest(
                        tool_call_id=call_id,
                        tool_name=sanitize_utf8(tool_name),
                        arguments_json=arguments_json,
                    )
                )
            )
            return await fut
        finally:
            self._turn.pending_tools.pop(call_id, None)

    async def pre_tool_use(
        self,
        tool_call_id: str,
        tool_name: str,
        arguments_json: bytes,
        tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        command_preview: str = "",
    ) -> harness_pb2.PreToolUseDecision:
        hook_id = f"hk-pre-{uuid.uuid4().hex[:12]}"
        fut: asyncio.Future[harness_pb2.HostTurnFrame] = self._loop.create_future()
        self._turn.pending_hooks[hook_id] = fut
        try:
            await self._turn.outbound_queue.put(
                harness_pb2.PluginTurnFrame(
                    pre_tool_use=harness_pb2.PreToolUseRequest(
                        hook_call_id=hook_id,
                        tool_call_id=sanitize_utf8(tool_call_id),
                        tool_name=sanitize_utf8(tool_name),
                        arguments_json=arguments_json,
                        tool_category=tool_category,
                        command_preview=sanitize_utf8(command_preview),
                    )
                )
            )
            frame = await fut
            return frame.pre_tool_use_decision
        finally:
            self._turn.pending_hooks.pop(hook_id, None)

    async def post_tool_use(
        self,
        tool_call_id: str,
        tool_name: str,
        succeeded: bool,
        error_message: str,
        command_preview: str = "",
        exit_code: int | None = None,
    ) -> str:
        hook_id = f"hk-post-{uuid.uuid4().hex[:12]}"
        fut: asyncio.Future[harness_pb2.HostTurnFrame] = self._loop.create_future()
        self._turn.pending_hooks[hook_id] = fut
        try:
            await self._turn.outbound_queue.put(
                harness_pb2.PluginTurnFrame(
                    post_tool_use=harness_pb2.PostToolUseRequest(
                        hook_call_id=hook_id,
                        tool_call_id=sanitize_utf8(tool_call_id),
                        tool_name=sanitize_utf8(tool_name),
                        succeeded=succeeded,
                        error_message=sanitize_utf8(error_message),
                        command_preview=sanitize_utf8(command_preview),
                        exit_code=exit_code if exit_code is not None else 0,
                        has_exit_code=exit_code is not None,
                    )
                )
            )
            frame = await fut
            if frame.WhichOneof("payload") != "post_tool_use_ack":
                return ""
            return frame.post_tool_use_ack.additional_context
        finally:
            self._turn.pending_hooks.pop(hook_id, None)


class AgentHarnessServicer(harness_pb2_grpc.AgentHarnessServicer):
    """Implements all 7 RPCs of sofa.harness.v1.AgentHarness."""

    def __init__(self, backend: AgentBackend | None = None, version: str = __version__) -> None:
        self._backend: AgentBackend = backend or HybridBackend()
        self._version = version
        self._sessions: dict[str, _ManagedSession] = {}

    async def GetCapabilities(
        self, request: harness_pb2.GetCapabilitiesRequest, context: Any
    ) -> harness_pb2.GetCapabilitiesResponse:
        isolated = is_isolated_home_env(dict(os.environ))
        deny_feedback_mode = (
            harness_pb2.DENY_FEEDBACK_MODE_INLINE
            if isolated
            else harness_pb2.DENY_FEEDBACK_MODE_BLIND
        )
        return harness_pb2.GetCapabilitiesResponse(
            harness_name="agy",
            harness_version=sanitize_utf8(self._version),
            protocol_version=1,
            supported_provider_types=[],
            supports_session_resume=True,
            supports_mcp_servers=True,
            supports_mcp_resources=False,
            supports_skills=True,
            supports_session_fork=False,
            deny_feedback_mode=deny_feedback_mode,
            supports_post_tool_context=False,
        )

    async def OpenSession(
        self, request: harness_pb2.OpenSessionRequest, context: Any
    ) -> harness_pb2.OpenSessionResponse:
        if request.fork_from_session_id.strip():
            return harness_pb2.OpenSessionResponse(
                error=_error_detail(
                    harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
                    "agy harness does not support native session fork",
                    http_status_code=422,
                )
            )

        if request.HasField("provider") and request.provider.type.strip():
            return harness_pb2.OpenSessionResponse(
                error=_error_detail(
                    harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
                    f"agy harness does not support external provider {request.provider.type!r}",
                    http_status_code=400,
                )
            )

        harness_options: dict[str, Any] = {}
        if request.harness_options_json:
            try:
                loaded = json.loads(request.harness_options_json.decode("utf-8"))
                if isinstance(loaded, dict):
                    harness_options = loaded
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                return harness_pb2.OpenSessionResponse(
                    error=_error_detail(
                        harness_pb2.ERROR_CATEGORY_INTERNAL,
                        f"invalid harness_options_json: {exc}",
                    )
                )

        context_window_tokens, auto_compact_token_limit = resolve_window_settings(
            request.context_window_tokens,
            request.auto_compact_token_limit,
            harness_options,
        )
        params = SessionOpenParams(
            session_id=request.session_id,
            resume_session_id=request.resume_session_id,
            model=request.model,
            profile=request.profile,
            reasoning_effort=request.reasoning_effort,
            system_prompt=request.system_prompt,
            working_directory=request.working_directory,
            session_store_directory=request.session_store_directory,
            permission_mode=request.permission_mode,
            harness_env=dict(request.harness_env),
            harness_options=harness_options,
            host_tools=list(request.host_tools),
            available_tools_configured=request.HasField("available_tools") and request.available_tools.configured,
            available_tools=list(request.available_tools.names) if request.HasField("available_tools") else [],
            excluded_tools_configured=request.HasField("excluded_tools") and request.excluded_tools.configured,
            excluded_tools=list(request.excluded_tools.names) if request.HasField("excluded_tools") else [],
            skill_directories=list(request.skill_directories),
            skills=list(request.skills),
            disabled_skills=list(request.disabled_skills),
            mcp_servers=list(request.mcp_servers),
            context_window_tokens=context_window_tokens,
            auto_compact_token_limit=auto_compact_token_limit,
        )

        try:
            sess_id, resumed, backend_session = await self._backend.open_session(params)
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults to ErrorDetail
            return harness_pb2.OpenSessionResponse(error=classify_exception(exc))

        sess_id = sanitize_utf8(sess_id)

        displaced = self._sessions.get(sess_id)
        if displaced is not None and displaced.backend_session is not backend_session:
            with contextlib.suppress(Exception):
                await displaced.backend_session.close()

        self._sessions[sess_id] = _ManagedSession(
            session_id=sess_id,
            backend_session=backend_session,
            host_tool_names={spec.name for spec in params.host_tools},
        )
        return harness_pb2.OpenSessionResponse(session_id=sanitize_utf8(sess_id), resumed=resumed)

    async def RunTurn(
        self,
        request_iterator: AsyncIterator[harness_pb2.HostTurnFrame],
        context: Any,
    ) -> AsyncIterator[harness_pb2.PluginTurnFrame]:
        req_iter = aiter(request_iterator)
        try:
            first_frame = await anext(req_iter)
        except StopAsyncIteration:
            yield harness_pb2.PluginTurnFrame(
                turn_result=harness_pb2.TurnResult(
                    error=_error_detail(
                        harness_pb2.ERROR_CATEGORY_INTERNAL,
                        "RunTurn stream closed before StartTurnRequest",
                    )
                )
            )
            return

        if first_frame.WhichOneof("payload") != "start_turn":
            yield harness_pb2.PluginTurnFrame(
                turn_result=harness_pb2.TurnResult(
                    error=_error_detail(
                        harness_pb2.ERROR_CATEGORY_INTERNAL,
                        "first RunTurn frame must be StartTurnRequest",
                    )
                )
            )
            return

        start = first_frame.start_turn
        session = self._sessions.get(start.session_id)
        if session is None:
            yield harness_pb2.PluginTurnFrame(
                turn_result=harness_pb2.TurnResult(
                    turn_id=sanitize_utf8(start.turn_id),
                    error=_error_detail(
                        harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                        f"session not found: {start.session_id}",
                        http_status_code=404,
                    ),
                )
            )
            return

        async with session.turn_lock:
            loop = asyncio.get_running_loop()
            turn = _ActiveTurn(turn_id=start.turn_id)
            session.active_turn = turn
            callbacks = _StreamTurnCallbacks(turn, loop)

            async def _read_host_frames() -> None:
                try:
                    async for frame in req_iter:
                        which = frame.WhichOneof("payload")
                        if which == "pre_tool_use_decision":
                            hc_id = frame.pre_tool_use_decision.hook_call_id
                            fut = turn.pending_hooks.get(hc_id)
                            if fut is not None and not fut.done():
                                fut.set_result(frame)
                        elif which == "post_tool_use_ack":
                            hc_id = frame.post_tool_use_ack.hook_call_id
                            fut = turn.pending_hooks.get(hc_id)
                            if fut is not None and not fut.done():
                                fut.set_result(frame)
                        elif which == "invoke_host_tool_response":
                            resp = frame.invoke_host_tool_response
                            fut = turn.pending_tools.get(resp.tool_call_id)
                            if fut is not None and not fut.done():
                                fut.set_result(resp)
                except asyncio.CancelledError:
                    raise
                except Exception as exc:  # noqa: BLE001 - propagate stream faults to pending calls
                    for fut in list(turn.pending_hooks.values()):
                        if not fut.done():
                            fut.set_exception(exc)
                    for fut in list(turn.pending_tools.values()):
                        if not fut.done():
                            fut.set_exception(exc)

            finalized = False

            def _finish_turn(
                outcome: TurnOutcome | None,
                err_detail: harness_pb2.ErrorDetail | None,
            ) -> None:
                nonlocal finalized
                if finalized:
                    return
                finalized = True

                with contextlib.suppress(BaseException):
                    for fut in list(turn.pending_hooks.values()):
                        if not fut.done():
                            fut.cancel()
                    for fut in list(turn.pending_tools.values()):
                        if not fut.done():
                            fut.cancel()

                try:
                    result_msg = harness_pb2.TurnResult(
                        turn_id=sanitize_utf8(start.turn_id),
                        assistant_message_id=sanitize_utf8(
                            outcome.assistant_message_id if outcome else ""
                        ),
                        final_content=sanitize_utf8(outcome.final_content if outcome else ""),
                        error=err_detail,
                    )
                    sanitize_proto_strings(result_msg)
                    turn.outbound_queue.put_nowait(
                        harness_pb2.PluginTurnFrame(turn_result=result_msg)
                    )
                except BaseException:  # noqa: BLE001 - finalizer must never deadlock RunTurn
                    fallback_result = harness_pb2.TurnResult(
                        turn_id=sanitize_utf8(start.turn_id),
                        error=_error_detail(
                            harness_pb2.ERROR_CATEGORY_INTERNAL,
                            "turn result finalization failed",
                        ),
                    )
                    with contextlib.suppress(BaseException):
                        turn.outbound_queue.put_nowait(
                            harness_pb2.PluginTurnFrame(turn_result=fallback_result)
                        )
                finally:
                    with contextlib.suppress(BaseException):
                        turn.outbound_queue.put_nowait(None)

            def _on_turn_task_done(task: asyncio.Task[None]) -> None:
                if finalized:
                    return
                try:
                    if task.cancelled():
                        err_detail = classify_exception(asyncio.CancelledError(), aborted=True)
                    else:
                        exc = task.exception()
                        err_detail = (
                            classify_exception(exc, aborted=turn.aborted)
                            if exc is not None
                            else _error_detail(
                                harness_pb2.ERROR_CATEGORY_INTERNAL,
                                "turn ended before finalizing",
                            )
                        )
                except BaseException:  # noqa: BLE001 - callback must always publish terminal frames
                    err_detail = _error_detail(
                        harness_pb2.ERROR_CATEGORY_INTERNAL,
                        "turn result finalization failed",
                    )
                _finish_turn(None, err_detail)

            async def _execute_turn() -> None:
                outcome: TurnOutcome | None = None
                err_detail: harness_pb2.ErrorDetail | None = None
                try:
                    outcome = await session.backend_session.run_turn(start.turn_id, start.prompt, callbacks)
                except asyncio.CancelledError as exc:
                    err_detail = classify_exception(exc, aborted=True)
                except Exception as exc:  # noqa: BLE001 - turn boundary maps backend faults
                    err_detail = classify_exception(exc, aborted=turn.aborted)
                finally:
                    _finish_turn(outcome, err_detail)

            reader_task = asyncio.create_task(_read_host_frames())
            turn_task = asyncio.create_task(_execute_turn())
            turn.turn_task = turn_task
            turn_task.add_done_callback(_on_turn_task_done)

            try:
                while True:
                    frame = await turn.outbound_queue.get()
                    if frame is None:
                        break
                    yield frame
            finally:
                if not turn_task.done():
                    turn_task.cancel()
                    await asyncio.gather(turn_task, return_exceptions=True)
                if not reader_task.done():
                    reader_task.cancel()
                    await asyncio.gather(reader_task, return_exceptions=True)
                if session.active_turn is turn:
                    session.active_turn = None

    async def AbortTurn(
        self, request: harness_pb2.AbortTurnRequest, context: Any
    ) -> harness_pb2.AbortTurnResponse:
        session = self._sessions.get(request.session_id)
        if session is None:
            return harness_pb2.AbortTurnResponse(
                error=_error_detail(
                    harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                    f"session not found: {request.session_id}",
                    http_status_code=404,
                )
            )
        turn = session.active_turn
        if turn is not None and (not request.turn_id or turn.turn_id == request.turn_id):
            turn.aborted = True
            if turn.turn_task is not None and not turn.turn_task.done():
                turn.turn_task.cancel()
        return harness_pb2.AbortTurnResponse()

    async def ResumeSession(
        self, request: harness_pb2.ResumeSessionRequest, context: Any
    ) -> harness_pb2.ResumeSessionResponse:
        session = self._sessions.get(request.session_id)
        if session is None:
            return harness_pb2.ResumeSessionResponse(
                error=_error_detail(
                    harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                    f"session not found: {request.session_id}",
                    http_status_code=404,
                )
            )
        try:
            await session.backend_session.resume()
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults to ErrorDetail
            return harness_pb2.ResumeSessionResponse(error=classify_exception(exc))
        return harness_pb2.ResumeSessionResponse()

    async def ReadMCPResource(
        self, request: harness_pb2.ReadMCPResourceRequest, context: Any
    ) -> harness_pb2.ReadMCPResourceResponse:
        session = self._sessions.get(request.session_id)
        if session is None:
            return harness_pb2.ReadMCPResourceResponse(
                error=_error_detail(
                    harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                    f"session not found: {request.session_id}",
                    http_status_code=404,
                )
            )
        try:
            contents = await session.backend_session.read_mcp_resource(request.server_name, request.uri)
            for content in contents:
                sanitize_proto_strings(content)
            return harness_pb2.ReadMCPResourceResponse(contents=contents)
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults to ErrorDetail
            return harness_pb2.ReadMCPResourceResponse(error=classify_exception(exc))

    async def CloseSession(
        self, request: harness_pb2.CloseSessionRequest, context: Any
    ) -> harness_pb2.CloseSessionResponse:
        session = self._sessions.pop(request.session_id, None)
        if session is None:
            return harness_pb2.CloseSessionResponse()
        try:
            await session.backend_session.close()
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults to ErrorDetail
            return harness_pb2.CloseSessionResponse(error=classify_exception(exc))
        return harness_pb2.CloseSessionResponse()

    async def close_all(self) -> None:
        """Close all remaining managed sessions during plugin Shutdown."""
        sessions = list(self._sessions.values())
        self._sessions.clear()
        for session in sessions:
            with contextlib.suppress(Exception):
                await session.backend_session.close()
