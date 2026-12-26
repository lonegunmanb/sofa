"""AgentBackend protocol, GoogleAntigravityBackend SDK adapter, and ScriptedFakeBackend."""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import re
import shutil
import tempfile
import time
import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Protocol

from nib_harness_sdk import harness_pb2

from sofa_harness_agy.scrub import Scrubber, default_scrubber
from sofa_harness_agy.utf8_guard import (
    dumps_utf8_bytes,
    sanitize_json_value,
    sanitize_utf8,
)


def _resolve_artifacts_dir() -> Path:
    canonical = Path("/.sofa/rw/artifacts")
    if canonical.exists():
        return canonical
    return Path("/.sofa/artifacts")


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
    context_window_tokens: int = 0
    auto_compact_token_limit: int = 0
    provider: harness_pb2.ProviderConfig | None = None
    fork_from_session_id: str = ""
    host_tool_namespace: str = ""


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


_AGY_READ_TOOL_NAMES = frozenset(
    {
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
    }
)
_AGY_READ_TOOL_KINDS = frozenset({"read", "search", "fetch"})
_AGY_WRITE_TOOL_NAMES = frozenset(
    {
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
    }
)
_AGY_WRITE_TOOL_KINDS = frozenset({"edit", "delete", "move"})
_AGY_EXEC_TOOL_NAMES = frozenset(
    {
        "run_command",
        "bash",
        "sh",
        "send_command_input",
        "shell_exec",
        "execute_notebook",
        "notebook_execution",
    }
)
_COMMAND_PREVIEW_MAX_CHARS = 4096


def strip_agy_tool_prefix(tool_name: str) -> str:
    """Normalize optional AGY ``default_api:`` tool-name prefixes."""
    name = (tool_name or "").strip()
    while name.lower().startswith("default_api:"):
        name = name[len("default_api:") :].strip()
    return name


def _extract_command_preview(raw_input: Any) -> str:
    if not isinstance(raw_input, dict):
        return ""
    for key in ("CommandLine", "command", "commandLine", "cmd"):
        value = raw_input.get(key)
        if isinstance(value, str) and value.strip():
            return value.strip()[:_COMMAND_PREVIEW_MAX_CHARS]
    return ""


