"""Backend contract shared by the Claude SDK session and the scripted fake."""

from __future__ import annotations

import asyncio
import re
from dataclasses import dataclass, field
from typing import Any, Protocol

from nib_harness_sdk import harness_pb2

from sofa_harness_claude.utf8_guard import sanitize_utf8


@dataclass(slots=True)
class SessionOpenParams:
    """Normalized parameters extracted from OpenSessionRequest."""

    session_id: str
    resume_session_id: str
    model: str
    profile: str
    reasoning_effort: str
    system_prompt: str
    working_directory: str
    session_store_directory: str
    permission_mode: str
    harness_env: dict[str, str]
    harness_options: dict[str, Any]
    host_tools: list[harness_pb2.HostToolSpec]
    available_tools_configured: bool
    available_tools: list[str]
    excluded_tools_configured: bool
    excluded_tools: list[str]
    skill_directories: list[str]
    skills: list[str]
    disabled_skills: list[str]
    mcp_servers: list[harness_pb2.MCPServerConfig]
    provider: harness_pb2.ProviderConfig | None = None
    fork_from_session_id: str = ""
    context_window_tokens: int = 0
    auto_compact_token_limit: int = 0
    host_tool_namespace: str = ""

    @property
    def is_read_only(self) -> bool:
        return (self.permission_mode or "").strip().lower() in {"read_only", "readonly", "plan"}


@dataclass(slots=True)
class TurnOutcome:
    """Result returned by an AgentSession turn execution."""

    assistant_message_id: str = ""
    final_content: str = ""


class TurnCallbacks(Protocol):
    """Stream callbacks provided by RunTurn to an active AgentSession."""

    async def emit_event(self, event: harness_pb2.SessionEvent) -> None: ...

    async def invoke_host_tool(
        self, tool_call_id: str, tool_name: str, arguments_json: bytes
    ) -> harness_pb2.InvokeHostToolResponse: ...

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
    ) -> harness_pb2.PreToolUseDecision: ...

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
    ) -> str: ...


class AgentSession(Protocol):
    """Per-session backend lifecycle interface."""

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome: ...

    async def resume(self) -> None: ...

    async def read_mcp_resource(
        self, server_name: str, uri: str
    ) -> list[harness_pb2.MCPResourceContent]: ...

    async def close(self) -> None: ...


class AgentBackend(Protocol):
    """Factory protocol for opening or resuming AgentSessions."""

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]: ...


class AuthenticationError(RuntimeError):
    """Raised for 401-class credential problems."""


class UnsupportedCapabilityError(RuntimeError):
    """Raised when a request asks for a capability this plugin does not provide."""


class SessionNotFoundError(RuntimeError):
    """Raised when a resume/fork source session cannot be located."""


def first_non_empty(*values: str | None) -> str:
    for value in values:
        if value and value.strip():
            return value.strip()
    return ""


def resolve_wire_model(params: SessionOpenParams) -> str:
    """Model priority mirrors worker_runner: provider.wire_model > model > profile."""
    provider_model = params.provider.wire_model if params.provider is not None else ""
    return first_non_empty(provider_model, params.model, params.profile)


