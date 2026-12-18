"""Backend contract shared by the Claude SDK session and the scripted fake."""

from __future__ import annotations

import asyncio
import re
from dataclasses import dataclass, field
from typing import Any, Protocol

from sofa.harness.v1 import harness_pb2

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
    ) -> harness_pb2.PreToolUseDecision: ...

    async def post_tool_use(
        self, tool_call_id: str, tool_name: str, succeeded: bool, error_message: str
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



def _is_config_validation_message(lower: str) -> bool:
    return any(
        token in lower
        for token in (
            "unsupported",
            "invalid value",
            "must be",
            "unknown parameter",
            "unrecognized",
        )
    )


_EXPLICIT_STATUS_PATTERNS = (
    re.compile(
        r"\b(?:http(?:/[0-9.]+)?|status(?:\s*code)?|code)\s*(?:[:=]|is)?\s*([45][0-9]{2})\b"
    ),
    re.compile(r"^\s*([45][0-9]{2})\b"),
    re.compile(
        r"\b([45][0-9]{2})\s+(?:bad request|unauthorized|payment required|forbidden|"
        r"not found|request timeout|conflict|unprocessable entity|too many requests|"
        r"internal server error|bad gateway|service unavailable|gateway timeout)\b"
    ),
)

_LEADING_QUANTITY_UNIT = re.compile(
    r"^\s*[45][0-9]{2}\s+(?:tokens?|chars?|characters?|bytes?)\b"
)


def _explicit_http_status(lower: str) -> int:
    skip_leading_quantity = bool(_LEADING_QUANTITY_UNIT.match(lower))
    for index, pattern in enumerate(_EXPLICIT_STATUS_PATTERNS):
        if index == 1 and skip_leading_quantity:
            continue
        match = pattern.search(lower)
        if match:
            return int(match.group(1))
    return 0


def _is_identifier_char(char: str) -> bool:
    return (
        ("a" <= char <= "z")
        or ("A" <= char <= "Z")
        or ("0" <= char <= "9")
        or char == "_"
    )


def _skip_reason_value_padding(value: str, cursor: int) -> int:
    while cursor < len(value) and value[cursor] in ' \t\n\r"\'`':
        cursor += 1
    return cursor


_REASON_VALUE_DELIMITERS = frozenset(" \t\n\r\"'`,;}])|.!?")


def _is_reason_value_boundary(value: str, index: int) -> bool:
    return index >= len(value) or value[index] in _REASON_VALUE_DELIMITERS


def _contains_reason_value(lower: str, field: str) -> bool:
    search = 0
    while True:
        index = lower.find(field, search)
        if index < 0:
            return False
        search = index + len(field)
        if index > 0 and _is_identifier_char(lower[index - 1]):
            continue
        cursor = _skip_reason_value_padding(lower, index + len(field))
        if cursor >= len(lower) or lower[cursor] not in (":", "="):
            continue
        cursor = _skip_reason_value_padding(lower, cursor + 1)
        for value in ("max_tokens", "length"):
            if not lower.startswith(value, cursor):
                continue
            end = cursor + len(value)
            if _is_reason_value_boundary(lower, end):
                return True


def _clause_around(value: str, start: int, end: int) -> str:
    left = start
    while left > 0 and value[left - 1] not in ";\n|":
        left -= 1
    right = end
    while right < len(value) and value[right] not in ";\n|":
        right += 1
    return value[left:right]


_RATE_LIMIT_PHRASES = (
    "exceeded rate limits",
    "exceeded rate limit",
    "exceeded rate_limit",
    "exceeded rate_limits",
    "exceeded rate-limit",
    "exceeded rate-limits",
    "rate limits exceeded",
    "rate limit exceeded",
    "rate_limit exceeded",
    "rate_limits exceeded",
    "rate-limit exceeded",
    "rate-limits exceeded",
    "rate_limit_exceeded",
    "rate_limits_exceeded",
    "rate limit reached",
    "rate limits reached",
    "rate_limit reached",
    "rate-limit reached",
    "rate limit hit",
    "rate limits hit",
    "rate_limit hit",
    "rate-limit hit",
    "rate limit",
    "rate limits",
    "rate_limit",
    "rate_limits",
    "rate-limit",
    "rate-limits",
    "too many requests",
)


def _has_output_truncation_context(clause: str) -> bool:
    for phrase in _RATE_LIMIT_PHRASES:
        clause = clause.replace(phrase, " ")
    if any(_contains_word_prefix(clause, prefix) for prefix in ("truncat", "exceed", "limit")):
        return True
    return any(
        _contains_word(clause, word)
        for word in ("reached", "hit", "incomplete", "cut off", "stopped", "length", "ceiling")
    )


def _contains_word_prefix(value: str, prefix: str) -> bool:
    search = 0
    while True:
        index = value.find(prefix, search)
        if index < 0:
            return False
        if index == 0 or not _is_identifier_char(value[index - 1]):
            return True
        search = index + 1


def _contains_word(value: str, word: str) -> bool:
    search = 0
    while True:
        index = value.find(word, search)
        if index < 0:
            return False
        end = index + len(word)
        if (index == 0 or not _is_identifier_char(value[index - 1])) and (
            end == len(value) or not _is_identifier_char(value[end])
        ):
            return True
        search = index + 1


def _contains_output_token_truncation(lower: str, field: str) -> bool:
    search = 0
    while True:
        index = lower.find(field, search)
        if index < 0:
            return False
        search = index + len(field)
        cursor = index + len(field)
        while cursor < len(lower) and lower[cursor] in " \t":
            cursor += 1
        if cursor < len(lower) and lower[cursor] == "=":
            continue
        if _has_output_truncation_context(_clause_around(lower, index, index + len(field))):
            return True


def is_output_truncated_message(lower: str) -> bool:
    """Recognize provider output-ceiling failures without matching config errors."""
    if _is_config_validation_message(lower):
        return False
    if any(
        needle in lower
        for needle in (
            "finish_reason_max_tokens",
            "stop_reason_max_tokens",
            "output token limit",
            "output tokens limit",
        )
    ):
        return True
    if any(
        _contains_reason_value(lower, field)
        for field in ("finish_reason", "stop_reason", "reason")
    ):
        return True
    return any(
        _contains_output_token_truncation(lower, field)
        for field in ("max_output_tokens", "max output tokens", "maximum output tokens")
    )


def _is_mid_stream_disconnect(lower: str) -> bool:
    return any(
        needle in lower
        for needle in (
            "timeout",
            "timed out",
            "connection reset",
            "connection refused",
            "connection closed",
            "connection aborted",
            "broken pipe",
            "unexpected eof",
            "stream disconnected",
            "stream closed",
            "upstream request failed",
            "bad gateway",
            "service unavailable",
            "gateway timeout",
            "deadline exceeded",
            "temporarily unavailable",
        )
    )


def _error_detail(category: int, status_code: int, message: str) -> harness_pb2.ErrorDetail:
    return harness_pb2.ErrorDetail(
        category=category,
        http_status_code=status_code,
        message=message,
    )


def _exception_status_code(exc: BaseException) -> int:
    for attr in ("status_code", "http_status_code", "code"):
        val = getattr(exc, attr, None)
        if isinstance(val, int) and val > 0:
            return val
    return 0


def _has_auth_signal(lower: str) -> bool:
    return any(
        needle in lower
        for needle in ("authentication", "unauthorized", "invalid api key", "invalid x-api-key")
    )


def _has_rate_limit_signal(lower: str) -> bool:
    return any(
        needle in lower
        for needle in ("rate_limit", "rate limit", "too many requests", "http 429")
    )


_PERMANENT_STATUS_CATEGORIES = {
    401: harness_pb2.ERROR_CATEGORY_AUTHENTICATION,
    402: harness_pb2.ERROR_CATEGORY_QUOTA,
    403: harness_pb2.ERROR_CATEGORY_AUTHORIZATION,
    429: harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
}


def _permanent_status_category(*statuses: int) -> tuple[int, int]:
    for status in statuses:
        category = _PERMANENT_STATUS_CATEGORIES.get(status)
        if category is not None:
            return category, status
    return 0, 0


def _is_permanent_text_4xx(status: int) -> bool:
    return 400 <= status < 500 and status not in (408, 429)


def classify_exception(exc: BaseException, *, aborted: bool = False) -> harness_pb2.ErrorDetail:
    """Map Python/SDK/HTTP exceptions into deterministic harness ErrorDetail."""
    try:
        msg = sanitize_utf8(str(exc) or type(exc).__name__)
        lower = msg.lower()

        if aborted or isinstance(exc, asyncio.CancelledError):
            return _error_detail(harness_pb2.ERROR_CATEGORY_INTERNAL, 0, msg or "turn aborted")

        structured_status = _exception_status_code(exc)
        text_status = _explicit_http_status(lower)
        status_code = structured_status or text_status

        if is_output_truncated_message(lower):
            return _error_detail(harness_pb2.ERROR_CATEGORY_INTERNAL, 0, msg)

        if isinstance(exc, UnsupportedCapabilityError):
            return _error_detail(harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 400, msg)
        if isinstance(exc, AuthenticationError):
            return _error_detail(harness_pb2.ERROR_CATEGORY_AUTHENTICATION, status_code or 401, msg)
        if isinstance(exc, SessionNotFoundError):
            return _error_detail(harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND, status_code or 404, msg)

        if isinstance(exc, KeyError) or "session not found" in lower:
            return _error_detail(harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND, status_code or 404, msg)

        permanent_category, permanent_status = _permanent_status_category(
            structured_status, text_status
        )
        if permanent_category:
            return _error_detail(permanent_category, permanent_status, msg)

        if _has_auth_signal(lower):
            return _error_detail(harness_pb2.ERROR_CATEGORY_AUTHENTICATION, status_code or 401, msg)
        if _has_rate_limit_signal(lower):
            return _error_detail(harness_pb2.ERROR_CATEGORY_RATE_LIMIT, status_code or 429, msg)
        if any(needle in lower for needle in ("forbidden", "permission denied")):
            return _error_detail(harness_pb2.ERROR_CATEGORY_AUTHORIZATION, status_code or 403, msg)

        if _is_config_validation_message(lower):
            category = (
                harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
                if "unsupported" in lower
                else harness_pb2.ERROR_CATEGORY_INTERNAL
            )
            return _error_detail(category, 400, msg)

        if _is_permanent_text_4xx(text_status):
            return _error_detail(harness_pb2.ERROR_CATEGORY_INTERNAL, text_status, msg)

        if any(
            needle in lower
            for needle in ("context length", "context window", "too long", "context limit", "maximum context")
        ):
            return _error_detail(harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT, status_code or 400, msg)

        if status_code == 408 or status_code >= 500 or (
            not (400 <= status_code < 500) and _is_mid_stream_disconnect(lower)
        ):
            return _error_detail(harness_pb2.ERROR_CATEGORY_TRANSIENT, status_code or 503, msg)

        return _error_detail(harness_pb2.ERROR_CATEGORY_INTERNAL, status_code, msg)
    except BaseException:
        return _error_detail(
            harness_pb2.ERROR_CATEGORY_INTERNAL, 0, "exception classification failed"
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