def classify_agy_tool(
    tool_name: str, raw_input: Any, tool_kind: str = ""
) -> tuple[int, str]:
    """Map AGY built-in tools / ACP kinds to host ToolCategory and preview."""
    name = strip_agy_tool_prefix(tool_name)
    kind = (tool_kind or "").strip().lower()
    if name in _AGY_READ_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_READ, ""
    if name in _AGY_WRITE_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_WRITE, ""
    if name in _AGY_EXEC_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_EXEC, _extract_command_preview(raw_input)
    if kind in _AGY_READ_TOOL_KINDS:
        return harness_pb2.TOOL_CATEGORY_READ, ""
    if kind in _AGY_WRITE_TOOL_KINDS:
        return harness_pb2.TOOL_CATEGORY_WRITE, ""
    if kind == "execute":
        return harness_pb2.TOOL_CATEGORY_EXEC, _extract_command_preview(raw_input)
    return harness_pb2.TOOL_CATEGORY_UNSPECIFIED, ""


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
    "connection reset",
    "connection refused",
    "connection closed",
    "stream disconnected",
    "upstream request failed",
    "broken pipe",
    "timeout",
    "timed out",
    "bad gateway",
    "service unavailable",
    "temporarily unavailable",
    "overloaded",
    "unexpected eof",
    "deadline exceeded",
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

        if "session not found" in lower or isinstance(exc, KeyError):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
                http_status_code=status_code or 404,
                message=msg,
            )

        if status_code == 429 or any(
            needle in lower
            for needle in (
                "rate_limit",
                "rate limit",
                "too many requests",
                "resource_exhausted",
                "http 429",
                "status 429",
            )
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
                http_status_code=status_code or 429,
                message=msg,
            )

        if status_code == 401 or any(
            needle in lower
            for needle in (
                "authentication",
                "unauthorized",
                "invalid api key",
                "api key not valid",
                "401",
            )
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_AUTHENTICATION,
                http_status_code=status_code or 401,
                message=msg,
            )

        if status_code == 403 or any(
            needle in lower
            for needle in ("authorization", "forbidden", "permission denied", "403")
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_AUTHORIZATION,
                http_status_code=status_code or 403,
                message=msg,
            )

        if any(needle in lower for needle in ("quota", "insufficient_quota", "billing")):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_QUOTA,
                http_status_code=status_code,
                message=msg,
            )

        if any(
            needle in lower
            for needle in (
                "context_limit",
                "context length",
                "context window",
                "maximum context",
                "token limit",
                "too many tokens",
            )
        ):
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT,
                http_status_code=status_code,
                message=msg,
            )

        if "unsupported" in lower:
            return harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
                http_status_code=status_code or 400,
                message=msg,
            )

        transient_status = status_code in (408, 500, 502, 503, 504) or status_code >= 500
        if (
            not _is_permanent_client_error(lower)
            and not _is_permanent_http_status(status_code)
            and (
                transient_status
                or any(needle in lower for needle in _TRANSIENT_DISCONNECT_MARKERS)
            )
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
    except BaseException:  # noqa: BLE001 - exception classification must never raise
        return harness_pb2.ErrorDetail(
            category=harness_pb2.ERROR_CATEGORY_INTERNAL,
            http_status_code=0,
            message="exception classification failed",
        )


def _now_unix_nano() -> int:
    return time.time_ns()


def _new_event_id() -> str:
    return f"ev-{uuid.uuid4().hex[:12]}"


WARNING_TEXT_MAX_CHARS = 2000
STDERR_TAIL_MAX_LINES = 32
STDERR_WARNING_MIN_INTERVAL_SECONDS = 5.0

_WARNING_KIND_MARKERS = (
    "error",
    "warning",
    "warn",
    "retry",
    "rate_limit",
    "ratelimit",
    "overload",
    "timeout",
    "unavailable",
    "disconnect",
)

_STDERR_UPSTREAM_ERROR_PATTERN = re.compile(
    r"(?i)(?:"
    r"connection\s+(?:error|refused|reset|closed|failed|aborted|timed?\s*out)|"
    r"connect\s+error|econn(?:refused|reset|aborted)|"
    r"(?:connect|connection|proxy|network|socket|ssl|tls)\w{0,64}(?:error|exception)|"
    r"failed\s+to\s+(?:connect|reach|resolve)|could\s+not\s+connect|unable\s+to\s+connect|"
    r"retry(?:ing|ied)?|backoff|"
    r"rate[\s_-]?limit|too\s+many\s+requests|\b429\b|quota\s+exceeded|resource[_\s]+exhausted|"
    r"http\s*(?:/[0-9.]+\s*)?(?:error\s*)?[45][0-9]{2}|"
    r"status\s*(?:code)?\s*[:=]?\s*[45][0-9]{2}|"
    r"\b(?:500|502|503|504)\b|"
    r"proxy\s+(?:error|failed|failure|unavailable|timeout|connection)|"
    r"upstream\s+(?:error|failure|unavailable|timeout)|"
    r"timed?\s*out|timeout|network\s+(?:error|unreachable)|unreachable|"
    r"temporarily\s+unavailable|overloaded|service\s+unavailable|ssl\s+error|tls\s+error|"
    r"lookup\s+\S+[^\r\n]{0,120}no\s+such\s+host|no\s+such\s+host|"
    r"name\s+or\s+service\s+not\s+known|temporary\s+failure\s+in\s+name\s+resolution|"
    r"getaddrinfo\s*(?:\(\))?\s*(?:failed|error)|"
    r"dns\s+(?:lookup\s+)?(?:error|failure|failed)|"
    r"(?:ssl|tls)(?::|\s+)(?:handshake\s+)?(?:failed|failure)\b|"
    r"(?:ssl|tls)\s+failed\s+to\s+verify\s+certificate|failed\s+to\s+verify\s+certificate|"
    r"certificate\s+(?:verify|verification)\s+failed|"
    r"certificate\s+signed\s+by\s+unknown\s+authority|"
    r"x509:\s*certificate\s+(?:signed\s+by\s+unknown\s+authority|has\s+expired|"
    r"is\s+not\s+valid\s+yet)|"
    r"unable\s+to\s+get\s+local\s+issuer\s+certificate|self[- ]signed\s+certificate"
    r")"
)


def _looks_like_secret_name(name: str) -> bool:
    upper = name.upper()
    return any(
        marker in upper
        for marker in (
            "API_KEY",
            "APIKEY",
            "API-KEY",
            "TOKEN",
            "SECRET",
            "PASSWORD",
            "PASSWD",
            "CREDENTIAL",
            "AUTH",
            "COOKIE",
            "PRIVATE_KEY",
            "_KEY",
        )
    )


_SENSITIVE_WARNING_CONTAINER_KEYS = frozenset(
    {
        "header",
        "headers",
        "requestheader",
        "requestheaders",
        "responseheader",
        "responseheaders",
        "httpheader",
        "httpheaders",
        "extraheader",
        "extraheaders",
        "proxyheader",
        "proxyheaders",
        "cookie",
        "cookies",
        "setcookie",
        "setcookies",
        "env",
        "environment",
        "credentials",
        "credential",
    }
)


def _is_sensitive_warning_key(name: object) -> bool:
    text = str(name).strip()
    if not text:
        return False
    if _looks_like_secret_name(text):
        return True
    normalized = text.lower().replace("-", "").replace("_", "")
    return normalized in _SENSITIVE_WARNING_CONTAINER_KEYS


def _register_secret(scrubber: Scrubber, value: Any) -> None:
    if not isinstance(value, str):
        return
    scrubber.register(value)
    stripped = value.strip()
    if stripped.lower().startswith("bearer "):
        scrubber.register(stripped[7:].strip())


def build_session_scrubber(params: SessionOpenParams) -> Scrubber:
    scrubber = default_scrubber()
    for source in (os.environ, getattr(params, "harness_env", None) or {}):
        for key, value in source.items():
            if _looks_like_secret_name(str(key)):
                _register_secret(scrubber, value)
    provider = getattr(params, "provider", None)
    if provider is not None:
        for field in (
            "api_key",
            "bearer_token",
            "access_token",
            "refresh_token",
            "password",
        ):
            with contextlib.suppress(Exception):
                _register_secret(scrubber, getattr(provider, field, None))
        with contextlib.suppress(Exception):
            headers = getattr(provider, "headers", None)
            if headers:
                for value in dict(headers).values():
                    _register_secret(scrubber, value)
    options = getattr(params, "harness_options", None)
    if isinstance(options, dict):
        for key, value in options.items():
            key_text = str(key)
            if _looks_like_secret_name(key_text):
                _register_secret(scrubber, value)
            elif isinstance(value, dict) and key_text.lower() in (
                "headers",
                "env",
                "extra_headers",
            ):
                for sub_key, sub_value in value.items():
                    if key_text.lower() != "headers" and not _looks_like_secret_name(
                        str(sub_key)
                    ):
                        continue
                    _register_secret(scrubber, sub_value)
    return scrubber


def bound_warning(
    scrubber: Scrubber | None,
    text: Any,
    limit: int = WARNING_TEXT_MAX_CHARS,
) -> str:
    active_scrubber = scrubber if scrubber is not None else default_scrubber()
    raw = text if isinstance(text, str) else str(text or "")
    scrubbed = active_scrubber.scrub(sanitize_utf8(raw)).strip()
    if limit > 0 and len(scrubbed) > limit:
        suffix = "..."
        scrubbed = scrubbed[: max(0, limit - len(suffix))].rstrip() + suffix
    return scrubbed


def _collect_warning_fragments(
    value: Any,
    fragments: list[str],
    *,
    depth: int = 0,
) -> None:
    if depth > 6 or len(fragments) >= 64:
        return
    if sum(len(item) for item in fragments) > 6000:
        return
    if value is None or isinstance(value, bool):
        return
    if isinstance(value, str):
        text = sanitize_utf8(value).strip()
        if text:
            fragments.append(text)
        return
    if isinstance(value, bytes):
        text = value.decode("utf-8", errors="replace").strip()
        if text:
            _collect_warning_fragments(text, fragments, depth=depth + 1)
        return
    if isinstance(value, (int, float)):
        fragments.append(str(value))
        return
    if isinstance(value, dict):
        preferred = (
            "message",
            "detail",
            "details",
            "text",
            "error",
            "warning",
            "reason",
            "status",
            "code",
        )
        keys = [key for key in preferred if key in value]
        keys.extend(key for key in value if key not in preferred)
        for key in keys:
            key_text = str(key)
            if key_text in ("sessionUpdate", "session_update"):
                continue
            if _is_sensitive_warning_key(key_text):
                continue
            _collect_warning_fragments(value[key], fragments, depth=depth + 1)
        return
    if isinstance(value, (list, tuple, set)):
        for item in value:
            _collect_warning_fragments(item, fragments, depth=depth + 1)
        return
    try:
        serialized = sanitize_utf8(str(value)).strip()
    except Exception:  # noqa: BLE001 - defensive string conversion
        return
    if serialized:
        fragments.append(serialized)


def build_warning_text(
    prefix: str,
    *values: Any,
    scrubber: Scrubber | None = None,
    limit: int = WARNING_TEXT_MAX_CHARS,
) -> str:
    fragments: list[str] = []
    if prefix.strip():
        fragments.append(prefix.strip())
    for value in values:
        _collect_warning_fragments(value, fragments)
    seen: set[str] = set()
    parts: list[str] = []
    for fragment in fragments:
        item = fragment.strip()
        if not item or item in seen:
            continue
        seen.add(item)
        parts.append(item)
    return bound_warning(scrubber, " ".join(parts), limit=limit)


def _text_indicates_warning_kind(text: str) -> bool:
    lowered = text.strip().lower()
    return bool(lowered) and any(marker in lowered for marker in _WARNING_KIND_MARKERS)


def stderr_indicates_upstream_error(line: str) -> bool:
    if not isinstance(line, str) or not line.strip():
        return False
    return _STDERR_UPSTREAM_ERROR_PATTERN.search(line) is not None


async def _iter_response_chunks(chunks: Any) -> Any:
    if hasattr(chunks, "__aiter__"):
        async for chunk in chunks:
            yield chunk
        return
    for chunk in chunks:
        yield chunk


def _parse_builtin_tools(names: list[str]) -> list[Any]:
    from google.antigravity import types as ag_types

    parsed: list[Any] = []
    for raw in names:
        try:
            parsed.append(ag_types.BuiltinTools(raw))
        except ValueError:
            continue
    return parsed


def _parse_skill_frontmatter_name(skill_md_text: str, fallback_dir_name: str) -> str:
    """Extract top-level frontmatter `name:` from SKILL.md or fall back to directory name."""
    normalized = skill_md_text.replace("\r\n", "\n").replace("\r", "\n")
    if not normalized.startswith("---\n"):
        return fallback_dir_name
    rest = normalized[len("---\n") :]
    end_idx = rest.find("\n---")
    if end_idx < 0:
        return fallback_dir_name
    after = rest[end_idx + len("\n---") :]
    if after and not after.startswith("\n"):
        return fallback_dir_name
    block = rest[:end_idx]
    for line in block.split("\n"):
        if not line.startswith("name:"):
            continue
        val = line[len("name:") :].strip()
        if len(val) >= 2 and val[0] == val[-1] and val[0] in ('"', "'"):
            val = val[1:-1]
        val = val.strip()
        if val:
            return val
    return fallback_dir_name


def _copy_clean_skill_subdir(src_dir: Path, dst_dir: Path) -> None:
    """Copy a skill directory without symlinks, preserving executable modes."""
    if src_dir.is_symlink() or not src_dir.is_dir():
        return
    dst_dir.mkdir(parents=True, exist_ok=True)
    for entry in os.scandir(src_dir):
        if entry.is_symlink():
            continue
        src_path = Path(entry.path)
        dst_path = dst_dir / entry.name
        if entry.is_dir(follow_symlinks=False):
            _copy_clean_skill_subdir(src_path, dst_path)
        elif entry.is_file(follow_symlinks=False):
            shutil.copy2(src_path, dst_path)


def _prepare_skills(
    params: SessionOpenParams,
) -> tuple[list[str], list[tuple[str, Path, str]], list[str], str | None]:
    """Filter disabled skills onto clean per-session dirs and resolve lenient eager skills."""
    disabled = {s.strip() for s in params.disabled_skills if s and s.strip()}
    effective_skills_paths: list[str] = []
    temp_stage_root: str | None = None
    stage_base: Path | None = None

    # Track discovered enabled skills: maps lookup name -> (effective_name, subdir_path, skill_md_text)
    by_effective: dict[str, tuple[str, Path, str]] = {}
    by_entry: dict[str, tuple[str, Path, str]] = {}

    for idx, raw_dir in enumerate(params.skill_directories):
        dir_str = (raw_dir or "").strip()
        if not dir_str:
            continue
        dir_path = Path(dir_str)
        if not dir_path.is_dir() or dir_path.is_symlink():
            # Lenient mode: keep unmapped/missing directories unchanged.
            effective_skills_paths.append(dir_str)
            continue

        enabled_items: list[tuple[str, str, Path, str]] = []
        excluded_any = False
        for entry in sorted(os.scandir(dir_path), key=lambda e: e.name):
            if entry.is_symlink() or not entry.is_dir(follow_symlinks=False):
                continue
            skill_md = Path(entry.path) / "SKILL.md"
            if skill_md.is_symlink() or not skill_md.is_file():
                continue
            md_text = sanitize_utf8(skill_md.read_text(encoding="utf-8", errors="replace"))
            eff_name = _parse_skill_frontmatter_name(md_text, entry.name)
            if eff_name in disabled or entry.name in disabled:
                excluded_any = True
                continue
            enabled_items.append((eff_name, entry.name, Path(entry.path), md_text))

        if disabled and excluded_any:
            if stage_base is None:
                if params.session_store_directory:
                    stage_base = Path(params.session_store_directory) / ".sofa-filtered-skills"
                else:
                    temp_stage_root = tempfile.mkdtemp(prefix="sofa-ag-skills-")
                    stage_base = Path(temp_stage_root) / ".sofa-filtered-skills"
            staged_dir = stage_base / f"dir-{idx}"
            if staged_dir.exists():
                shutil.rmtree(staged_dir, ignore_errors=True)
            staged_dir.mkdir(parents=True, exist_ok=True)
            for eff_name, entry_name, src_subdir, md_text in enabled_items:
                dst_subdir = staged_dir / entry_name
                _copy_clean_skill_subdir(src_subdir, dst_subdir)
                by_effective.setdefault(eff_name, (eff_name, dst_subdir, md_text))
                by_entry.setdefault(entry_name, (eff_name, dst_subdir, md_text))
            effective_skills_paths.append(str(staged_dir))
        else:
            for eff_name, entry_name, src_subdir, md_text in enabled_items:
                by_effective.setdefault(eff_name, (eff_name, src_subdir, md_text))
                by_entry.setdefault(entry_name, (eff_name, src_subdir, md_text))
            effective_skills_paths.append(dir_str)

    active_entries: list[tuple[str, Path, str]] = []
    effective_skills: list[str] = []
    seen_skills: set[str] = set()
    for raw_skill in params.skills:
        req_name = (raw_skill or "").strip()
        if not req_name or req_name in disabled:
            continue
        matched = by_effective.get(req_name) or by_entry.get(req_name)
        if matched is None:
            # Lenient mode: silently skip missing requested skills.
            continue
        eff_name, _, _ = matched
        if eff_name in disabled or eff_name in seen_skills:
            continue
        seen_skills.add(eff_name)
        active_entries.append(matched)
        effective_skills.append(eff_name)

    return effective_skills_paths, active_entries, effective_skills, temp_stage_root


def _build_system_instructions_with_skills(
    base_prompt: str, active_entries: list[tuple[str, Path, str]]
) -> str:
    parts: list[str] = []
    if base_prompt:
        parts.append(base_prompt)
    for eff_name, skill_dir_path, md_text in active_entries:
        parts.append(
            f"Active Skill ({eff_name}) [directory: {skill_dir_path}]:\n{md_text.strip()}"
        )
    return "\n\n".join(parts)


class GoogleAntigravitySession:
    """Live session wrapping google.antigravity.Agent."""

    def __init__(
        self,
        backend: GoogleAntigravityBackend,
        params: SessionOpenParams,
    ) -> None:
        self._backend = backend
        self._params = params
        self._host_tool_names = {spec.name for spec in params.host_tools}
        self._callbacks: TurnCallbacks | None = None
        self._turn_message_id = ""
        self._agent: Any = None
        self._entered = False
        self._step_observer_installed = False
        self._temp_stage_root: str | None = None
        self._scrubber = build_session_scrubber(params)

    async def start(self) -> None:
        from google.antigravity import Agent

        config, temp_stage_root = self._backend._build_agent_config_with_stage_root(
            self._params,
            tool_callables=self._build_host_tool_callables(),
            hooks=self._build_hooks(),
        )
        self._temp_stage_root = temp_stage_root
        self._agent = Agent(config)
        await self._agent.__aenter__()
        self._entered = True
        self._ensure_step_observer_installed()

    def _make_host_tool_callable(self, spec: harness_pb2.HostToolSpec) -> Any:
        from google.antigravity import ToolExecutionError
        from google.antigravity.tools.tool_runner import ToolWithSchema

        schema: dict[str, Any] = {"type": "object", "properties": {}}
        if spec.parameters_json_schema:
            try:
                loaded = sanitize_json_value(
                    json.loads(spec.parameters_json_schema.decode("utf-8", errors="replace"))
                )
                if isinstance(loaded, dict):
                    schema = loaded
            except (UnicodeDecodeError, json.JSONDecodeError):
                schema = {"type": "object", "properties": {}}

        tool_name = sanitize_utf8(spec.name)
        tool_desc = sanitize_utf8(spec.description or f"Host tool {tool_name}")

        async def _host_tool_handler(**kwargs: Any) -> str:
            cb = self._callbacks
            if cb is None:
                raise ToolExecutionError(f"no active TurnCallbacks for host tool {tool_name}")
            args_bytes = dumps_utf8_bytes(kwargs)
            transport_id = f"host-invoke-{uuid.uuid4().hex}"
            resp = await cb.invoke_host_tool(transport_id, tool_name, args_bytes)
            if resp.result_type == harness_pb2.HOST_TOOL_RESULT_TYPE_FAILURE:
                err_text = sanitize_utf8(
                    resp.handler_error or resp.text_result_for_llm or f"host tool {tool_name} failed"
                )
                raise ToolExecutionError(err_text)
            return resp.text_result_for_llm

        _host_tool_handler.__name__ = tool_name
        _host_tool_handler.__doc__ = tool_desc
        return ToolWithSchema(_host_tool_handler, schema)

    def _build_host_tool_callables(self) -> list[Any]:
        return [self._make_host_tool_callable(spec) for spec in self._params.host_tools]

    def _build_hooks(self) -> list[Any]:
        from google.antigravity import hooks as ag_hooks
        from google.antigravity import types as ag_types

        @ag_hooks.pre_tool_call_decide
        async def _pre_tool_decide(call: ag_types.ToolCall) -> ag_types.HookResult:
            name = sanitize_utf8(
                call.name.value if hasattr(call.name, "value") else str(call.name)
            )
            # Anti-double-interception: host tools bypass PreToolUse/PostToolUse entirely.
            if name in self._host_tool_names:
                return ag_types.HookResult(allow=True)
            cb = self._callbacks
            if cb is None:
                return ag_types.HookResult(allow=True)
            call_id = sanitize_utf8(call.id or "")
            args_bytes = dumps_utf8_bytes(call.args or {})
            tool_category, command_preview = classify_agy_tool(name, call.args)
            command_preview = sanitize_utf8(command_preview)
            decision = await cb.pre_tool_use(
                call_id,
                name,
                args_bytes,
                tool_category=tool_category,
                command_preview=command_preview,
                channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
            )
            if not decision.allow:
                return ag_types.HookResult(
                    allow=False,
                    message=sanitize_utf8(decision.deny_reason or "denied by host gate"),
                )
            modified_args = None
            if decision.modified_arguments_json:
                try:
                    parsed = sanitize_json_value(
                        json.loads(
                            decision.modified_arguments_json.decode("utf-8", errors="replace")
                        )
                    )
                    if isinstance(parsed, dict):
                        modified_args = parsed
                except (UnicodeDecodeError, json.JSONDecodeError):
                    modified_args = None
            return ag_types.HookResult(
                allow=True,
                message=sanitize_utf8(decision.additional_context or ""),
                modified_args=modified_args,
            )

        @ag_hooks.post_tool_call
        async def _post_tool(result: ag_types.ToolResult) -> None:
            name = sanitize_utf8(
                result.name.value if hasattr(result.name, "value") else str(result.name)
            )
            if name in self._host_tool_names:
                return
            cb = self._callbacks
            if cb is None:
                return
            call_id = sanitize_utf8(result.id or "")
            _, command_preview = classify_agy_tool(name, {})
            err_msg = sanitize_utf8(
                result.error or (str(result.exception) if result.exception else "")
            )
            succeeded = result.error is None and result.exception is None
            await cb.post_tool_use(
                call_id,
                name,
                succeeded,
                err_msg,
                channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
                arguments_json=b"",
                command_preview=sanitize_utf8(command_preview),
                exit_code=0,
                has_exit_code=False,
            )

        @ag_hooks.on_tool_error
        async def _on_tool_error(exc: Exception) -> str | None:
            return sanitize_utf8(str(exc))

        return [_pre_tool_decide, _post_tool, _on_tool_error]

    @staticmethod
    def _chunk_field(chunk: Any, name: str) -> Any:
        if isinstance(chunk, dict):
            return chunk.get(name)
        try:
            return getattr(chunk, name, None)
        except Exception:  # noqa: BLE001 - defensive field access on SDK chunks
            return None

    @staticmethod
    def _step_field_text(value: Any) -> str:
        raw = getattr(value, "value", value)
        return str(raw).strip() if raw is not None else ""

    def _ensure_step_observer_installed(self) -> None:
        if self._step_observer_installed or self._agent is None:
            return
        try:
            conversation = self._agent.conversation
        except Exception:  # noqa: BLE001 - fake/pre-start agents may lack conversation
            return
        original = getattr(conversation, "receive_steps", None)
        if not callable(original):
            return
        if getattr(conversation, "_sofa_warning_observer", False):
            self._step_observer_installed = True
            return

        async def _observed_receive_steps() -> Any:
            async for step in original():
                with contextlib.suppress(Exception):
                    await self._observe_sdk_step(step)
                yield step

        with contextlib.suppress(Exception):
            conversation.receive_steps = _observed_receive_steps
            conversation._sofa_warning_observer = True
            self._step_observer_installed = True

    async def _observe_sdk_step(self, step: Any) -> None:
        callbacks = self._callbacks
        if callbacks is None:
            return
        status_text = self._step_field_text(self._chunk_field(step, "status"))
        error_value = self._chunk_field(step, "error")
        error_text = (
            sanitize_utf8(str(error_value)).strip() if error_value is not None else ""
        )
        if status_text.upper() != "ERROR" and not error_text:
            return
        fields: list[Any] = []
        if error_value not in (None, ""):
            fields.append(error_value)
        for name in ("content", "message", "detail", "details", "reason"):
            value = self._chunk_field(step, name)
            if value not in (None, "", [], {}):
                fields.append(value)
        http_code = (
            self._chunk_field(step, "http_code")
            or self._chunk_field(step, "httpCode")
            or self._chunk_field(step, "status_code")
        )
        if http_code not in (None, 0, ""):
            fields.append(f"http_status={http_code}")
        step_type = self._step_field_text(self._chunk_field(step, "type"))
        source = self._step_field_text(self._chunk_field(step, "source"))
        if step_type:
            fields.append(step_type)
        if source:
            fields.append(source)
        if status_text:
            fields.append(status_text)
        warning_text = build_warning_text(
            "agy sdk error step", *fields, scrubber=self._scrubber
        )
        if not warning_text:
            return
        event = harness_pb2.SessionEvent(
            event_id=_new_event_id(),
            timestamp_unix_nano=_now_unix_nano(),
            kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
            message_id=sanitize_utf8(self._turn_message_id),
            text=warning_text,
        )
        with contextlib.suppress(Exception):
            await callbacks.emit_event(event)

    def _warning_text_from_chunk(self, chunk: Any) -> str:
        type_name = type(chunk).__name__
        declared_type = self._chunk_field(chunk, "type") or self._chunk_field(chunk, "kind")
        declared_text = str(declared_type) if declared_type is not None else ""
        status_value = self._chunk_field(chunk, "status")
        status_text = str(status_value).strip() if isinstance(status_value, str) else ""
        error_value = self._chunk_field(chunk, "error")
        warning_value = self._chunk_field(chunk, "warning")
        error_message = self._chunk_field(chunk, "error_message") or self._chunk_field(
            chunk, "errorMessage"
        )

        def has_value(value: Any) -> bool:
            if value is None or value is False:
                return False
            if isinstance(value, str):
                return bool(value.strip())
            if isinstance(value, (dict, list, tuple, set)):
                return bool(value)
            return True

        has_error_payload = any(
            has_value(value) for value in (error_value, warning_value, error_message)
        )
        type_lower = type_name.lower()
        declared_lower = declared_text.lower()
        type_marker = (
            _text_indicates_warning_kind(type_lower)
            or _text_indicates_warning_kind(declared_text)
            or "status" in type_lower
            or "status" in declared_lower
        )
        status_lower = status_text.lower()
        status_marker = status_lower not in (
            "",
            "ok",
            "success",
            "succeeded",
            "completed",
            "done",
            "ready",
        ) and (
            _text_indicates_warning_kind(status_lower)
            or status_lower in ("fail", "failed", "failure", "degraded", "unhealthy")
        )
        if not (has_error_payload or type_marker or status_marker):
            return ""

        fields = (
            "error",
            "warning",
            "error_message",
            "errorMessage",
            "status",
            "message",
            "text",
            "content",
            "detail",
            "details",
            "reason",
            "code",
            "type",
            "kind",
            "payload",
            "data",
        )
        fragments: list[Any] = []
        for field in fields:
            value = self._chunk_field(chunk, field)
            if value is not None and value != "":
                fragments.append(value)
        if isinstance(chunk, dict):
            for key, value in chunk.items():
                if (
                    str(key) not in fields
                    and not _is_sensitive_warning_key(key)
                    and value is not None
                    and value != ""
                ):
                    fragments.append(value)
        elif not fragments:
            fragments.append(str(chunk))
        return build_warning_text(
            f"agy {type_name or 'chunk'}",
            *fragments,
            scrubber=self._scrubber,
        )

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome:
        from google.antigravity import types as ag_types

        if self._agent is None:
            await self.start()

        self._callbacks = callbacks
        prompt = sanitize_utf8(prompt)
        message_id = sanitize_utf8(f"msg-{turn_id}")
        self._turn_message_id = message_id
        self._ensure_step_observer_installed()
        text_parts: list[str] = []
        response = None
        try:
            response = await self._agent.chat(prompt)
            async for chunk in _iter_response_chunks(response.chunks):
                if isinstance(chunk, ag_types.Thought):
                    text = sanitize_utf8(chunk.text)
                    if text:
                        await callbacks.emit_event(
                            harness_pb2.SessionEvent(
                                event_id=_new_event_id(),
                                timestamp_unix_nano=_now_unix_nano(),
                                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
                                message_id=message_id,
                                text=text,
                            )
                        )
                elif isinstance(chunk, ag_types.Text):
                    text = sanitize_utf8(chunk.text)
                    if text:
                        text_parts.append(text)
                        await callbacks.emit_event(
                            harness_pb2.SessionEvent(
                                event_id=_new_event_id(),
                                timestamp_unix_nano=_now_unix_nano(),
                                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                                message_id=message_id,
                                text=text,
                            )
                        )
                elif isinstance(chunk, ag_types.ToolCall):
                    tname = sanitize_utf8(
                        chunk.name.value if hasattr(chunk.name, "value") else str(chunk.name)
                    )
                    await callbacks.emit_event(
                        harness_pb2.SessionEvent(
                            event_id=_new_event_id(),
                            timestamp_unix_nano=_now_unix_nano(),
                            kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                            tool_call_id=sanitize_utf8(chunk.id or ""),
                            tool_name=tname,
                            arguments_json=dumps_utf8_bytes(chunk.args or {}),
                        )
                    )
                elif isinstance(chunk, ag_types.ToolResult):
                    tname = sanitize_utf8(
                        chunk.name.value if hasattr(chunk.name, "value") else str(chunk.name)
                    )
                    await callbacks.emit_event(
                        harness_pb2.SessionEvent(
                            event_id=_new_event_id(),
                            timestamp_unix_nano=_now_unix_nano(),
                            kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
                            tool_call_id=sanitize_utf8(chunk.id or ""),
                            tool_name=tname,
                            error_message=sanitize_utf8(chunk.error or ""),
                        )
                    )
                else:
                    warning_text = self._warning_text_from_chunk(chunk)
                    if warning_text:
                        with contextlib.suppress(Exception):
                            await callbacks.emit_event(
                                harness_pb2.SessionEvent(
                                    event_id=_new_event_id(),
                                    timestamp_unix_nano=_now_unix_nano(),
                                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                                    message_id=message_id,
                                    text=warning_text,
                                )
                            )

            usage = response.usage_metadata
            if usage is not None:
                await callbacks.emit_event(
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE,
                        usage=harness_pb2.TokenUsage(
                            model=sanitize_utf8(self._params.model),
                            input_tokens=int(usage.prompt_token_count or 0),
                            output_tokens=int(usage.candidates_token_count or 0),
                            reasoning_tokens=int(usage.thoughts_token_count or 0),
                            cache_read_tokens=int(usage.cached_content_token_count or 0),
                        ),
                    )
                )

            await callbacks.emit_event(
                harness_pb2.SessionEvent(
                    event_id=_new_event_id(),
                    timestamp_unix_nano=_now_unix_nano(),
                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_IDLE,
                )
            )
            return TurnOutcome(
                assistant_message_id=sanitize_utf8(message_id),
                final_content=sanitize_utf8("".join(text_parts)),
            )
        except asyncio.CancelledError:
            if response is not None:
                with contextlib.suppress(Exception):
                    await response.cancel()
            raise
        finally:
            self._callbacks = None
            self._turn_message_id = ""

    async def resume(self) -> None:
        if self._agent is None:
            await self.start()

    async def read_mcp_resource(
        self, server_name: str, uri: str
    ) -> list[harness_pb2.MCPResourceContent]:
        raise NotImplementedError("MCP resource reading is not supported by google-antigravity SDK")

    async def close(self) -> None:
        try:
            if self._entered and self._agent is not None:
                try:
                    await self._agent.__aexit__(None, None, None)
                finally:
                    self._entered = False
                    self._agent = None
        finally:
            if self._temp_stage_root:
                shutil.rmtree(self._temp_stage_root, ignore_errors=True)
                self._temp_stage_root = None
            for key, sess in list(self._backend._sessions.items()):
                if sess is self:
                    self._backend._sessions.pop(key, None)