_CONFIG_VALIDATION_PHRASES = (
    "invalid value",
    "invalid_value",
    "must be",
    "must_be",
    "unknown parameter",
    "unknown_parameter",
    "invalid parameter",
    "invalid_parameter",
    "invalid field",
    "invalid_field",
    "unsupported parameter",
    "unsupported_parameter",
    "unsupported field",
    "unsupported_field",
    "unrecognized parameter",
    "unrecognized_parameter",
    "unrecognized field",
    "unrecognized_field",
)
_CONFIG_VALIDATION_WORDS = ("unsupported", "unrecognized")
_CONFIG_CONTEXT_MARKERS = (
    "parameter",
    "field",
    "option",
    "argument",
    "setting",
    "max_output_tokens",
    "max output tokens",
    "maxoutputtokens",
)
_MAX_OUTPUT_TOKEN_MARKERS = ("max_output_tokens", "max output tokens", "maxoutputtokens")
_TRUNCATION_CONTEXT_MARKERS = (
    "truncat",
    "limit",
    "exceed",
    "reached",
    "hit",
    "cut off",
    "overflow",
    "too long",
    "stopped",
    "incomplete",
    "finish_reason",
    "stop_reason",
)
_PERMANENT_CLIENT_ERROR_MARKERS = (
    "bad request",
    "http 400",
    "status 400",
    "status: 400",
    "status_code 400",
    "status_code=400",
    "status code 400",
    "status code: 400",
    "400 bad request",
    "invalid_request",
    "invalid request",
    "invalid model",
    "invalid_model",
    "invalid parameter",
    "invalid_parameter",
    "http 422",
    "status 422",
    "422 unprocessable",
    "http 404",
    "status 404",
    "404 not found",
    "permission denied",
)
_TRANSIENT_DISCONNECT_MARKERS = (
    "timeout",
    "timed out",
    "connection reset",
    "connection refused",
    "connection closed",
    "stream disconnected",
    "upstream request failed",
    "broken pipe",
    "bad gateway",
    "service unavailable",
    "temporarily unavailable",
    "overloaded",
    "unexpected eof",
)
_LABELED_HTTP_STATUS_RE = re.compile(r"\b(?:http\s+status|http|status)(?:[ _-]?code)?\s*[:=]?\s*([1-5]\d{2})\b")
_TRUNCATION_REASON_RE = re.compile(
    r"""(?:^|[^a-z0-9_])(?:finish_reason|stop_reason|reason)["']?\s*[:=]\s*["']?(?:max_tokens|length)(?:["']|$|[^a-z0-9_])"""
)


def _is_config_validation_message(lower: str) -> bool:
    if any(marker in lower for marker in _CONFIG_VALIDATION_PHRASES):
        return True
    return any(word in lower for word in _CONFIG_VALIDATION_WORDS) and any(
        marker in lower for marker in _CONFIG_CONTEXT_MARKERS
    )


def _labeled_http_statuses(lower: str) -> set[int]:
    return {int(match.group(1)) for match in _LABELED_HTTP_STATUS_RE.finditer(lower)}


def _is_permanent_http_status(status_code: int) -> bool:
    return 400 <= status_code <= 499 and status_code not in (408, 429)


def _has_permanent_labeled_http_status(lower: str) -> bool:
    return any(_is_permanent_http_status(code) for code in _labeled_http_statuses(lower))


def is_output_truncated_message(lower: str) -> bool:
    """Detect provider output-token truncation while excluding config validation errors."""
    if not lower or _is_config_validation_message(lower):
        return False
    if any(marker in lower for marker in _MAX_OUTPUT_TOKEN_MARKERS) and any(
        marker in lower for marker in _TRUNCATION_CONTEXT_MARKERS
    ):
        return True
    if "output token limit" in lower or "output tokens limit" in lower:
        return True
    if "finish_reason_max_tokens" in lower or "stop_reason_max_tokens" in lower:
        return True
    return _TRUNCATION_REASON_RE.search(lower) is not None


def _is_permanent_client_error(lower: str) -> bool:
    return (
        _is_config_validation_message(lower)
        or _has_permanent_labeled_http_status(lower)
        or any(marker in lower for marker in _PERMANENT_CLIENT_ERROR_MARKERS)
    )


