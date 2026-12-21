"""ClaudeAgentBackend: real claude-agent-sdk session wiring for the sofa harness."""

from __future__ import annotations

import asyncio
import contextlib
import copy
import json
import logging
import os
import re
import time
import uuid
from collections import deque
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from nib_harness_sdk import HostToolNamespace, harness_pb2

from sofa_harness_claude.auth import (
    PROVIDER_CREDENTIAL_ENV_KEYS,
    AuthResolution,
    child_env_with_proxy,
    default_is_container,
    parse_auth_mode,
    resolve_auth,
)
from sofa_harness_claude.backend import (
    AgentSession,
    AuthenticationError,
    SessionNotFoundError,
    SessionOpenParams,
    TurnCallbacks,
    TurnOutcome,
    UnsupportedCapabilityError,
    resolve_wire_model,
)
from sofa_harness_claude.proxy import AuthProxy
from sofa_harness_claude.scrub import REDACTED, Scrubber, default_scrubber
from sofa_harness_claude.utf8_guard import sanitize_proto_strings, sanitize_utf8

logger = logging.getLogger(__name__)

PERMISSION_MODE_DEFAULT = "default"
PERMISSION_MODE_READ_ONLY = "read_only"

# Built-in Claude Code tools the harness can allow-list.
BUILTIN_TOOL_NAMES = (
    "Task",
    "Agent",
    "Bash",
    "BashOutput",
    "KillBash",
    "KillShell",
    "Glob",
    "Grep",
    "LS",
    "Read",
    "NotebookRead",
    "Edit",
    "MultiEdit",
    "Write",
    "NotebookEdit",
    "NotebookWrite",
    "WebFetch",
    "WebSearch",
    "TodoWrite",
    "SlashCommand",
    "ExitPlanMode",
    "EnterPlanMode",
    "EnterWorktree",
    "ExitWorktree",
    "Workflow",
    "CronCreate",
    "CronDelete",
    "CronList",
    "ScheduleWakeup",
    "Monitor",
    "PowerShell",
    "TaskCreate",
    "TaskUpdate",
    "TaskList",
    "TaskGet",
    "TaskStop",
    "TaskOutput",
    "ListAgents",
    "Skill",
    "AskUserQuestion",
    "ListMcpResourcesTool",
    "ReadMcpResourceTool",
)
# Host tools are always eagerly loaded, so the CLI's synthetic tool-discovery
# helper must never be offered: models that see it sometimes answer with raw
# <tool_use> XML instead of a structured tool call. Denying it also removes it
# from the model's context.
ALWAYS_DENIED_TOOLS = ("ToolSearch",)
WRITE_TOOL_NAMES = frozenset({"Write", "Edit", "MultiEdit", "NotebookEdit", "NotebookWrite"})
READ_TOOL_NAMES = frozenset(
    {"Read", "NotebookRead", "Glob", "Grep", "LS", "WebFetch", "WebSearch"}
)
AUTO_COMPACT_WINDOW_ENV = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"
CLAUDE_WINDOW_ONLY_COMPACT_RATIO = 0.95
CONTEXT_USAGE_PROBE_TIMEOUT_SECONDS = 5.0
COMMAND_PREVIEW_MAX_CHARS = 4096

# Tool-observability budgets: the host projects only SessionEvent.text into its log stream, so
# summaries must stay readable without letting a large tool argument or result blow up the log.
TOOL_ARGUMENT_SUMMARY_MAX_CHARS = 400
TOOL_RESULT_SUMMARY_MAX_CHARS = 2000
TOOL_SHELL_OUTPUT_MAX_CHARS = 8000
TOOL_ARGUMENTS_JSON_MAX_BYTES = 64 * 1024
WARNING_TEXT_MAX_CHARS = 2000
STDERR_TAIL_MAX_LINES = 40
STDERR_WARNING_MIN_INTERVAL_SECONDS = 5.0
_CREDENTIAL_ARGUMENT_KEYS = frozenset(
    {
        "authorization",
        "proxy_authorization",
        "authentication",
        "api_key",
        "apikey",
        "x_api_key",
        "bearer",
        "bearer_token",
        "token",
        "access_token",
        "refresh_token",
        "id_token",
        "auth_token",
        "secret",
        "client_secret",
        "password",
        "passwd",
        "credential",
        "credentials",
        "cookie",
        "set_cookie",
    }
)
_CREDENTIAL_ARGUMENT_KEY_SUFFIXES = (
    "_authorization",
    "_authentication",
    "_api_key",
    "_apikey",
    "_token",
    "_secret",
    "_password",
    "_passwd",
    "_credential",
    "_credentials",
    "_cookie",
)
_KEY_NORMALIZER = re.compile(r"[^a-z0-9]+")


def _credential_argument_key(key: str) -> bool:
    normalized = _KEY_NORMALIZER.sub("_", key.strip().lower()).strip("_")
    return normalized in _CREDENTIAL_ARGUMENT_KEYS or normalized.endswith(
        _CREDENTIAL_ARGUMENT_KEY_SUFFIXES
    )

_STDERR_ERROR_PATTERN = re.compile(
    r"(?i)("
    r"connect(?:ion)?\s*(?:error|refused|reset|closed|failed|failure)|"
    r"econn(?:refused|reset|aborted)|enetunreach|ehostunreach|"
    r"socket\s*(?:hang up|error|closed|reset)|network\s*(?:error|unreachable)|"
    r"timed?\s*out|timeout|"
    r"retry(?:ing)?|retries|"
    r"rate[_\s-]?limit|too\s+many\s+requests|"
    r"overloaded(?:[_\s-]?error)?|"
    r"api\s*error|upstream\s*(?:error|failed|unreachable)|"
    r"proxy\s*(?:error|failed|failure)|fetch\s+failed|"
    r"(?:http|status(?:\s*code)?|code|error)\s*[:=#]?\s*(?:429|5\d\d)|"
    r"\b(?:429|500|502|503|504|520|521|522|523|524|529)\b\s*"
    r"(?:service|bad|internal|gateway|overloaded|too\s+many|error|unavailable|timeout)"
    r")"
)

_FILE_PATH_TOOL_NAMES = frozenset(
    {"Read", "Edit", "MultiEdit", "Write", "NotebookRead", "NotebookEdit"}
)
_PATTERN_TOOL_NAMES = frozenset({"Grep", "Glob"})


class SDKUnavailableError(RuntimeError):
    """Raised when claude-agent-sdk is not importable in the plugin runtime."""


def _bound_warning(
    scrubber: Scrubber | None,
    text: str,
    limit: int = WARNING_TEXT_MAX_CHARS,
) -> str:
    value = (scrubber or default_scrubber).scrub(str(text or "")).strip()
    if len(value) > limit:
        if limit > 3:
            value = value[: limit - 3].rstrip() + "..."
        else:
            value = value[:limit]
    return value


def stderr_indicates_upstream_error(line: str) -> bool:
    return bool(_STDERR_ERROR_PATTERN.search(line or ""))


_WARNING_SUBTYPE_HINTS = (
    "retry",
    "error",
    "warning",
    "rate_limit",
    "rate-limit",
    "ratelimit",
    "overload",
    "timeout",
    "unavailable",
)
_PAYLOAD_WARNING_KEYS = (
    "message",
    "error",
    "detail",
    "reason",
    "text",
    "content",
    "status",
    "status_code",
    "status_message",
    "attempt",
    "retry_after",
    "type",
)
_PAYLOAD_WARNING_PATTERN = re.compile(
    r"(?i)(retry|error|warning|rate[ _-]?limit|too many requests|overloaded|"
    r"unavailable|timed? out|connection|failed|failure)"
)


def _payload_warning_summary(data: Any) -> str:
    if isinstance(data, Mapping):
        parts: list[str] = []
        for key in _PAYLOAD_WARNING_KEYS:
            value = data.get(key)
            if value is None or value == "":
                continue
            if isinstance(value, (Mapping, list, tuple)):
                try:
                    rendered = json.dumps(value, ensure_ascii=False, default=str)
                except (TypeError, ValueError):
                    rendered = str(value)
            else:
                rendered = str(value)
            parts.append(f"{key}: {rendered}")
        return "; ".join(parts)
    if data in (None, ""):
        return ""
    if isinstance(data, (list, tuple)):
        return "; ".join(str(entry) for entry in data if entry not in (None, ""))
    return str(data)