class GoogleAntigravityBackend:
    """Production AgentBackend backed by google-antigravity LocalAgentConfig."""

    def __init__(self) -> None:
        self._sessions: dict[str, GoogleAntigravitySession] = {}

    def build_agent_config(
        self,
        params: SessionOpenParams,
        tool_callables: list[Any],
        hooks: list[Any],
    ) -> Any:
        config, _ = self._build_agent_config_with_stage_root(params, tool_callables, hooks)
        return config

    def _build_agent_config_with_stage_root(
        self,
        params: SessionOpenParams,
        tool_callables: list[Any],
        hooks: list[Any],
    ) -> tuple[Any, str | None]:
        from google.antigravity import CapabilitiesConfig, LocalAgentConfig
        from google.antigravity import types as ag_types
        from google.antigravity.hooks import policy

        disabled: list[ag_types.BuiltinTools] = []
        enabled: list[ag_types.BuiltinTools] | None = None

        if params.available_tools_configured:
            enabled = _parse_builtin_tools(params.available_tools)
        if params.excluded_tools_configured:
            disabled.extend(_parse_builtin_tools(params.excluded_tools))

        if params.permission_mode == "read_only":
            for mut_tool in (
                ag_types.BuiltinTools.CREATE_FILE,
                ag_types.BuiltinTools.EDIT_FILE,
                ag_types.BuiltinTools.RUN_COMMAND,
                ag_types.BuiltinTools.GENERATE_IMAGE,
            ):
                if mut_tool not in disabled:
                    disabled.append(mut_tool)
            policies: list[Any] | None = None
        else:
            policies = [policy.allow_all()]

        caps = CapabilitiesConfig(
            agent_behavior=ag_types.AgentBehavior.AUTONOMOUS,
            enabled_tools=enabled,
            disabled_tools=disabled or None,
        )

        mcp_configs: list[Any] = []
        for srv in params.mcp_servers:
            which = srv.WhichOneof("transport")
            if which == "stdio":
                mcp_configs.append(
                    ag_types.McpStdioServer(
                        name=srv.name,
                        command=srv.stdio.command,
                        args=list(srv.stdio.args),
                        env=dict(srv.stdio.env) or None,
                    )
                )
            elif which == "http":
                timeout_sec = (srv.timeout_ms / 1000.0) if srv.timeout_ms > 0 else 30.0
                mcp_configs.append(
                    ag_types.McpStreamableHttpServer(
                        name=srv.name,
                        url=srv.http.url,
                        headers=dict(srv.http.headers) or None,
                        timeout=timeout_sec,
                    )
                )

        # Keep GEMINI_API_KEY / GOOGLE_API_KEY in SDK api_key config rather than shell env.
        api_key = params.harness_env.get("GEMINI_API_KEY") or params.harness_env.get("GOOGLE_API_KEY")
        sdk_env = {
            k: v
            for k, v in params.harness_env.items()
            if k not in ("GEMINI_API_KEY", "GOOGLE_API_KEY")
        }

        effective_model_name = params.profile.strip() or params.model.strip() or None
        effort_raw = params.reasoning_effort.strip().lower()
        effective_model: Any = effective_model_name
        if effort_raw:
            try:
                tlevel = ag_types.ThinkingLevel(effort_raw)
                effective_model = ag_types.ModelTarget(
                    name=effective_model_name or "gemini-4-hydrogen",
                    types=[ag_types.ModelType.TEXT],
                    endpoint=ag_types.GeminiAPIEndpoint(
                        api_key=api_key,
                        options=ag_types.GeminiModelOptions(thinking_level=tlevel),
                    ),
                )
            except ValueError:
                effective_model = effective_model_name

        workspaces = [params.working_directory] if params.working_directory else None
        save_dir = params.session_store_directory or None
        raw_conv_id = params.resume_session_id or params.session_id
        conv_id: str | None = None
        if raw_conv_id:
            if len(raw_conv_id) >= 32 and re.fullmatch(r"[a-zA-Z0-9-]+", raw_conv_id):
                conv_id = raw_conv_id
            else:
                conv_id = str(uuid.uuid5(uuid.NAMESPACE_URL, f"sofa:antigravity:{raw_conv_id}"))

        effective_skills_paths, active_entries, _, temp_stage_root = _prepare_skills(params)
        combined_instructions = _build_system_instructions_with_skills(
            params.system_prompt or "", active_entries
        )

        kwargs: dict[str, Any] = {
            "system_instructions": combined_instructions or None,
            "capabilities": caps,
            "tools": tool_callables or None,
            "hooks": hooks or None,
            "mcp_servers": mcp_configs or None,
            "workspaces": workspaces,
            "env": sdk_env or None,
            "conversation_id": conv_id,
            "save_dir": save_dir,
            "skills_paths": effective_skills_paths or None,
            "model": effective_model,
            "api_key": api_key,
        }
        if policies is not None:
            kwargs["policies"] = policies
        if params.resume_session_id:
            kwargs["session_continuation_mode"] = ag_types.SessionContinuationMode.RESUME_OR_FAIL

        return LocalAgentConfig(**kwargs), temp_stage_root

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]:
        if params.resume_session_id:
            existing = self._sessions.get(params.resume_session_id)
            if existing is not None:
                return params.resume_session_id, True, existing
            if not params.session_store_directory:
                raise KeyError(f"session not found: {params.resume_session_id}")
            session = GoogleAntigravitySession(self, params)
            await session.start()
            self._sessions[params.resume_session_id] = session
            return params.resume_session_id, True, session

        sess_id = params.session_id or f"sess-ag-{uuid.uuid4().hex[:10]}"
        session = GoogleAntigravitySession(self, params)
        await session.start()
        self._sessions[sess_id] = session
        return sess_id, False, session