def classify_exception(exc: BaseException, *, aborted: bool = False) -> harness_pb2.ErrorDetail:
    """Map Python/SDK/HTTP exceptions into deterministic harness ErrorDetail."""
    try:
        msg = sanitize_utf8(str(exc) or type(exc).__name__)
        lower = msg.lower()

        if aborted or isinstance(exc, asyncio.CancelledError):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_INTERNAL,
                http_status_code=0,
                message=msg or "turn aborted",
            )

        status_code = 0
        for attr in ("status_code", "http_status_code", "code"):
            val = getattr(exc, attr, None)
            if isinstance(val, int) and val > 0:
                status_code = val
                break

        if is_output_truncated_message(lower):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_INTERNAL,
                http_status_code=0,
                message=msg,
            )

        if isinstance(exc, UnsupportedCapabilityError):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
                http_status_code=status_code or 400,
                message=msg,
            )

        if isinstance(exc, AuthenticationError) or status_code == 401 or any(
            needle in lower
            for needle in ("authentication", "unauthorized", "invalid api key", "invalid x-api-key", "401")
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_AUTHENTICATION,
                http_status_code=status_code or 401,
                message=msg,
            )

        if isinstance(exc, SessionNotFoundError):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                http_status_code=status_code or 404,
                message=msg,
            )

        if "session not found" in lower or isinstance(exc, KeyError):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                http_status_code=status_code or 404,
                message=msg,
            )

        if status_code == 429 or any(
            needle in lower for needle in ("rate_limit", "rate limit", "too many requests", "http 429")
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
                http_status_code=status_code or 429,
                message=msg,
            )

        if status_code == 403 or 403 in _labeled_http_statuses(lower) or any(
            needle in lower for needle in ("forbidden", "permission denied")
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_AUTHORIZATION,
                http_status_code=status_code or 403,
                message=msg,
            )

        if any(needle in lower for needle in ("context length", "too long", "context limit", "maximum context")):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT,
                http_status_code=status_code or 400,
                message=msg,
            )

        if (
            not _is_permanent_client_error(lower)
            and not _is_permanent_http_status(status_code)
            and any(needle in lower for needle in _TRANSIENT_DISCONNECT_MARKERS)
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_TRANSIENT,
                http_status_code=status_code or 503,
                message=msg,
            )

        return harness_pb2.ErrorDetail(
            category=harness_pb2.ERROR_CATEGORY_INTERNAL,
            http_status_code=status_code,
            message=msg,
        )
    except BaseException:  # noqa: BLE001 - exception classification must never escape
        return harness_pb2.ErrorDetail(
            category=harness_pb2.ERROR_CATEGORY_INTERNAL,
            http_status_code=0,
            message="exception classification failed",
        )


@dataclass
class ScriptedFakeSession:
    """Deterministic AgentSession used by servicer and backend tests."""

    session_id: str
    prompt_events: list[harness_pb2.SessionEvent] = field(default_factory=list)
    tool_requests: list[tuple[str, str]] = field(default_factory=list)
    fail_with: BaseException | None = None
    closed: bool = False
    resumed: bool = False

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome:
        for tool_name in [name for name, _ in self.tool_requests]:
            decision = await callbacks.pre_tool_use("", tool_name, b"{}")
            if not decision.allow:
                raise PermissionError(decision.deny_reason or "denied")
            response = await callbacks.invoke_host_tool("", tool_name, b'{"summary":"ok"}')
            await callbacks.post_tool_use("", tool_name, response is not None, "")
        if self.fail_with is not None:
            raise self.fail_with
        for event in self.prompt_events:
            await callbacks.emit_event(event)
        return TurnOutcome(assistant_message_id="msg-fake", final_content=f"fake:{prompt}")

    async def resume(self) -> None:
        self.resumed = True

    async def read_mcp_resource(self, server_name: str, uri: str) -> list[harness_pb2.MCPResourceContent]:
        return [harness_pb2.MCPResourceContent(uri=uri, text="fake")]

    async def close(self) -> None:
        self.closed = True


@dataclass
class ScriptedFakeBackend:
    """Scripted AgentBackend factory for servicer tests."""

    sessions: list[ScriptedFakeSession] = field(default_factory=list)
    last_params: SessionOpenParams | None = None
    open_error: BaseException | None = None

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]:
        self.last_params = params
        if self.open_error is not None:
            raise self.open_error
        session = ScriptedFakeSession(session_id=params.session_id or "sess-fake")
        self.sessions.append(session)
        return session.session_id, bool(params.resume_session_id), session