def system_message_warning_text(message: Any) -> str | None:
    subtype = str(getattr(message, "subtype", "") or "")
    subtype_lower = subtype.lower()
    payload = _payload_warning_summary(getattr(message, "data", None))
    subtype_warning = subtype_lower in {"api_retry", "error", "warning"} or any(
        hint in subtype_lower for hint in _WARNING_SUBTYPE_HINTS
    )
    payload_warning = bool(payload and _PAYLOAD_WARNING_PATTERN.search(payload))
    if not (subtype_warning or payload_warning):
        return None
    label = f"claude system {subtype}" if subtype else "claude system message"
    return f"{label}: {payload}" if payload else label


def stream_event_error_text(event: Mapping[str, Any]) -> str | None:
    if event.get("type") != "error":
        return None
    parts: list[str] = []
    for key in ("message", "error", "detail", "reason", "type"):
        value = event.get(key)
        if value in (None, "") or key == "type":
            continue
        if isinstance(value, Mapping):
            inner = _payload_warning_summary(value)
            if inner:
                parts.append(inner)
            elif value:
                try:
                    parts.append(json.dumps(value, ensure_ascii=False, default=str))
                except (TypeError, ValueError):
                    parts.append(str(value))
        else:
            parts.append(str(value))
    detail = "; ".join(parts)
    return f"claude stream error: {detail}" if detail else "claude stream error"


class RuntimeDiagnostics:
    """Bounded child-stderr tail plus rate-limited scrubbed warning forwarding."""

    def __init__(
        self,
        scrubber: Scrubber | None = None,
        *,
        tail: deque[str] | None = None,
        min_warning_interval: float = STDERR_WARNING_MIN_INTERVAL_SECONDS,
    ) -> None:
        self.scrubber = scrubber or default_scrubber
        self.stderr_tail: deque[str] = tail if tail is not None else deque(maxlen=STDERR_TAIL_MAX_LINES)
        self._min_warning_interval = min_warning_interval
        self._last_warning_at: float | None = None
        self._warning_sink: Callable[[str], Any] | None = None

    def bind_warning_sink(self, sink: Callable[[str], Any] | None) -> None:
        self._warning_sink = sink

    def emit_warning(self, message: str) -> bool:
        sink = self._warning_sink
        if sink is None:
            return False
        text = _bound_warning(self.scrubber, message)
        if not text:
            return False
        try:
            result = sink(text)
        except Exception:  # noqa: BLE001 - warning delivery must never crash the loop
            return False
        return True if result is None else bool(result)

    def handle_stderr(self, line: str) -> None:
        try:
            text = _bound_warning(self.scrubber, line)
            if not text:
                return
            self.stderr_tail.append(text)
            # Supplying options.stderr stops the SDK from inheriting our stderr,
            # so preserve scrubbed CLI diagnostics in the worker plugin log for
            # every line, independent of active-turn warning delivery.
            with contextlib.suppress(Exception):
                logger.warning("claude stderr: %s", text)
            if self._warning_sink is None:
                return
            if not stderr_indicates_upstream_error(text):
                return
            now = time.monotonic()
            if (
                self._last_warning_at is not None
                and now - self._last_warning_at < self._min_warning_interval
            ):
                return
            if self.emit_warning(f"claude stderr: {text}"):
                self._last_warning_at = now
        except Exception:  # noqa: BLE001 - stderr callback is awaited by the SDK loop
            return


@dataclass(slots=True)
class ClaudeRuntime:
    """Everything needed to construct a Claude SDK session."""

    options: Any
    env: dict[str, str]
    host_tool_names: dict[str, str] = field(default_factory=dict)
    permission_mode: str = PERMISSION_MODE_DEFAULT
    bridge: HostToolBridge | None = None
    reported_window_tokens: int = 0
    effective_auto_compact_limit: int = 0
    diagnostics: RuntimeDiagnostics | None = None
    stderr_tail: deque[str] = field(
        default_factory=lambda: deque(maxlen=STDERR_TAIL_MAX_LINES)
    )


def select_tools(params: SessionOpenParams) -> list[str] | None:
    """Allow-list built-in tools; an explicit empty allow-list stays empty."""
    if not params.available_tools_configured:
        return None
    requested = set(params.available_tools)
    return [name for name in BUILTIN_TOOL_NAMES if name in requested]


def select_disallowed_tools(params: SessionOpenParams) -> list[str]:
    denied = set(params.excluded_tools)
    denied.update(ALWAYS_DENIED_TOOLS)
    return sorted(denied)


def is_host_tool(
    tool_name: str,
    host_tool_names: dict[str, str] | set[str],
    namespace: str = "",
) -> bool:
    ns = HostToolNamespace(namespace)
    if ns.is_host_tool(tool_name):
        return True
    if tool_name in host_tool_names:
        return True
    return ns.strip(tool_name) in host_tool_names


def restore_host_tool_name(tool_name: str, namespace: str = "") -> str:
    return HostToolNamespace(namespace).strip(tool_name or "")


def _truncate(text: str, limit: int) -> str:
    if limit <= 0 or len(text) <= limit:
        return text
    if limit <= 3:
        return text[:limit]
    return text[: limit - 3] + "..."


def _one_line(text: str) -> str:
    return re.sub(r"\s+", " ", text).strip()


def _scrub_structured_value(value: Any, scrubber: Scrubber | None) -> Any:
    if scrubber is None:
        return value
    if isinstance(value, str):
        return scrubber.scrub(value)
    if isinstance(value, Mapping):
        return {
            (scrubber.scrub(key) if isinstance(key, str) else key): _scrub_structured_value(
                entry, scrubber
            )
            for key, entry in value.items()
        }
    if isinstance(value, (list, tuple)):
        return [_scrub_structured_value(entry, scrubber) for entry in value]
    return value


def _compact_json(value: Any, scrubber: Scrubber | None = None) -> str:
    # Scrub string leaves before JSON escaping doubles backslashes, otherwise a
    # registered literal containing an escaped character no longer matches.
    safe_value = _scrub_structured_value(value, scrubber)
    try:
        encoded = json.dumps(
            safe_value, ensure_ascii=False, separators=(",", ":"), sort_keys=True
        )
    except (TypeError, ValueError):
        encoded = str(safe_value)
    return scrubber.scrub(encoded) if scrubber is not None else encoded


def _first_string(arguments: dict[str, Any], keys: tuple[str, ...]) -> str:
    for key in keys:
        value = arguments.get(key)
        if isinstance(value, str) and value.strip():
            return value
    return ""


def _bounded_summary(text: str, limit: int, scrubber: Scrubber | None) -> str:
    value = scrubber.scrub(text) if scrubber is not None else text
    return _truncate(_one_line(value), limit)


def tool_argument_summary(
    tool_name: str, arguments: Any, scrubber: Scrubber | None = None
) -> str:
    """Render a one-line, human-readable summary of a tool call's arguments."""
    if arguments is None:
        arguments = {}
    if not isinstance(arguments, dict):
        return _bounded_summary(
            _compact_json(arguments, scrubber), TOOL_ARGUMENT_SUMMARY_MAX_CHARS, scrubber
        )

    display = tool_name or ""
    summary = ""
    if display in {"Bash", "BashOutput", "KillBash"}:
        summary = _first_string(arguments, ("command", "shell_id"))
    elif display in _FILE_PATH_TOOL_NAMES:
        summary = _first_string(arguments, ("file_path", "notebook_path", "path"))
    elif display in _PATTERN_TOOL_NAMES:
        summary = _first_string(arguments, ("pattern", "glob", "path"))
    elif display == "LS":
        summary = _first_string(arguments, ("path",))
    elif display == "WebFetch":
        summary = _first_string(arguments, ("url", "prompt"))
    elif display == "WebSearch":
        summary = _first_string(arguments, ("query",))
    elif display in {"Task", "Agent"}:
        summary = _first_string(arguments, ("description", "subagent_type", "prompt"))

    if not summary:
        summary = _compact_json(arguments, scrubber)
    return _bounded_summary(summary, TOOL_ARGUMENT_SUMMARY_MAX_CHARS, scrubber)