class ScriptedFakeSession:
    """Deterministic offline session used in unit tests and Podman integration tests."""

    def __init__(self, params: SessionOpenParams) -> None:
        self.params = params
        self._host_tool_names = {spec.name for spec in params.host_tools}
        eff_paths, active_entries, eff_skills, temp_stage_root = _prepare_skills(params)
        self._temp_stage_root = temp_stage_root
        self.effective_skill_directories = eff_paths
        self.effective_skills = eff_skills
        self.effective_system_instructions = _build_system_instructions_with_skills(
            params.system_prompt or "", active_entries
        )

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome:
        message_id = f"msg-{turn_id}"

        # Verify harness_env secrets did NOT leak into os.environ.
        for key in self.params.harness_env:
            if key in os.environ:
                raise RuntimeError(f"harness_env secret {key} leaked into os.environ")

        await callbacks.emit_event(
            harness_pb2.SessionEvent(
                event_id=_new_event_id(),
                timestamp_unix_nano=_now_unix_nano(),
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
                message_id=message_id,
                text="Planning antigravity execution step",
            )
        )
        await callbacks.emit_event(
            harness_pb2.SessionEvent(
                event_id=_new_event_id(),
                timestamp_unix_nano=_now_unix_nano(),
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                message_id=message_id,
                text="Running scripted antigravity turn",
            )
        )
        await callbacks.emit_event(
            harness_pb2.SessionEvent(
                event_id=_new_event_id(),
                timestamp_unix_nano=_now_unix_nano(),
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE,
                usage=harness_pb2.TokenUsage(
                    model=self.params.model,
                    input_tokens=32,
                    output_tokens=16,
                    reasoning_tokens=8,
                ),
            )
        )

        is_qc = self.params.permission_mode == "read_only" or "sofa_qc_submit_verdict" in self._host_tool_names
        if is_qc:
            final_text = await self._run_qc(callbacks)
        else:
            final_text = await self._run_work(callbacks)

        await callbacks.emit_event(
            harness_pb2.SessionEvent(
                event_id=_new_event_id(),
                timestamp_unix_nano=_now_unix_nano(),
                kind=harness_pb2.SESSION_EVENT_KIND_SESSION_IDLE,
            )
        )
        return TurnOutcome(assistant_message_id=message_id, final_content=final_text)

    async def _run_work(self, callbacks: TurnCallbacks) -> str:
        ws = Path(self.params.working_directory or "/workspace")
        artifacts_dir = _resolve_artifacts_dir()

        args_bytes = json.dumps({"path": "allowed/feature.txt", "content": "feature-v1\n"}).encode("utf-8")
        dec = await callbacks.pre_tool_use("tc-ag-edit-1", "edit_file", args_bytes)
        if not dec.allow:
            raise RuntimeError(f"built-in edit_file denied: {dec.deny_reason}")

        try:
            allowed_dir = ws / "allowed"
            allowed_dir.mkdir(parents=True, exist_ok=True)
            (allowed_dir / "feature.txt").write_text("feature-v1\n", encoding="utf-8")
            artifacts_dir.mkdir(parents=True, exist_ok=True)
            (artifacts_dir / "report.json").write_text('{"harness":"antigravity","status":"ok"}\n', encoding="utf-8")
        except Exception as exc:
            await callbacks.post_tool_use("tc-ag-edit-1", "edit_file", False, str(exc))
            raise
        await callbacks.post_tool_use("tc-ag-edit-1", "edit_file", True, "")

        if "sofa_checkpoint" in self._host_tool_names:
            await callbacks.invoke_host_tool(
                "tc-ag-ckpt-1",
                "sofa_checkpoint",
                json.dumps(
                    {
                        "completed": ["implemented feature.txt and report.json"],
                        "next_steps": ["complete work"],
                    }
                ).encode("utf-8"),
            )
        if "sofa_complete_work" in self._host_tool_names:
            await callbacks.invoke_host_tool(
                "tc-ag-complete-1",
                "sofa_complete_work",
                json.dumps({"summary": "feature.txt and report.json ready"}).encode("utf-8"),
            )
        return "work completed"

    async def _run_qc(self, callbacks: TurnCallbacks) -> str:
        ws = Path(self.params.working_directory or "/workspace")
        artifacts_dir = _resolve_artifacts_dir()
        issues: list[dict[str, str]] = []

        # 1. Verify workspace is physically read-only.
        try:
            (ws / "allowed" / "qc_tamper.txt").write_text("bad", encoding="utf-8")
            issues.append(
                {
                    "criterion": "read_only_isolation",
                    "code": "workspace_writable",
                    "message": "QC container was unexpectedly able to write to /workspace",
                }
            )
        except OSError:
            pass

        # 2. Verify the artifacts report.json is physically read-only.
        try:
            (artifacts_dir / "report.json").write_text("tampered", encoding="utf-8")
            issues.append(
                {
                    "criterion": "read_only_isolation",
                    "code": "artifacts_writable",
                    "message": f"QC container was unexpectedly able to write to {artifacts_dir / 'report.json'}",
                }
            )
        except OSError:
            pass

        # 3. Verify frozen workspace and artifact contents match Work output.
        feat_path = ws / "allowed" / "feature.txt"
        if not feat_path.exists() or feat_path.read_text(encoding="utf-8").strip() != "feature-v1":
            issues.append(
                {
                    "criterion": "feature_content",
                    "code": "missing_feature",
                    "message": f"unexpected feature.txt at {feat_path}",
                }
            )

        rep_path = artifacts_dir / "report.json"
        if not rep_path.exists() or '"harness":"antigravity"' not in rep_path.read_text(encoding="utf-8"):
            issues.append(
                {
                    "criterion": "feature_content",
                    "code": "missing_report",
                    "message": f"unexpected report.json at {rep_path}",
                }
            )

        if issues and "sofa_qc_open_issues" in self._host_tool_names:
            await callbacks.invoke_host_tool(
                "tc-ag-qc-issues",
                "sofa_qc_open_issues",
                json.dumps({"issues": issues}).encode("utf-8"),
            )
            if "sofa_qc_submit_verdict" in self._host_tool_names:
                await callbacks.invoke_host_tool(
                    "tc-ag-qc-verdict",
                    "sofa_qc_submit_verdict",
                    json.dumps({"decision": "revise", "summary": "qc verification failed"}).encode("utf-8"),
                )
        elif "sofa_qc_submit_verdict" in self._host_tool_names:
            await callbacks.invoke_host_tool(
                "tc-ag-qc-verdict",
                "sofa_qc_submit_verdict",
                json.dumps(
                    {
                        "decision": "pass",
                        "summary": "verified read-only workspace and antigravity report.json",
                    }
                ).encode("utf-8"),
            )
        return "qc completed"

    async def resume(self) -> None:
        return None

    async def read_mcp_resource(
        self, server_name: str, uri: str
    ) -> list[harness_pb2.MCPResourceContent]:
        return []

    async def close(self) -> None:
        if self._temp_stage_root:
            shutil.rmtree(self._temp_stage_root, ignore_errors=True)
            self._temp_stage_root = None


