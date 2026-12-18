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

from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.utf8_guard import dumps_utf8_bytes, sanitize_json_value, sanitize_utf8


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
        tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        command_preview: str = "",
    ) -> harness_pb2.PreToolUseDecision: ...

    async def post_tool_use(
        self,
        tool_call_id: str,
        tool_name: str,
        succeeded: bool,
        error_message: str,
        command_preview: str = "",
        exit_code: int | None = None,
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
        for needle in (
            "authentication",
            "unauthorized",
            "invalid api key",
            "invalid x-api-key",
            "api key not valid",
        )
    )


def _has_rate_limit_signal(lower: str) -> bool:
    return any(
        needle in lower
        for needle in (
            "rate_limit",
            "rate limit",
            "too many requests",
            "resource_exhausted",
        )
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

        if isinstance(exc, KeyError) or "session not found" in lower:
            return _error_detail(
                harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND, status_code or 404, msg
            )

        permanent_category, permanent_status = _permanent_status_category(
            structured_status, text_status
        )
        if permanent_category:
            return _error_detail(permanent_category, permanent_status, msg)

        if _has_auth_signal(lower):
            return _error_detail(
                harness_pb2.ERROR_CATEGORY_AUTHENTICATION, status_code or 401, msg
            )
        if _has_rate_limit_signal(lower):
            return _error_detail(harness_pb2.ERROR_CATEGORY_RATE_LIMIT, status_code or 429, msg)
        if any(
            needle in lower for needle in ("authorization", "forbidden", "permission denied")
        ):
            return _error_detail(
                harness_pb2.ERROR_CATEGORY_AUTHORIZATION, status_code or 403, msg
            )
        if any(needle in lower for needle in ("quota", "insufficient_quota", "billing")):
            return _error_detail(harness_pb2.ERROR_CATEGORY_QUOTA, status_code, msg)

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
            for needle in (
                "context_limit",
                "context length",
                "context window",
                "maximum context",
                "token limit",
                "too many tokens",
            )
        ):
            return _error_detail(
                harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT, status_code or 400, msg
            )

        if status_code == 408 or status_code >= 500 or (
            not (400 <= status_code < 500) and _is_mid_stream_disconnect(lower)
        ):
            return _error_detail(harness_pb2.ERROR_CATEGORY_TRANSIENT, status_code or 503, msg)

        return _error_detail(harness_pb2.ERROR_CATEGORY_INTERNAL, status_code, msg)
    except BaseException:
        return _error_detail(
            harness_pb2.ERROR_CATEGORY_INTERNAL, 0, "exception classification failed"
        )


def _now_unix_nano() -> int:
    return time.time_ns()


def _new_event_id() -> str:
    return f"ev-{uuid.uuid4().hex[:12]}"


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
        self._agent: Any = None
        self._entered = False
        self._tool_call_names: dict[str, str] = {}
        self._tool_command_previews: dict[str, str] = {}
        self._active_tool_calls: list[tuple[str, str, bool]] = []
        self._last_tool_call_id = ""
        self._last_command_preview = ""
        self._temp_stage_root: str | None = None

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
            call_id = f"tc-{uuid.uuid4().hex[:12]}"
            args_bytes = dumps_utf8_bytes(kwargs)
            resp = await cb.invoke_host_tool(call_id, tool_name, args_bytes)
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
            explicit_call_id = sanitize_utf8(call.id or "")
            call_id = explicit_call_id or f"tc-{uuid.uuid4().hex[:12]}"
            self._tool_call_names[call_id] = name
            args_bytes = dumps_utf8_bytes(call.args or {})
            tool_category, command_preview = classify_agy_tool(name, call.args)
            command_preview = sanitize_utf8(command_preview)
            self._tool_command_previews[call_id] = command_preview
            self._active_tool_calls.append((call_id, name, bool(explicit_call_id)))
            self._last_tool_call_id = call_id
            self._last_command_preview = command_preview
            decision = await cb.pre_tool_use(
                call_id, name, args_bytes, tool_category, command_preview
            )
            if not decision.allow:
                return ag_types.HookResult(
                    allow=False,
                    message=sanitize_utf8(decision.deny_reason or "denied by sofa host gate"),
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
            result_call_id = sanitize_utf8(result.id or "")
            call_id = result_call_id
            active_index = next(
                (
                    idx
                    for idx, (active_id, active_name, _) in enumerate(self._active_tool_calls)
                    if (result_call_id and active_id == result_call_id)
                    or active_name == name
                ),
                None,
            )
            active_id = ""
            if active_index is not None:
                active_id, _, had_explicit_id = self._active_tool_calls.pop(active_index)
                if not had_explicit_id or not result_call_id:
                    call_id = active_id
            if not call_id:
                call_id = self._last_tool_call_id or f"tc-{uuid.uuid4().hex[:12]}"
            command_preview = self._tool_command_previews.pop(call_id, "")
            if not command_preview and active_id and active_id != call_id:
                command_preview = self._tool_command_previews.pop(active_id, "")
            if not command_preview:
                command_preview = self._last_command_preview
            if call_id == self._last_tool_call_id:
                self._last_tool_call_id = ""
                self._last_command_preview = ""
            err_msg = sanitize_utf8(
                result.error or (str(result.exception) if result.exception else "")
            )
            succeeded = result.error is None and result.exception is None
            await cb.post_tool_use(call_id, name, succeeded, err_msg, sanitize_utf8(command_preview))

        @ag_hooks.on_tool_error
        async def _on_tool_error(exc: Exception) -> str | None:
            return sanitize_utf8(str(exc))

        return [_pre_tool_decide, _post_tool, _on_tool_error]

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome:
        from google.antigravity import types as ag_types

        if self._agent is None:
            await self.start()

        self._callbacks = callbacks
        self._active_tool_calls.clear()
        self._tool_command_previews.clear()
        self._last_tool_call_id = ""
        self._last_command_preview = ""
        prompt = sanitize_utf8(prompt)
        message_id = sanitize_utf8(f"msg-{turn_id}")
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
        artifacts_dir = Path("/.sofa/artifacts")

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
        artifacts_dir = Path("/.sofa/artifacts")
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

        # 2. Verify /.sofa/artifacts/report.json is physically read-only.
        try:
            (artifacts_dir / "report.json").write_text("tampered", encoding="utf-8")
            issues.append(
                {
                    "criterion": "read_only_isolation",
                    "code": "artifacts_writable",
                    "message": "QC container was unexpectedly able to write to /.sofa/artifacts/report.json",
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