def tool_result_content_text(value: Any, scrubber: Scrubber | None = None) -> str:
    """Flatten a tool result payload (str, dict, or content-block list) into plain text."""
    if value is None:
        return ""
    if isinstance(value, str):
        return scrubber.scrub(value) if scrubber is not None else value
    if isinstance(value, (bytes, bytearray)):
        decoded = bytes(value).decode("utf-8", errors="replace")
        return scrubber.scrub(decoded) if scrubber is not None else decoded
    if isinstance(value, Mapping):
        for key in ("text", "stdout", "stderr", "content"):
            item = value.get(key)
            if isinstance(item, str):
                return scrubber.scrub(item) if scrubber is not None else item
        return _compact_json(value, scrubber)
    if isinstance(value, (list, tuple)):
        parts = [tool_result_content_text(item, scrubber) for item in value]
        return "\n".join(part for part in parts if part)
    rendered = str(value)
    return scrubber.scrub(rendered) if scrubber is not None else rendered


def bash_shell_output(value: Any, scrubber: Scrubber | None = None) -> str:
    """Extract combined stdout/stderr text from a Bash tool result payload."""
    if isinstance(value, Mapping):
        chunks = [
            value[key]
            for key in ("stdout", "stderr")
            if isinstance(value.get(key), str) and value.get(key)
        ]
        if chunks:
            joined = "\n".join(chunks)
            return scrubber.scrub(joined) if scrubber is not None else joined
    return tool_result_content_text(value, scrubber)


def tool_result_summary(
    tool_name: str, value: Any, scrubber: Scrubber | None = None
) -> str:
    display = tool_name or ""
    text = (
        bash_shell_output(value, scrubber)
        if display == "Bash"
        else tool_result_content_text(value, scrubber)
    )
    if scrubber is not None:
        # Scrub the unbounded payload first so a credential crossing either the
        # raw bound or the preview cut cannot be truncated into a fragment.
        text = scrubber.scrub(text)
    # Bound before whitespace normalization so a huge payload is never re-scanned.
    limit = TOOL_RESULT_SUMMARY_MAX_CHARS * 4
    if len(text) > limit:
        text = text[:limit]
    return _truncate(_one_line(text), TOOL_RESULT_SUMMARY_MAX_CHARS)


def _is_sdk_instance(message: Any, sdk: Any, class_name: str) -> bool:
    cls = getattr(sdk, class_name, None)
    return cls is not None and isinstance(message, cls)


def _load_sdk() -> Any:
    try:
        import claude_agent_sdk
    except ModuleNotFoundError as exc:  # pragma: no cover - exercised via monkeypatch
        raise SDKUnavailableError(
            "claude-agent-sdk is not installed in this plugin runtime"
        ) from exc
    return claude_agent_sdk


def canonical_session_id(value: str) -> str:
    """Return the canonical RFC 4122 form of `value`, or "" when it is not a UUID.

    The Claude CLI persists one `<session-id>.jsonl` per conversation and derives
    the file name from the id verbatim, so the harness must agree with the SDK on
    exactly one spelling. Op-gradient ids such as `sess-claude-<hex>` are rejected
    here and replaced downstream.
    """
    candidate = (value or "").strip()
    if not candidate:
        return ""
    try:
        parsed = uuid.UUID(candidate)
    except (TypeError, ValueError):
        return ""
    return str(parsed)


def resolve_source_session_id(params: SessionOpenParams) -> str:
    """Return the session id `resume` must point at (resume or native fork)."""
    return (
        (params.resume_session_id or "").strip()
        or canonical_session_id(params.fork_from_session_id)
        or ""
    )


def validate_fork_transcript(
    config_dir: str, fork_from_session_id: str, working_directory: str
) -> str:
    """Prove the fork source exists, holds a real transcript, and matches cwd.

    The sidecar forks from a *different process* than the one that created the
    source session, so nothing can be assumed about `params`. A missing, empty or
    undecodable transcript, or one recorded for another working directory, is a
    SESSION_NOT_FOUND the host degrades into a full replay.
    """
    source_id = canonical_session_id(fork_from_session_id) or (fork_from_session_id or "").strip()
    root = Path(config_dir or "") / "projects"
    transcript: Path | None = None
    if root.is_dir():
        for candidate in sorted(root.glob(f"**/{source_id}.jsonl")):
            try:
                if candidate.is_file() and candidate.stat().st_size > 0:
                    transcript = candidate
                    break
            except OSError:
                continue
    if transcript is None:
        raise SessionNotFoundError(
            f"no claude session transcript for fork source {source_id} under {root}"
        )

    recorded_cwd = _transcript_cwd(transcript)
    if recorded_cwd:
        want = os.path.normcase(os.path.realpath(working_directory)) if working_directory else ""
        got = os.path.normcase(os.path.realpath(recorded_cwd))
        if not want or got != want:
            raise SessionNotFoundError(
                f"claude session {source_id} was recorded in {recorded_cwd!r}, not {working_directory!r}"
            )
    return str(transcript)


def _transcript_cwd(transcript: Path) -> str:
    """Return the first `cwd` recorded in the transcript, or "" when absent."""
    parsed_any = False
    try:
        with transcript.open("r", encoding="utf-8", errors="replace") as handle:
            for raw in handle:
                line = raw.strip()
                if not line:
                    continue
                try:
                    record = json.loads(line)
                except json.JSONDecodeError:
                    continue
                parsed_any = True
                if isinstance(record, dict) and "cwd" in record:
                    cwd = record.get("cwd")
                    return cwd.strip() if isinstance(cwd, str) else ""
    except OSError as exc:
        raise SessionNotFoundError(
            f"cannot read claude session transcript {transcript.name}: {exc}"
        ) from exc
    if not parsed_any:
        raise SessionNotFoundError(
            f"claude session transcript {transcript.name} holds no decodable records"
        )
    return ""


def _positive_int(value: Any) -> int:
    if isinstance(value, bool):
        return 0
    try:
        parsed = int(value)
    except (TypeError, ValueError):
        return 0
    return max(0, parsed)


def resolve_claude_compact_limits(
    params: SessionOpenParams,
) -> tuple[int, int, dict[str, str]]:
    """Resolve (reported_window, effective_auto_compact_limit, env_overrides) for Claude."""
    options = params.harness_options or {}
    window = _positive_int(params.context_window_tokens) or _positive_int(
        options.get("context_window")
    )
    compact_limit = _positive_int(params.auto_compact_token_limit) or _positive_int(
        options.get("auto_compact_token_limit")
    )
    env: dict[str, str] = {}
    if compact_limit > 0:
        effective_limit = compact_limit
        env[AUTO_COMPACT_WINDOW_ENV] = str(compact_limit)
    elif window > 0:
        effective_limit = int(window * CLAUDE_WINDOW_ONLY_COMPACT_RATIO)
        env[AUTO_COMPACT_WINDOW_ENV] = str(window)
    else:
        configured = _positive_int((params.harness_env or {}).get(AUTO_COMPACT_WINDOW_ENV))
        effective_limit = configured
        window = configured
        if configured > 0:
            env[AUTO_COMPACT_WINDOW_ENV] = str(configured)
    reported_window = window if window > 0 else effective_limit
    return reported_window, effective_limit, env


def _configured_context_window(params: SessionOpenParams) -> int:
    options = params.harness_options or {}
    return _positive_int(params.context_window_tokens) or _positive_int(
        options.get("context_window")
    )


def _configured_auto_compact_limit(params: SessionOpenParams) -> int:
    options = params.harness_options or {}
    return _positive_int(params.auto_compact_token_limit) or _positive_int(
        options.get("auto_compact_token_limit")
    )


def _context_usage_field(usage: Any, key: str) -> Any:
    if isinstance(usage, Mapping):
        return usage.get(key)
    return getattr(usage, key, None)