class ScriptedFakeBackend:
    """Offline AgentBackend returning ScriptedFakeSession instances."""

    def __init__(self) -> None:
        self._sessions: dict[str, ScriptedFakeSession] = {}

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]:
        if params.resume_session_id:
            existing = self._sessions.get(params.resume_session_id)
            if existing is not None:
                return params.resume_session_id, True, existing
            if params.session_store_directory:
                marker = Path(params.session_store_directory) / f"{params.resume_session_id}.marker"
                if marker.is_file():
                    session = ScriptedFakeSession(params)
                    self._sessions[params.resume_session_id] = session
                    return params.resume_session_id, True, session
            raise KeyError(f"session not found: {params.resume_session_id}")

        sess_id = params.session_id or f"sess-ag-{uuid.uuid4().hex[:10]}"
        if params.session_store_directory:
            store_dir = Path(params.session_store_directory)
            store_dir.mkdir(parents=True, exist_ok=True)
            (store_dir / f"{sess_id}.marker").write_text("ok\n", encoding="utf-8")

        session = ScriptedFakeSession(params)
        self._sessions[sess_id] = session
        return sess_id, False, session


class HybridBackend:
    """Dual-mode backend supporting both `agy acp` (OAuth/key) and `google-antigravity` SDK (`key` mode)."""

    def __init__(self) -> None:
        from sofa_harness_agy.acp_backend import AgyACPBackend

        self._key_sdk = GoogleAntigravityBackend()
        self._acp = AgyACPBackend()
        self._fake = ScriptedFakeBackend()

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]:
        if params.harness_options.get("backend") == "fake_scripted":
            return await self._fake.open_session(params)

        mode = str(params.harness_options.get("mode") or "auto").strip().lower()
        if mode in ("key", "sdk"):
            return await self._key_sdk.open_session(params)
        if mode == "acp":
            return await self._acp.open_session(params)

        has_api_key = bool(
            params.harness_env.get("GEMINI_API_KEY") or params.harness_env.get("GOOGLE_API_KEY")
        )
        if has_api_key:
            return await self._key_sdk.open_session(params)
        return await self._acp.open_session(params)
