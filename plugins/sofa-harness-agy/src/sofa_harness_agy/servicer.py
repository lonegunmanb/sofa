"""Async 7-RPC nib.harness.v2 AgentHarnessServicer implementation over grpc.aio."""

from __future__ import annotations

import asyncio
import contextlib
import json
import logging
import os
from collections.abc import AsyncIterator
from dataclasses import dataclass, field
from typing import Any

from nib_harness_sdk import (
    AsyncPipeQueue,
    AsyncTurnForwarder,
    BaseHarnessServicer,
    BuiltinTool,
    build_capabilities,
    harness_pb2,
)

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
from sofa_harness_agy.scrub import Scrubber, default_scrubber
from sofa_harness_agy.utf8_guard import sanitize_proto_strings, sanitize_utf8

logger = logging.getLogger(__name__)

# Bound plain-text SessionEvent fields at the TurnForwarder choke point after
# secrets are scrubbed.
MAX_EVENT_FIELD_BYTES = 16384

_AGY_PATH_KEYS = ("path", "Path", "AbsolutePath", "file_path", "filePath", "target_file")
_AGY_MOVE_PATH_KEYS = ("Source", "Destination", "path", "Path", "AbsolutePath")


def _builtin_tools() -> tuple[BuiltinTool, ...]:
    read_names = (
        "view_file",
        "read_file",
        "grep_search",
        "find_by_name",
        "list_dir",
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
    write_names = (
        "write_file",
        "edit_file",
        "create_file",
        "delete_file",
        "write_to_file",
        "replace_file_content",
        "multi_replace_file_content",
        "client_create_file",
        "edit_notebook",
        "notebook_edit",
        "delete_directory",
        "move",
        "generate_image",
    )
    exec_names = (
        "run_command",
        "bash",
        "sh",
        "send_command_input",
        "shell_exec",
        "execute_notebook",
        "notebook_execution",
        "run_workflow",
    )
    meta_names = (
        "ask_question",
        "call_mcp_tool",
        "list_mcp_resources",
        "read_mcp_resource",
        "finish",
        "invoke_subagent",
        "schedule",
    )
    tools: list[BuiltinTool] = []
    for name in read_names:
        tools.append(BuiltinTool(name, "READ", path_arg_keys=_AGY_PATH_KEYS))
    for name in write_names:
        keys = _AGY_MOVE_PATH_KEYS if name == "move" else _AGY_PATH_KEYS
        tools.append(BuiltinTool(name, "WRITE", path_arg_keys=keys))
    for name in exec_names:
        tools.append(BuiltinTool(name, "EXEC", path_arg_keys=_AGY_PATH_KEYS))
    for name in meta_names:
        tools.append(BuiltinTool(name, "META"))
    return tuple(tools)


AGY_BUILTIN_TOOLS: tuple[BuiltinTool, ...] = _builtin_tools()


def _build_capabilities(version: str) -> harness_pb2.GetCapabilitiesResponse:
    isolated = is_isolated_home_env(dict(os.environ))
    return build_capabilities(
        harness_name="agy",
        harness_version=sanitize_utf8(version),
        builtin_tools=AGY_BUILTIN_TOOLS,
        supported_provider_types=[],
        protocol_version=2,
        supports_session_resume=True,
        supports_session_fork=False,
        supports_mcp_servers=True,
        supports_mcp_resources=False,
        supports_skills=True,
        deny_feedback_mode=(
            harness_pb2.DENY_FEEDBACK_MODE_INLINE
            if isolated
            else harness_pb2.DENY_FEEDBACK_MODE_BLIND
        ),
        supports_post_tool_context=False,
    )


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
class _ManagedSession:
    session_id: str
    backend_session: AgentSession
    host_tool_names: set[str]
    host_tool_namespace: str = ""
    turn_lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    abort_event: asyncio.Event | None = None
    active_turn_id: str = ""
    pending_abort_turn_id: str = ""
    aborted: bool = False
    scrubber: Scrubber | None = None


def _session_scrubber(backend_session: Any) -> Scrubber:
    for attr in ("_scrubber", "scrubber"):
        candidate = getattr(backend_session, attr, None)
        if candidate is not None:
            return candidate
    return default_scrubber()


class _ForwarderTurnCallbacks:
    """TurnCallbacks bridging backend hooks/tools/events onto AsyncTurnForwarder."""

    def __init__(self, forwarder: AsyncTurnForwarder) -> None:
        self._forwarder = forwarder
        self.stream_queue = AsyncPipeQueue(self._send_stream_item, name="agy-acp-stream")
        forwarder.register_pipe_queue(self.stream_queue)

    async def _send_stream_item(self, item: Any) -> None:
        kind = item[0]
        if kind == "event":
            event = item[1]
            sanitize_proto_strings(event)
            await self._forwarder.emit_event(event)
            return
        if kind == "pre":
            payload, future = item[1], item[2]
            try:
                decision = await self._forwarder.observe_pre_tool(
                    sanitize_utf8(str(payload.get("tool_name", ""))),
                    tool_call_id=sanitize_utf8(str(payload.get("tool_call_id", ""))),
                    arguments_json=payload.get("arguments_json", b""),
                    tool_category=int(
                        payload.get(
                            "tool_category", harness_pb2.TOOL_CATEGORY_UNSPECIFIED
                        )
                    ),
                    command_preview=sanitize_utf8(str(payload.get("command_preview", ""))),
                    channel=int(
                        payload.get(
                            "channel", harness_pb2.OBSERVATION_CHANNEL_STREAM
                        )
                    ),
                    subagent_id=sanitize_utf8(str(payload.get("subagent_id", ""))),
                )
            except BaseException as exc:
                if not future.done():
                    future.set_exception(exc)
                raise
            if not future.done():
                future.set_result(decision)
            return
        if kind == "post":
            payload, future = item[1], item[2]
            try:
                ack = await self._forwarder.observe_post_tool(
                    sanitize_utf8(str(payload.get("tool_name", ""))),
                    tool_call_id=sanitize_utf8(str(payload.get("tool_call_id", ""))),
                    succeeded=bool(payload.get("succeeded", True)),
                    error_message=sanitize_utf8(str(payload.get("error_message", ""))),
                    command_preview=sanitize_utf8(str(payload.get("command_preview", ""))),
                    exit_code=int(payload.get("exit_code", 0)),
                    has_exit_code=bool(payload.get("has_exit_code", False)),
                    channel=int(
                        payload.get(
                            "channel", harness_pb2.OBSERVATION_CHANNEL_STREAM
                        )
                    ),
                    subagent_id=sanitize_utf8(str(payload.get("subagent_id", ""))),
                    arguments_json=payload.get("arguments_json", b""),
                )
            except BaseException as exc:
                if not future.done():
                    future.set_exception(exc)
                raise
            if not future.done():
                future.set_result(str(getattr(ack, "additional_context", "") or ""))
            return
        raise ValueError(f"unknown stream queue item kind {kind!r}")

    async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
        sanitize_proto_strings(event)
        await self._forwarder.emit_event(event)

    async def invoke_host_tool(
        self, tool_call_id: str, tool_name: str, arguments_json: bytes
    ) -> harness_pb2.InvokeHostToolResponse:
        return await self._forwarder.invoke_host_tool(
            sanitize_utf8(tool_name),
            arguments_json,
            sanitize_utf8(tool_call_id),
        )

    async def pre_tool_use(
        self,
        tool_call_id: str,
        tool_name: str,
        arguments_json: bytes,
        *,
        tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        command_preview: str = "",
        channel: int = harness_pb2.OBSERVATION_CHANNEL_HOOK,
        subagent_id: str = "",
    ) -> harness_pb2.PreToolUseDecision:
        return await self._forwarder.observe_pre_tool(
            sanitize_utf8(tool_name),
            tool_call_id=sanitize_utf8(tool_call_id),
            arguments_json=arguments_json,
            tool_category=tool_category,
            command_preview=sanitize_utf8(command_preview),
            channel=channel,
            subagent_id=sanitize_utf8(subagent_id),
        )

    async def post_tool_use(
        self,
        tool_call_id: str,
        tool_name: str,
        succeeded: bool,
        error_message: str,
        *,
        channel: int = harness_pb2.OBSERVATION_CHANNEL_HOOK,
        subagent_id: str = "",
        arguments_json: bytes = b"",
        command_preview: str = "",
        exit_code: int = 0,
        has_exit_code: bool = False,
    ) -> str:
        ack = await self._forwarder.observe_post_tool(
            sanitize_utf8(tool_name),
            tool_call_id=sanitize_utf8(tool_call_id),
            succeeded=succeeded,
            error_message=sanitize_utf8(error_message),
            command_preview=sanitize_utf8(command_preview),
            exit_code=exit_code,
            has_exit_code=has_exit_code,
            channel=channel,
            subagent_id=sanitize_utf8(subagent_id),
            arguments_json=arguments_json,
        )
        return str(getattr(ack, "additional_context", "") or "")


class AgentHarnessServicer(BaseHarnessServicer):
    """Implements all 7 RPCs of nib.harness.v2.AgentHarness."""

    def __init__(
        self,
        backend: AgentBackend | None = None,
        version: str = __version__,
    ) -> None:
        super().__init__(capabilities=_build_capabilities(version))
        self._backend: AgentBackend = backend or HybridBackend()
        self._version = version
        self._sessions: dict[str, _ManagedSession] = {}

    async def GetCapabilities(
        self, request: harness_pb2.GetCapabilitiesRequest, context: Any
    ) -> harness_pb2.GetCapabilitiesResponse:
        self.capabilities = _build_capabilities(self._version)
        return self.capabilities

    @staticmethod
    def _classify(exc: BaseException, *, aborted: bool = False) -> harness_pb2.ErrorDetail:
        detail = classify_exception(exc, aborted=aborted)
        detail.message = sanitize_utf8(detail.message)
        return detail

    async def OpenSession(
        self, request: harness_pb2.OpenSessionRequest, context: Any
    ) -> harness_pb2.OpenSessionResponse:
        fork_from_session_id = (request.fork_from_session_id or "").strip()
        if fork_from_session_id:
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
            fork_from_session_id=fork_from_session_id,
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
            available_tools_configured=request.HasField("available_tools")
            and request.available_tools.configured,
            available_tools=list(request.available_tools.names)
            if request.HasField("available_tools")
            else [],
            excluded_tools_configured=request.HasField("excluded_tools")
            and request.excluded_tools.configured,
            excluded_tools=list(request.excluded_tools.names)
            if request.HasField("excluded_tools")
            else [],
            skill_directories=list(request.skill_directories),
            skills=list(request.skills),
            disabled_skills=list(request.disabled_skills),
            mcp_servers=list(request.mcp_servers),
            context_window_tokens=context_window_tokens,
            auto_compact_token_limit=auto_compact_token_limit,
            provider=request.provider if request.HasField("provider") else None,
            host_tool_namespace=request.host_tool_namespace,
        )

        try:
            sess_id, resumed, backend_session = await self._backend.open_session(params)
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults
            return harness_pb2.OpenSessionResponse(error=self._classify(exc))

        sess_id = sanitize_utf8(sess_id)

        displaced = self._sessions.get(sess_id)
        if displaced is not None and displaced.backend_session is not backend_session:
            with contextlib.suppress(Exception):
                await displaced.backend_session.close()

        self._sessions[sess_id] = _ManagedSession(
            session_id=sess_id,
            backend_session=backend_session,
            host_tool_names={spec.name for spec in params.host_tools},
            host_tool_namespace=params.host_tool_namespace,
            scrubber=_session_scrubber(backend_session),
        )
        return harness_pb2.OpenSessionResponse(
            session_id=sanitize_utf8(sess_id), resumed=resumed
        )

    async def RunTurn(
        self,
        request_iterator: AsyncIterator[harness_pb2.HostTurnFrame],
        context: Any,
    ) -> AsyncIterator[harness_pb2.PluginTurnFrame]:
        req_iter = aiter(request_iterator)
        first_frame: harness_pb2.HostTurnFrame | None = None
        saw_flush = False
        while first_frame is None:
            try:
                frame = await anext(req_iter)
            except StopAsyncIteration:
                if saw_flush:
                    return
                yield harness_pb2.PluginTurnFrame(
                    turn_result=harness_pb2.TurnResult(
                        error=_error_detail(
                            harness_pb2.ERROR_CATEGORY_INTERNAL,
                            "RunTurn stream closed before StartTurnRequest",
                        )
                    )
                )
                return

            payload_kind = frame.WhichOneof("payload")
            if payload_kind == "flush_request":
                saw_flush = True
                yield harness_pb2.PluginTurnFrame(
                    flush_ack=harness_pb2.FlushAck(
                        flush_id=sanitize_utf8(frame.flush_request.flush_id)
                    )
                )
                continue
            if payload_kind != "start_turn":
                yield harness_pb2.PluginTurnFrame(
                    turn_result=harness_pb2.TurnResult(
                        error=_error_detail(
                            harness_pb2.ERROR_CATEGORY_INTERNAL,
                            "first RunTurn frame must be StartTurnRequest",
                        )
                    )
                )
                return
            first_frame = frame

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

        async def _first_then_rest() -> AsyncIterator[harness_pb2.HostTurnFrame]:
            yield first_frame
            async for frame in req_iter:
                yield frame

        async with session.turn_lock:
            abort_event = asyncio.Event()
            if session.pending_abort_turn_id == start.turn_id:
                abort_event.set()
                session.pending_abort_turn_id = ""
            session.abort_event = abort_event
            session.active_turn_id = start.turn_id
            session.aborted = abort_event.is_set()
            forwarder_holder: list[AsyncTurnForwarder] = []

            async def _on_start_turn(start_req: harness_pb2.StartTurnRequest) -> None:
                forwarder = forwarder_holder[0]
                if abort_event.is_set():
                    detail = self._classify(asyncio.CancelledError(), aborted=True)
                    await forwarder.finish_turn(
                        turn_id=sanitize_utf8(start_req.turn_id),
                        error=detail,
                    )
                    return
                callbacks = _ForwarderTurnCallbacks(forwarder)
                run_task = asyncio.create_task(
                    session.backend_session.run_turn(
                        start_req.turn_id, start_req.prompt, callbacks
                    )
                )
                abort_wait = asyncio.create_task(abort_event.wait())
                try:
                    done, _ = await asyncio.wait(
                        {run_task, abort_wait}, return_when=asyncio.FIRST_COMPLETED
                    )
                    if abort_wait in done and not run_task.done():
                        await self._interrupt_backend(session.backend_session)
                        run_task.cancel()
                        await asyncio.gather(run_task, return_exceptions=True)
                        await self._reset_backend_after_abort(session.backend_session)
                        detail = self._classify(
                            asyncio.CancelledError(), aborted=True
                        )
                        await forwarder.finish_turn(
                            turn_id=sanitize_utf8(start_req.turn_id),
                            error=detail,
                        )
                        return
                    try:
                        outcome = run_task.result()
                    except asyncio.CancelledError:
                        detail = self._classify(
                            asyncio.CancelledError(), aborted=True
                        )
                        await forwarder.finish_turn(
                            turn_id=sanitize_utf8(start_req.turn_id),
                            error=detail,
                        )
                        return
                    except Exception as exc:  # noqa: BLE001 - turn boundary maps backend faults
                        detail = self._classify(exc, aborted=session.aborted)
                        await forwarder.finish_turn(
                            turn_id=sanitize_utf8(start_req.turn_id),
                            error=detail,
                        )
                        return
                    await self._finish_success(forwarder, start_req.turn_id, outcome)
                finally:
                    if not abort_wait.done():
                        abort_wait.cancel()
                    with contextlib.suppress(BaseException):
                        await abort_wait
                    if not run_task.done():
                        run_task.cancel()
                        await asyncio.gather(run_task, return_exceptions=True)

            async def _drain_backend_observations() -> None:
                drain = getattr(session.backend_session, "drain_observations", None)
                if not callable(drain):
                    return
                result = drain()
                if asyncio.iscoroutine(result):
                    await result

            flush_tasks: set[asyncio.Task[None]] = set()

            async def _handle_flush(flush_id: str) -> None:
                try:
                    await forwarder.flush_barrier()
                    await forwarder.send_flush_ack(flush_id)
                except asyncio.CancelledError:
                    raise
                except Exception:
                    logger.exception("flush request handling failed")

            forwarder = AsyncTurnForwarder(
                host_tool_namespace=session.host_tool_namespace,
                on_start_turn=_on_start_turn,
                pre_flush_hook=_drain_backend_observations,
                scrubber=session.scrubber or default_scrubber(),
                max_field_bytes=MAX_EVENT_FIELD_BYTES,
            )
            forwarder_holder.append(forwarder)

            async def _intercept_flushes(
                frames: AsyncIterator[harness_pb2.HostTurnFrame],
            ) -> AsyncIterator[harness_pb2.HostTurnFrame]:
                async for frame in frames:
                    if frame.WhichOneof("payload") == "flush_request":
                        task = asyncio.get_running_loop().create_task(
                            _handle_flush(sanitize_utf8(frame.flush_request.flush_id))
                        )
                        flush_tasks.add(task)
                        task.add_done_callback(flush_tasks.discard)
                        continue
                    yield frame

            try:
                async for frame in forwarder.run_turn_stream(
                    _intercept_flushes(_first_then_rest())
                ):
                    yield frame
            finally:
                for task in list(flush_tasks):
                    if not task.done():
                        task.cancel()
                if flush_tasks:
                    await asyncio.gather(*list(flush_tasks), return_exceptions=True)
                await forwarder.close()
                if session.abort_event is abort_event:
                    session.abort_event = None
                    session.active_turn_id = ""
                if session.pending_abort_turn_id == start.turn_id:
                    session.pending_abort_turn_id = ""

    async def _finish_success(
        self,
        forwarder: AsyncTurnForwarder,
        turn_id: str,
        outcome: TurnOutcome,
    ) -> None:
        result = harness_pb2.TurnResult(
            turn_id=sanitize_utf8(turn_id),
            assistant_message_id=sanitize_utf8(outcome.assistant_message_id),
            final_content=sanitize_utf8(outcome.final_content),
        )
        sanitize_proto_strings(result)
        await forwarder.finish_turn(result)

    @staticmethod
    async def _interrupt_backend(backend_session: AgentSession) -> None:
        abort = getattr(backend_session, "abort_turn", None)
        if callable(abort):
            with contextlib.suppress(Exception):
                result = abort()
                if asyncio.iscoroutine(result):
                    await result
            return
        interrupt = getattr(backend_session, "interrupt", None)
        if not callable(interrupt):
            return
        with contextlib.suppress(Exception):
            result = interrupt()
            if asyncio.iscoroutine(result):
                await result

    @staticmethod
    async def _reset_backend_after_abort(backend_session: AgentSession) -> None:
        reset = getattr(backend_session, "reset_after_abort", None)
        if not callable(reset):
            return
        with contextlib.suppress(Exception):
            result = reset()
            if asyncio.iscoroutine(result):
                await result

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
        if session.active_turn_id:
            if not request.turn_id or session.active_turn_id == request.turn_id:
                session.aborted = True
                abort_event = session.abort_event
                if abort_event is not None:
                    abort_event.set()
        elif request.turn_id:
            session.pending_abort_turn_id = request.turn_id
        else:
            session.aborted = True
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
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults
            return harness_pb2.ResumeSessionResponse(error=self._classify(exc))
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
            contents = await session.backend_session.read_mcp_resource(
                request.server_name, request.uri
            )
            for content in contents:
                sanitize_proto_strings(content)
            return harness_pb2.ReadMCPResourceResponse(contents=contents)
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults
            return harness_pb2.ReadMCPResourceResponse(error=self._classify(exc))

    async def CloseSession(
        self, request: harness_pb2.CloseSessionRequest, context: Any
    ) -> harness_pb2.CloseSessionResponse:
        session = self._sessions.pop(request.session_id, None)
        if session is None:
            return harness_pb2.CloseSessionResponse()
        try:
            await session.backend_session.close()
        except Exception as exc:  # noqa: BLE001 - RPC boundary maps backend faults
            return harness_pb2.CloseSessionResponse(error=self._classify(exc))
        return harness_pb2.CloseSessionResponse()

    async def close_all(self) -> None:
        """Close all remaining managed sessions during plugin Shutdown."""
        sessions = list(self._sessions.values())
        self._sessions.clear()
        for session in sessions:
            with contextlib.suppress(Exception):
                await session.backend_session.close()