def classify_claude_tool(
    tool_name: str, tool_input: Any, scrubber: Scrubber | None = None
) -> tuple[int, str]:
    """Map Claude built-in tool names to host ToolCategory plus Bash command preview."""
    if tool_name in READ_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_READ, ""
    if tool_name in WRITE_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_WRITE, ""
    if tool_name in ("Bash", "PowerShell"):
        command = ""
        if isinstance(tool_input, dict):
            command = str(tool_input.get("command") or "")
        if scrubber is not None:
            command = scrubber.scrub(command)
        return harness_pb2.TOOL_CATEGORY_EXEC, command[:COMMAND_PREVIEW_MAX_CHARS]
    return harness_pb2.TOOL_CATEGORY_UNSPECIFIED, ""


def extract_single_step_context_tokens(usage: Any) -> int:
    """Return one API step's input + cache creation + cache read tokens."""
    if usage is None:
        return 0

    def field(name: str) -> int:
        value = usage.get(name, 0) if isinstance(usage, Mapping) else getattr(usage, name, 0)
        return int(value or 0)

    return (
        field("input_tokens")
        + field("cache_creation_input_tokens")
        + field("cache_read_input_tokens")
    )


def build_claude_runtime(
    params: SessionOpenParams,
    resolution: AuthResolution,
    proxy_base_url: str,
    scrubber: Scrubber | None = None,
    *,
    session_id: str = "",
    fork_session: bool = False,
) -> ClaudeRuntime:
    """Construct real ClaudeAgentOptions from the resolved credential plan."""
    sdk = _load_sdk()

    env = child_env_with_proxy(resolution, proxy_base_url) if resolution.proxy is not None else dict(resolution.child_env)
    env["CLAUDE_CONFIG_DIR"] = resolution.claude_config_dir
    reported_window, effective_limit, compact_env = resolve_claude_compact_limits(params)
    env.update(compact_env)

    namespace = HostToolNamespace(params.host_tool_namespace)
    host_tools = list(params.host_tools)
    host_tool_map = {namespace.qualify(spec.name): spec.name for spec in host_tools}

    mcp_servers: dict[str, Any] = {}
    allowed_tools: list[str] = []
    bridge: HostToolBridge | None = None
    external_servers = _external_mcp_servers(params)
    if host_tools:
        if namespace.namespace in external_servers:
            raise ValueError(
                f"external MCP server '{namespace.namespace}' collides with the in-process "
                "host tool server namespace; choose a distinct host_tool_namespace or rename "
                "the external MCP server"
            )
        server, bridge = _build_host_mcp_server(sdk, host_tools, namespace)
        mcp_servers[namespace.namespace] = server
        allowed_tools.extend(host_tool_map.keys())
    mcp_servers.update(external_servers)

    selected = select_tools(params)
    resume_id = resolve_source_session_id(params)
    # Claude Code rejects `--session-id` combined with `--resume` unless the
    # turn is forking: "--session-id with --continue or --resume also needs
    # --fork-session." An ordinary resume must let the CLI keep the source id,
    # so `session_id` is pinned only for fresh sessions and native forks.
    pinned_session_id = session_id if (not resume_id or fork_session) else ""
    scrubber = scrubber or default_scrubber
    for secret in resolution.secrets:
        scrubber.register(secret)
    if resolution.proxy is not None:
        scrubber.register(resolution.proxy.secret)
        for value in resolution.proxy.extra_headers.values():
            scrubber.register(value)
    diagnostics = RuntimeDiagnostics(scrubber)
    options = sdk.ClaudeAgentOptions(
        cwd=params.working_directory or None,
        model=resolve_wire_model(params) or None,
        system_prompt=params.system_prompt or None,
        env=env,
        stderr=diagnostics.handle_stderr,
        # Container-root safe: default mode + can_use_tool instead of bypass.
        permission_mode=PERMISSION_MODE_DEFAULT,
        setting_sources=[],
        strict_mcp_config=True,
        include_partial_messages=True,
        mcp_servers=mcp_servers,
        allowed_tools=allowed_tools,
        disallowed_tools=select_disallowed_tools(params),
        max_turns=int(params.harness_options.get("max_turns") or 0) or None,
        # session_id/resume/fork_session are first-class SDK fields; driving them
        # through extra_args would bypass the SDK's own validation and produce a
        # session the CLI cannot persist under the id the host recorded.
        session_id=pinned_session_id or None,
        resume=resume_id or None,
        fork_session=fork_session,
    )
    if selected is not None:
        options.tools = selected
    return ClaudeRuntime(
        options=options,
        env=env,
        host_tool_names=host_tool_map,
        bridge=bridge,
        reported_window_tokens=reported_window,
        effective_auto_compact_limit=effective_limit,
        diagnostics=diagnostics,
        stderr_tail=diagnostics.stderr_tail,
    )


def _build_host_mcp_server(
    sdk: Any, host_tools: list[harness_pb2.HostToolSpec], namespace: HostToolNamespace
) -> tuple[Any, HostToolBridge]:
    """Expose host tools as an in-process SDK MCP server under the dynamic namespace.

    The raw McpSdkServerConfig must reach `options.mcp_servers` unwrapped: the CLI
    transport JSON-serializes every entry, so any wrapper object is rejected.
    """
    bridge = HostToolBridge()
    sdk_tools = []
    for spec in host_tools:
        schema = _schema_from_spec(spec)
        sdk_tools.append(
            sdk.tool(spec.name, spec.description or f"host tool {spec.name}", schema)(
                bridge.make_handler(spec.name)
            )
        )
    server = sdk.create_sdk_mcp_server(
        name=namespace.namespace, version="1.0.0", tools=sdk_tools
    )
    return server, bridge


def _schema_from_spec(spec: harness_pb2.HostToolSpec) -> dict[str, Any]:
    """Return the host JSON Schema verbatim for the SDK MCP tool.

    The SDK accepts a raw JSON Schema dict, which is the only form that keeps
    `required`, `enum`, item schemas and `additionalProperties`. Flattening the
    properties into `{name: python_type}` would silently mark every host tool
    parameter as required, so a valid sofa_checkpoint call carrying only
    `completed` and `next_steps` would be rejected client-side.
    """
    raw = getattr(spec, "parameters_json_schema", b"")
    if raw:
        try:
            decoded = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError):
            decoded = None
        if isinstance(decoded, dict) and decoded.get("type") == "object":
            schema = dict(decoded)
            if not isinstance(schema.get("properties"), dict):
                schema["properties"] = {}
            return schema
    return {"type": "object", "properties": {}}


def _external_mcp_servers(params: SessionOpenParams) -> dict[str, Any]:
    servers: dict[str, Any] = {}
    for config in params.mcp_servers:
        name = (config.name or "").strip()
        if not name:
            continue
        transport = config.WhichOneof("transport")
        if transport == "http":
            servers[name] = {"type": "http", "url": config.http.url, "headers": dict(config.http.headers)}
        elif transport == "stdio":
            servers[name] = {
                "type": "stdio",
                "command": config.stdio.command,
                "args": list(config.stdio.args),
                "env": dict(config.stdio.env),
            }
    return servers


class HostToolBridge:
    """Routes SDK MCP tool calls onto the active turn's host-tool callbacks."""

    def __init__(self) -> None:
        self.callbacks: TurnCallbacks | None = None
        self._invoke_lock: asyncio.Lock | None = None

    def bind(self, callbacks: TurnCallbacks | None) -> None:
        self.callbacks = callbacks

    def _lock(self) -> asyncio.Lock:
        if self._invoke_lock is None:
            self._invoke_lock = asyncio.Lock()
        return self._invoke_lock

    def make_handler(self, tool_name: str) -> Callable[[dict[str, Any]], Awaitable[dict[str, Any]]]:
        async def handler(args: dict[str, Any]) -> dict[str, Any]:
            callbacks = self.callbacks
            if callbacks is None:
                return {"content": [{"type": "text", "text": "no active turn"}], "is_error": True}
            payload = dict(args or {})
            # The SDK's anonymous RPC correlation (empty tool_call_id) is FIFO,
            # so only one host invocation may be outstanding per turn.
            async with self._lock():
                response = await callbacks.invoke_host_tool(
                    "",
                    tool_name,
                    sanitize_utf8(json.dumps(payload, ensure_ascii=False)).encode("utf-8"),
                )
            text = response.text_result_for_llm or ""
            if response.handler_error:
                return {"content": [{"type": "text", "text": response.handler_error}], "is_error": True}
            return {"content": [{"type": "text", "text": text}], "is_error": False}

        return handler


ClientFactory = Callable[[Any], Any]


def _credentialless_auto_open(params: SessionOpenParams) -> bool:
    """Allow audit/idle OpenSession without credentials, failing on first turn."""
    if params.provider is not None and bool((params.provider.type or "").strip()):
        return False
    if any(params.harness_env.get(key, "").strip() for key in PROVIDER_CREDENTIAL_ENV_KEYS):
        return False
    return parse_auth_mode(params.harness_options) in {"", "auto"}


class _DeferredAuthSession:
    """Session that opens without credentials and reports auth errors on use."""

    def __init__(self, error: Exception) -> None:
        self._error = error

    async def run_turn(
        self, turn_id: str, prompt: str, callbacks: TurnCallbacks
    ) -> TurnOutcome:
        raise self._error

    async def resume(self) -> None:
        raise self._error

    async def read_mcp_resource(
        self, server_name: str, uri: str
    ) -> list[harness_pb2.MCPResourceContent]:
        raise self._error

    async def close(self) -> None:
        return None


class ClaudeAgentBackend:
    """AgentBackend implementation backed by the official Claude Agent SDK."""

    def __init__(
        self,
        is_container_fn: Callable[[str], bool] = default_is_container,
        client_factory: ClientFactory | None = None,
        proxy_factory: Callable[[Any], AuthProxy] = AuthProxy,
        scrubber: Scrubber | None = None,
    ) -> None:
        self._is_container_fn = is_container_fn
        self._client_factory = client_factory
        self._proxy_factory = proxy_factory
        self._scrubber = scrubber or default_scrubber

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]:
        fork_from = (params.fork_from_session_id or "").strip()
        resume_from = (params.resume_session_id or "").strip()
        host_session_id = canonical_session_id(params.session_id)
        fork_source = canonical_session_id(fork_from) or fork_from
        resume_source = canonical_session_id(resume_from) or resume_from
        if fork_from:
            # A fork must never hand back the source id, so a host-supplied id
            # that collides with the source (or is not a UUID at all) is replaced.
            session_id = (
                host_session_id
                if host_session_id and host_session_id != fork_source
                else str(uuid.uuid4())
            )
        elif resume_from:
            # An ordinary resume keeps the CLI-owned source id; never allocate a
            # fresh one or the host would address a session that does not exist.
            session_id = resume_source or host_session_id
        else:
            session_id = host_session_id or str(uuid.uuid4())

        try:
            resolution = resolve_auth(params, is_container_fn=self._is_container_fn)
        except AuthenticationError as exc:
            if _credentialless_auto_open(params) and not fork_from and not resume_from:
                return session_id, bool(params.resume_session_id), _DeferredAuthSession(exc)
            raise
        for secret in resolution.secrets:
            self._scrubber.register(secret)

        proxy: AuthProxy | None = None
        base_url = ""
        try:
            if resolution.proxy is not None:
                proxy = self._proxy_factory(resolution.proxy)
                base_url = await proxy.start()
            if fork_from:
                validate_fork_transcript(
                    resolution.claude_config_dir, fork_source, params.working_directory
                )
            runtime = build_claude_runtime(
                params,
                resolution,
                base_url,
                scrubber=self._scrubber,
                session_id=session_id,
                fork_session=bool(fork_from),
            )
        except BaseException:
            if proxy is not None:
                await proxy.aclose()
            raise

        session = ClaudeAgentSession(
            session_id=session_id,
            params=params,
            runtime=runtime,
            proxy=proxy,
            client_factory=self._client_factory,
            scrubber=self._scrubber,
        )
        if fork_from:
            # A fork only succeeds once the SDK accepted resume+fork_session, so
            # the handshake is part of open_session: a failure here must be
            # reported as SESSION_NOT_FOUND so the host can replay in full.
            try:
                await session._ensure_client()
            except asyncio.CancelledError:
                await session.close()
                raise
            except BaseException as exc:
                await session.close()
                raise SessionNotFoundError(
                    f"cannot fork claude session {fork_source}: {exc}"
                ) from exc
        return session_id, bool(params.resume_session_id), session


class ClaudeAgentSession:
    """One Claude SDK client connection driving sofa turns."""

    def __init__(
        self,
        session_id: str,
        params: SessionOpenParams,
        runtime: ClaudeRuntime,
        proxy: AuthProxy | None = None,
        client_factory: ClientFactory | None = None,
        scrubber: Scrubber | None = None,
    ) -> None:
        self.session_id = session_id
        self._params = params
        self.runtime = runtime
        self._proxy = proxy
        self._client_factory = client_factory
        self._scrubber = scrubber or default_scrubber
        self._client: Any | None = None
        self._callbacks: TurnCallbacks | None = None
        self._namespace = HostToolNamespace(params.host_tool_namespace)
        self._turn_lock = asyncio.Lock()
        self._closed = False
        self._bridge = runtime.bridge
        self._compaction_emitted = False
        self._context_usage_probed = False
        self._context_usage: Any = None
        self._pending_resume_id: str | None = None
        self._has_started_session = False
        self._observation_queue: asyncio.Queue[Any] | None = None
        self._warning_tasks: set[asyncio.Task[Any]] = set()
        diagnostics = getattr(runtime, "diagnostics", None)
        if diagnostics is None:
            existing_tail = getattr(runtime, "stderr_tail", None)
            diagnostics = RuntimeDiagnostics(
                self._scrubber,
                tail=existing_tail if isinstance(existing_tail, deque) else None,
            )
            with contextlib.suppress(Exception):
                runtime.diagnostics = diagnostics
        diagnostics.scrubber = self._scrubber
        with contextlib.suppress(Exception):
            runtime.stderr_tail = diagnostics.stderr_tail
        diagnostics.bind_warning_sink(self._on_runtime_warning)
        if proxy is not None:
            setter = getattr(proxy, "set_on_upstream_error", None)
            if callable(setter):
                with contextlib.suppress(Exception):
                    setter(self._on_upstream_error)
            elif hasattr(proxy, "on_upstream_error"):
                with contextlib.suppress(Exception):
                    proxy.on_upstream_error = self._on_upstream_error

    # ---- session warnings -------------------------------------------------
    async def _emit_warning(
        self, message: str, callbacks: TurnCallbacks | None = None
    ) -> None:
        callbacks = callbacks or self._callbacks
        if callbacks is None:
            return
        text = _bound_warning(self._scrubber, message)
        if not text:
            return
        try:
            await callbacks.emit_event(
                _event(harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING, text=text)
            )
        except Exception:  # noqa: BLE001 - warnings must never crash a turn
            return

    async def _on_upstream_error(self, message: str) -> None:
        await self._emit_warning(f"claude proxy warning: {message}")

    def _on_runtime_warning(self, message: str) -> bool:
        if self._callbacks is None:
            return False
        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            return False
        try:
            task = loop.create_task(self._emit_warning(message))
        except Exception:  # noqa: BLE001 - stderr hooks must never crash the SDK loop
            return False
        self._warning_tasks.add(task)
        task.add_done_callback(self._warning_tasks.discard)
        return True

    async def _drain_warning_tasks(self) -> None:
        while True:
            pending = [task for task in self._warning_tasks if not task.done()]
            if not pending:
                break
            await asyncio.gather(*pending, return_exceptions=True)
        for task in list(self._warning_tasks):
            if task.done():
                self._warning_tasks.discard(task)

    async def drain_warnings(self) -> None:
        await self._drain_warning_tasks()

    # ---- hooks -----------------------------------------------------------
    def _display_name(self, tool_name: str) -> str:
        return self._namespace.strip(tool_name or "")

    def _hook_arguments_json(self, tool_name: str, tool_input: Any) -> bytes:
        summary = tool_argument_summary(
            self._display_name(tool_name), tool_input, self._scrubber
        )
        return self._arguments_json(tool_input, summary)

    async def _on_pre_tool_use(self, input_data: dict[str, Any], tool_use_id: str | None, _context: Any) -> dict[str, Any]:
        tool_name = str(input_data.get("tool_name") or "")
        if self._should_skip_hook(tool_name):
            return {}
        callbacks = self._callbacks
        if callbacks is None:
            return {}
        tool_input = input_data.get("tool_input") or {}
        display = self._display_name(tool_name)
        tool_category, command_preview = classify_claude_tool(
            display, tool_input, self._scrubber
        )
        decision = await callbacks.pre_tool_use(
            str(tool_use_id or ""),
            display,
            self._hook_arguments_json(tool_name, tool_input),
            tool_category=tool_category,
            command_preview=command_preview,
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
            subagent_id=str(input_data.get("agent_id") or ""),
        )
        specific: dict[str, Any] = {
            "hookEventName": "PreToolUse",
            "permissionDecision": "allow" if decision.allow else "deny",
        }
        if decision.deny_reason:
            specific["permissionDecisionReason"] = self._scrubber.scrub(decision.deny_reason)
        if decision.additional_context:
            specific["additionalContext"] = self._scrubber.scrub(decision.additional_context)
        if decision.modified_arguments_json:
            try:
                specific["updatedInput"] = json.loads(decision.modified_arguments_json.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError):
                pass
        return {"hookSpecificOutput": specific}

    async def _on_post_tool_use(self, input_data: dict[str, Any], tool_use_id: str | None, _context: Any) -> dict[str, Any]:
        tool_name = str(input_data.get("tool_name") or "")
        if self._should_skip_hook(tool_name):
            return {}
        callbacks = self._callbacks
        if callbacks is None:
            return {}
        tool_input = input_data.get("tool_input") or {}
        display = self._display_name(tool_name)
        additional_context = await callbacks.post_tool_use(
            str(tool_use_id or ""),
            display,
            True,
            "",
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
            subagent_id=str(input_data.get("agent_id") or ""),
            arguments_json=self._hook_arguments_json(tool_name, tool_input),
        )
        if display == "Bash":
            output = bash_shell_output(input_data.get("tool_response"), self._scrubber)
            if output:
                await callbacks.emit_event(
                    _tool_event(
                        harness_pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT,
                        tool_call_id=str(tool_use_id or ""),
                        tool_name=display,
                        # Scrub first, then bound: redaction may lengthen the payload.
                        text=_truncate(self._scrubber.scrub(output), TOOL_SHELL_OUTPUT_MAX_CHARS),
                    )
                )
        return _post_tool_context_hook(self._scrubber.scrub(str(additional_context or "")))

    async def _on_post_tool_use_failure(self, input_data: dict[str, Any], tool_use_id: str | None, _context: Any) -> dict[str, Any]:
        tool_name = str(input_data.get("tool_name") or "")
        if self._should_skip_hook(tool_name):
            return {}
        callbacks = self._callbacks
        if callbacks is None:
            return {}
        tool_input = input_data.get("tool_input") or {}
        error = str(input_data.get("error") or input_data.get("tool_response") or "tool failed")
        additional_context = await callbacks.post_tool_use(
            str(tool_use_id or ""),
            self._display_name(tool_name),
            False,
            self._scrubber.scrub(error),
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
            subagent_id=str(input_data.get("agent_id") or ""),
            arguments_json=self._hook_arguments_json(tool_name, tool_input),
        )
        return _post_tool_context_hook(
            self._scrubber.scrub(str(additional_context or "")),
            hook_event_name="PostToolUseFailure",
        )

    async def _on_post_compact(
        self, _input_data: dict[str, Any], _tool_use_id: str | None, _context: Any
    ) -> dict[str, Any]:
        await self._emit_compaction_completed()
        return {}

    async def _emit_compaction_completed(self) -> None:
        if self._compaction_emitted:
            return
        callbacks = self._callbacks
        if callbacks is None:
            return
        self._compaction_emitted = True
        await callbacks.emit_event(
            _event(
                harness_pb2.SESSION_EVENT_KIND_COMPACTION_COMPLETED,
                text="claude context compaction completed",
            )
        )

    # ---- tool observability ------------------------------------------------
    def _scrub_json_value(self, value: Any) -> Any:
        if isinstance(value, str):
            return self._scrubber.scrub(value)
        if isinstance(value, Mapping):
            redacted: dict[Any, Any] = {}
            for key, entry in value.items():
                if isinstance(key, str):
                    clean_key = self._scrubber.scrub(key)
                    redacted[clean_key] = (
                        REDACTED if _credential_argument_key(key) else self._scrub_json_value(entry)
                    )
                else:
                    redacted[key] = self._scrub_json_value(entry)
            return redacted
        if isinstance(value, (list, tuple)):
            return [self._scrub_json_value(entry) for entry in value]
        return value

    def _arguments_json(self, arguments: Any, summary: str) -> bytes:
        payload = arguments if arguments is not None else {}
        safe_summary = self._scrubber.scrub(str(summary or ""))
        try:
            encoded = json.dumps(
                self._scrub_json_value(payload), ensure_ascii=False, separators=(",", ":")
            ).encode("utf-8")
        except (TypeError, ValueError, UnicodeEncodeError):
            encoded = json.dumps(
                {"summary": safe_summary}, ensure_ascii=False, separators=(",", ":")
            ).encode("utf-8")
        if len(encoded) > TOOL_ARGUMENTS_JSON_MAX_BYTES:
            return json.dumps(
                {"summary": safe_summary, "truncated": True},
                ensure_ascii=False,
                separators=(",", ":"),
            ).encode("utf-8")
        return encoded

    async def _emit_tool_start(self, tool_use_id: str, tool_name: str, arguments: Any) -> None:
        callbacks = self._callbacks
        if callbacks is None:
            return
        call_id = str(tool_use_id or "")
        name = self._display_name(tool_name)
        summary = tool_argument_summary(name, arguments, self._scrubber)
        await callbacks.emit_event(
            _tool_event(
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                tool_call_id=call_id,
                tool_name=name,
                text=summary,
                arguments_json=self._arguments_json(arguments, summary),
            )
        )

    async def _emit_tool_complete(
        self,
        tool_use_id: str,
        tool_name: str,
        result: Any,
        *,
        succeeded: bool,
        error_message: str = "",
    ) -> None:
        callbacks = self._callbacks
        if callbacks is None:
            return
        call_id = str(tool_use_id or "")
        name = self._display_name(tool_name)
        summary = tool_result_summary(name, result, self._scrubber) if succeeded else ""
        await callbacks.emit_event(
            _tool_event(
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
                tool_call_id=call_id,
                tool_name=name,
                text=summary,
                error_message=self._scrubber.scrub(str(error_message or "")),
            )
        )
        if name != "Bash" or not succeeded:
            return
        output = bash_shell_output(result, self._scrubber)
        if not output:
            return
        await callbacks.emit_event(
            _tool_event(
                harness_pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT,
                tool_call_id=call_id,
                tool_name=name,
                # Scrub first, then bound: redaction may lengthen the payload.
                text=_truncate(self._scrubber.scrub(output), TOOL_SHELL_OUTPUT_MAX_CHARS),
            )
        )

    async def _allow_after_pre_hook(self, tool_name: str, input_data: dict[str, Any], context: Any) -> Any:
        """can_use_tool gate forwarded on the PERMISSION observation channel."""
        sdk = _load_sdk()
        if self._should_skip_hook(tool_name):
            return sdk.PermissionResultAllow(updated_input=input_data)
        callbacks = self._callbacks
        if callbacks is None:
            return sdk.PermissionResultAllow(updated_input=input_data)
        display = self._display_name(tool_name)
        tool_category, command_preview = classify_claude_tool(
            display, input_data, self._scrubber
        )
        tool_call_id = str(getattr(context, "tool_use_id", "") or "")
        subagent_id = str(getattr(context, "agent_id", "") or "")
        decision = await callbacks.pre_tool_use(
            tool_call_id,
            display,
            self._hook_arguments_json(tool_name, input_data),
            tool_category=tool_category,
            command_preview=command_preview,
            channel=harness_pb2.OBSERVATION_CHANNEL_PERMISSION,
            subagent_id=subagent_id,
        )
        if not decision.allow:
            return sdk.PermissionResultDeny(
                message=self._scrubber.scrub(decision.deny_reason or "denied"),
                interrupt=False,
            )
        updated: dict[str, Any] = input_data
        if decision.modified_arguments_json:
            try:
                decoded = json.loads(decision.modified_arguments_json.decode("utf-8"))
                if isinstance(decoded, dict):
                    updated = decoded
            except (UnicodeDecodeError, json.JSONDecodeError):
                pass
        return sdk.PermissionResultAllow(updated_input=updated)

    def _should_skip_hook(self, tool_name: str) -> bool:
        # Anti-double-interception: host tools are already routed to the host.
        if self._namespace.is_host_tool(tool_name):
            return True
        return tool_name in self.runtime.host_tool_names

    # ---- client lifecycle ------------------------------------------------
    def _client_options(self) -> Any:
        options = self.runtime.options
        if self._pending_resume_id:
            options = copy.copy(options)
            options.resume = self._pending_resume_id
            options.session_id = None
            options.fork_session = False
        sdk = _load_sdk()
        if self._client_factory is not None:
            return self._client_factory(options)
        hooks = {
            "PreToolUse": [sdk.HookMatcher(matcher=None, hooks=[self._on_pre_tool_use])],
            "PostToolUse": [sdk.HookMatcher(matcher=None, hooks=[self._on_post_tool_use])],
            "PostToolUseFailure": [sdk.HookMatcher(matcher=None, hooks=[self._on_post_tool_use_failure])],
            "PostCompact": [sdk.HookMatcher(matcher=None, hooks=[self._on_post_compact])],
        }
        options.hooks = hooks
        options.can_use_tool = self._allow_after_pre_hook
        return sdk.ClaudeSDKClient(options=options)

    async def _ensure_client(self) -> Any:
        if self._client is not None:
            return self._client
        client = self._client_options()
        self._client = client
        try:
            connect = getattr(client, "connect", None)
            if connect is not None:
                await connect()
            elif hasattr(client, "__aenter__"):
                await client.__aenter__()
        except BaseException:
            self._client = None
            raise
        self._pending_resume_id = None
        return client

    async def drain_observations(self) -> None:
        """Wait until every observation already read from the SDK is forwarded."""
        queue = self._observation_queue
        if queue is not None:
            await queue.join()

    async def _probe_context_usage_once(self, client: Any) -> None:
        if self._context_usage_probed:
            return
        self._context_usage_probed = True
        get_context_usage = getattr(client, "get_context_usage", None)
        if not callable(get_context_usage):
            return
        try:
            usage = await asyncio.wait_for(
                get_context_usage(), timeout=CONTEXT_USAGE_PROBE_TIMEOUT_SECONDS
            )
        except Exception:  # noqa: BLE001 - optional context probe must not fail turn
            return
        if usage is None:
            return
        self._context_usage = usage
        self._apply_discovered_context_usage(usage)

    def _apply_discovered_context_usage(self, usage: Any) -> None:
        raw_window = _positive_int(_context_usage_field(usage, "rawMaxTokens"))
        max_tokens = _positive_int(_context_usage_field(usage, "maxTokens"))
        discovered_window = raw_window or max_tokens
        discovered_threshold = _positive_int(
            _context_usage_field(usage, "autoCompactThreshold")
        )
        if discovered_window <= 0 and discovered_threshold <= 0:
            return
        configured_window = _configured_context_window(self._params)
        configured_compact = _configured_auto_compact_limit(self._params)
        if configured_window <= 0:
            if discovered_window > 0:
                self.runtime.reported_window_tokens = discovered_window
            elif self.runtime.reported_window_tokens <= 0 and discovered_threshold > 0:
                self.runtime.reported_window_tokens = discovered_threshold
            if configured_compact <= 0:
                if discovered_threshold > 0:
                    self.runtime.effective_auto_compact_limit = discovered_threshold
                elif (
                    discovered_window > 0
                    and self.runtime.effective_auto_compact_limit <= 0
                ):
                    self.runtime.effective_auto_compact_limit = int(
                        discovered_window * CLAUDE_WINDOW_ONLY_COMPACT_RATIO
                    )
        if configured_compact > 0 and discovered_threshold > 0:
            self.runtime.effective_auto_compact_limit = min(
                configured_compact, discovered_threshold
            )

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome:
        if self._closed:
            raise RuntimeError("session is closed")
        async with self._turn_lock:
            self._callbacks = callbacks
            self._compaction_emitted = False
            if self._bridge is not None:
                self._bridge.bind(callbacks)
            try:
                client = await self._ensure_client()
                await self._probe_context_usage_once(client)
                await client.query(prompt)
                self._has_started_session = True
                return await self._consume(client, callbacks)
            except asyncio.CancelledError:
                await self.reset_after_abort()
                raise
            finally:
                with contextlib.suppress(BaseException):
                    await self._drain_warning_tasks()
                self._callbacks = None
                self._compaction_emitted = False
                if self._bridge is not None:
                    self._bridge.bind(None)

    async def _consume(self, client: Any, callbacks: TurnCallbacks) -> TurnOutcome:
        sdk = _load_sdk()
        text_parts: list[str] = []
        message_id = ""
        usage: Any | None = None
        # Host tool call IDs come from the SDK's own AssistantMessage ToolUseBlocks;
        # Claude's ToolResultBlock carries no tool name, so origin is classified
        # once per response stream instead of heuristically per result block.
        host_tool_call_ids: set[str] = set()
        observation_queue: asyncio.Queue[Callable[[], Awaitable[None]] | None] = asyncio.Queue()
        observation_error: list[BaseException] = []

        async def _observation_worker() -> None:
            while True:
                work = await observation_queue.get()
                try:
                    if work is None:
                        return
                    await work()
                except asyncio.CancelledError:
                    raise
                except BaseException as exc:  # noqa: BLE001 - re-raised after drain
                    if not observation_error:
                        observation_error.append(exc)
                finally:
                    observation_queue.task_done()

        async def _process(message: Any) -> None:
            nonlocal message_id, usage, text_parts
            name = type(message).__name__
            if isinstance(message, sdk.StreamEvent):
                await self._emit_stream_event(message, callbacks)
            elif isinstance(message, sdk.AssistantMessage):
                message_id = message_id or f"msg-{uuid.uuid4().hex[:12]}"
                parent_tool_use_id = getattr(message, "parent_tool_use_id", None)
                is_subagent = parent_tool_use_id is not None
                assistant_error = getattr(message, "error", None)
                if assistant_error:
                    await self._emit_warning(
                        f"claude assistant error: {assistant_error}", callbacks
                    )
                if not is_subagent:
                    await callbacks.emit_event(
                        _event(
                            harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED,
                            message_id=message_id,
                        )
                    )
                for block in message.content:
                    if isinstance(block, sdk.TextBlock):
                        text_parts.append(block.text)
                    elif isinstance(block, sdk.ThinkingBlock):
                        await callbacks.emit_event(
                            _event(
                                harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING,
                                message_id=message_id,
                                text=self._scrubber.scrub(getattr(block, "thinking", "") or ""),
                            )
                        )
                    elif _is_sdk_instance(block, sdk, "ToolUseBlock"):
                        block_id = str(getattr(block, "id", "") or "")
                        block_name = str(getattr(block, "name", "") or "")
                        block_input = getattr(block, "input", {}) or {}
                        display = self._display_name(block_name)
                        if self._should_skip_hook(block_name):
                            if block_id:
                                host_tool_call_ids.add(block_id)
                        else:
                            tool_category, command_preview = classify_claude_tool(
                                display, block_input, self._scrubber
                            )
                            await callbacks.pre_tool_use(
                                block_id,
                                display,
                                self._hook_arguments_json(block_name, block_input),
                                tool_category=tool_category,
                                command_preview=command_preview,
                                channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
                                subagent_id=str(parent_tool_use_id or ""),
                            )
                        await self._emit_tool_start(block_id, block_name, block_input)
                if getattr(message, "usage", None):
                    usage = message.usage
                if not is_subagent:
                    await self._maybe_emit_context_pressure(message, message_id, callbacks)
            elif _is_sdk_instance(message, sdk, "UserMessage"):
                await self._consume_user_message(message, callbacks, host_tool_call_ids)
            elif isinstance(message, sdk.ResultMessage):
                if getattr(message, "usage", None):
                    usage = message.usage
                if getattr(message, "result", None):
                    text_parts = [message.result]
            elif _is_sdk_instance(message, sdk, "SystemMessage") or name == "SystemMessage":
                if getattr(message, "subtype", "") == "compact_boundary":
                    await self._emit_compaction_completed()
                else:
                    warning = system_message_warning_text(message)
                    if warning:
                        await self._emit_warning(warning, callbacks)

        worker_task = asyncio.get_running_loop().create_task(_observation_worker())
        self._observation_queue = observation_queue
        cancelled = False
        try:
            async for message in client.receive_response():
                observation_queue.put_nowait(lambda item=message: _process(item))
            await self.drain_observations()
            if observation_error:
                raise observation_error[0]
            if usage is not None:
                observation_queue.put_nowait(
                    lambda: callbacks.emit_event(_usage_event(self._scrubber, usage))
                )
                await self.drain_observations()
                if observation_error:
                    raise observation_error[0]
            final = self._scrubber.scrub("".join(text_parts))
            return TurnOutcome(assistant_message_id=message_id, final_content=final)
        except asyncio.CancelledError:
            cancelled = True
            raise
        finally:
            self._observation_queue = None
            if cancelled:
                worker_task.cancel()
                with contextlib.suppress(BaseException):
                    await worker_task
            else:
                observation_queue.put_nowait(None)
                with contextlib.suppress(BaseException):
                    await observation_queue.join()
                worker_task.cancel()
                with contextlib.suppress(BaseException):
                    await worker_task
            with contextlib.suppress(BaseException):
                await self._drain_warning_tasks()

    async def _maybe_emit_context_pressure(
        self, message: Any, message_id: str, callbacks: TurnCallbacks
    ) -> None:
        current = extract_single_step_context_tokens(getattr(message, "usage", None))
        if current <= 0:
            return
        effective = self.runtime.effective_auto_compact_limit
        known = effective > 0
        pressure = harness_pb2.ContextPressure(
            known=known,
            current_context_tokens=current,
            reported_window_tokens=self.runtime.reported_window_tokens,
            effective_auto_compact_limit=effective,
            fill_ratio=(current / effective) if known else 0.0,
        )
        await callbacks.emit_event(
            _event(
                harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE,
                message_id=message_id,
                text="claude context pressure",
                context_pressure=pressure,
            )
        )

    async def _consume_user_message(
        self,
        message: Any,
        callbacks: TurnCallbacks,
        host_tool_call_ids: set[str] | None = None,
    ) -> None:
        sdk = _load_sdk()
        tool_result_cls = getattr(sdk, "ToolResultBlock", None)
        content = getattr(message, "content", None)
        if tool_result_cls is None or not isinstance(content, (list, tuple)):
            return
        parent = getattr(message, "parent_tool_use_id", None)
        host_ids = host_tool_call_ids if host_tool_call_ids is not None else set()
        for block in content:
            if not isinstance(block, tool_result_cls):
                continue
            tool_use_id = str(getattr(block, "tool_use_id", "") or "")
            tool_name = str(getattr(block, "tool_name", "") or "")
            value = getattr(block, "content", None)
            is_error = bool(getattr(block, "is_error", False))
            error_text = tool_result_content_text(value, self._scrubber) or "tool failed"
            if tool_use_id not in host_ids:
                # v2 forbids PreToolUse/PostToolUse for registered host tools.
                await callbacks.post_tool_use(
                    tool_use_id,
                    self._display_name(tool_name),
                    not is_error,
                    self._scrubber.scrub(error_text) if is_error else "",
                    channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
                    subagent_id=str(parent or ""),
                )
            if is_error:
                await self._emit_tool_complete(
                    tool_use_id,
                    tool_name,
                    None,
                    succeeded=False,
                    error_message=error_text,
                )
            else:
                await self._emit_tool_complete(
                    tool_use_id,
                    tool_name,
                    value,
                    succeeded=True,
                )

    async def _emit_stream_event(self, message: Any, callbacks: TurnCallbacks) -> None:
        event = getattr(message, "event", None) or {}
        if not isinstance(event, dict):
            return
        error_text = stream_event_error_text(event)
        if error_text:
            await self._emit_warning(error_text, callbacks)
            return
        if event.get("type") != "content_block_delta":
            return
        delta = event.get("delta") or {}
        if not isinstance(delta, dict):
            return
        kind = delta.get("type")
        if kind == "text_delta":
            text = self._scrubber.scrub(str(delta.get("text") or ""))
            if text:
                await callbacks.emit_event(
                    _event(harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA, text=text)
                )
        elif kind == "thinking_delta":
            text = self._scrubber.scrub(str(delta.get("thinking") or ""))
            if text:
                await callbacks.emit_event(
                    _event(harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA, text=text)
                )

    async def interrupt(self) -> None:
        client = self._client
        if client is not None and hasattr(client, "interrupt"):
            with contextlib.suppress(Exception):
                await client.interrupt()

    async def reset_after_abort(self) -> None:
        """Discard the interrupted SDK client so the next turn starts fresh."""
        client = self._client
        self._client = None
        if client is not None:
            await _disconnect_client(client)
        if self._has_started_session:
            # Reestablish on the same persisted transcript so history survives
            # the abort while the stale terminal message cannot satisfy a turn.
            self._pending_resume_id = self.session_id

    async def resume(self) -> None:
        # The SDK resumes through options.resume; a live client keeps its thread.
        return None

    async def read_mcp_resource(self, server_name: str, uri: str) -> list[harness_pb2.MCPResourceContent]:
        raise UnsupportedCapabilityError("claude harness does not expose MCP resources for reading")

    async def close(self) -> None:
        self._closed = True
        client = self._client
        self._client = None
        if client is not None:
            await _disconnect_client(client)
        if self._proxy is not None:
            await self._proxy.aclose()
            self._proxy = None


async def _disconnect_client(client: Any) -> None:
    for method_name in ("disconnect", "close", "__aexit__"):
        method = getattr(client, method_name, None)
        if method is None:
            continue
        closed = False
        with contextlib.suppress(Exception):
            result = method(None, None, None) if method_name == "__aexit__" else method()
            if asyncio.iscoroutine(result):
                await result
            closed = True
        if closed:
            break


def _event(
    kind: int,
    *,
    message_id: str = "",
    text: str = "",
    context_pressure: harness_pb2.ContextPressure | None = None,
) -> harness_pb2.SessionEvent:
    event = harness_pb2.SessionEvent(
        event_id=f"evt-{uuid.uuid4().hex[:16]}",
        kind=kind,
        message_id=sanitize_utf8(message_id),
        text=sanitize_utf8(text),
    )
    if context_pressure is not None:
        event.context_pressure.CopyFrom(context_pressure)
    return sanitize_proto_strings(event)


def _post_tool_context_hook(
    additional_context: str, *, hook_event_name: str = "PostToolUse"
) -> dict[str, Any]:
    text = additional_context or ""
    if not text.strip():
        return {}
    return {
        "hookSpecificOutput": {
            "hookEventName": hook_event_name,
            "additionalContext": text,
        }
    }


def _tool_event(
    kind: int,
    *,
    tool_call_id: str = "",
    tool_name: str = "",
    text: str = "",
    arguments_json: bytes = b"",
    error_message: str = "",
) -> harness_pb2.SessionEvent:
    event = harness_pb2.SessionEvent(
        event_id=f"evt-{uuid.uuid4().hex[:16]}",
        kind=kind,
        tool_call_id=sanitize_utf8(tool_call_id),
        tool_name=sanitize_utf8(tool_name),
        text=sanitize_utf8(text),
        arguments_json=arguments_json,
        error_message=sanitize_utf8(error_message),
    )
    return sanitize_proto_strings(event)


def _usage_event(scrubber: Scrubber, usage: Any) -> harness_pb2.SessionEvent:
    def pick(*names: str) -> int:
        for name in names:
            value = usage.get(name) if isinstance(usage, dict) else getattr(usage, name, None)
            if isinstance(value, int):
                return value
        return 0

    return harness_pb2.SessionEvent(
        event_id=f"evt-{uuid.uuid4().hex[:16]}",
        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE,
        usage=harness_pb2.TokenUsage(
            input_tokens=pick("input_tokens"),
            output_tokens=pick("output_tokens"),
            cache_read_tokens=pick("cache_read_input_tokens"),
            cache_write_tokens=pick("cache_creation_input_tokens"),
        ),
    )
