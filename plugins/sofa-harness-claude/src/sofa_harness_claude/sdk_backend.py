"""ClaudeAgentBackend: real claude-agent-sdk session wiring for the sofa harness."""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import re
import uuid
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from sofa.harness.v1 import harness_pb2

from sofa_harness_claude.auth import (
    AuthResolution,
    child_env_with_proxy,
    default_is_container,
    resolve_auth,
)
from sofa_harness_claude.backend import (
    AgentSession,
    SessionNotFoundError,
    SessionOpenParams,
    TurnCallbacks,
    TurnOutcome,
    UnsupportedCapabilityError,
    resolve_wire_model,
)
from sofa_harness_claude.proxy import AuthProxy
from sofa_harness_claude.scrub import Scrubber, default_scrubber
from sofa_harness_claude.utf8_guard import sanitize_proto_strings, sanitize_utf8

HOST_TOOL_PREFIX = "mcp__sofa__"
HOST_MCP_SERVER_NAME = "sofa"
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
# Tools force-denied for read-only (QC) sessions; Agent/Task are included so a
# sub-agent can never regain write access behind the parent's back.
READ_ONLY_DENIED_TOOLS = (
    "Write",
    "Edit",
    "MultiEdit",
    "NotebookEdit",
    "NotebookWrite",
    "Bash",
    "PowerShell",
    "Agent",
    "Task",
    "EnterWorktree",
    "ExitWorktree",
    "Workflow",
    "CronCreate",
    "CronDelete",
    "ScheduleWakeup",
    "Monitor",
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

_FILE_PATH_TOOL_NAMES = frozenset(
    {"Read", "Edit", "MultiEdit", "Write", "NotebookRead", "NotebookEdit"}
)
_PATTERN_TOOL_NAMES = frozenset({"Grep", "Glob"})


class SDKUnavailableError(RuntimeError):
    """Raised when claude-agent-sdk is not importable in the plugin runtime."""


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


def select_tools(params: SessionOpenParams) -> list[str] | None:
    """Allow-list built-in tools; an explicit empty allow-list stays empty."""
    if not params.available_tools_configured:
        return None
    requested = set(params.available_tools)
    return [name for name in BUILTIN_TOOL_NAMES if name in requested]


def select_disallowed_tools(params: SessionOpenParams) -> list[str]:
    denied = set(params.excluded_tools)
    denied.update(ALWAYS_DENIED_TOOLS)
    if params.is_read_only:
        denied.update(READ_ONLY_DENIED_TOOLS)
    return sorted(denied)


def is_host_tool(tool_name: str, host_tool_names: dict[str, str] | set[str]) -> bool:
    if tool_name.startswith(HOST_TOOL_PREFIX):
        return True
    return tool_name in host_tool_names


def restore_host_tool_name(tool_name: str) -> str:
    if tool_name.startswith(HOST_TOOL_PREFIX):
        return tool_name[len(HOST_TOOL_PREFIX) :]
    return tool_name


def _truncate(text: str, limit: int) -> str:
    if limit <= 0 or len(text) <= limit:
        return text
    if limit <= 3:
        return text[:limit]
    return text[: limit - 3] + "..."


def _one_line(text: str) -> str:
    return re.sub(r"\s+", " ", text).strip()


def _compact_json(value: Any) -> str:
    try:
        return json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True)
    except (TypeError, ValueError):
        return str(value)


def _first_string(arguments: dict[str, Any], keys: tuple[str, ...]) -> str:
    for key in keys:
        value = arguments.get(key)
        if isinstance(value, str) and value.strip():
            return value
    return ""


def tool_argument_summary(tool_name: str, arguments: Any) -> str:
    """Render a one-line, human-readable summary of a tool call's arguments."""
    if arguments is None:
        arguments = {}
    if not isinstance(arguments, dict):
        return _truncate(_one_line(_compact_json(arguments)), TOOL_ARGUMENT_SUMMARY_MAX_CHARS)

    display = restore_host_tool_name(tool_name or "")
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
        summary = _compact_json(arguments)
    return _truncate(_one_line(summary), TOOL_ARGUMENT_SUMMARY_MAX_CHARS)


def tool_result_content_text(value: Any) -> str:
    """Flatten a tool result payload (str, dict, or content-block list) into plain text."""
    if value is None:
        return ""
    if isinstance(value, str):
        return value
    if isinstance(value, (bytes, bytearray)):
        return bytes(value).decode("utf-8", errors="replace")
    if isinstance(value, dict):
        for key in ("text", "stdout", "stderr", "content"):
            item = value.get(key)
            if isinstance(item, str):
                return item
        return _compact_json(value)
    if isinstance(value, (list, tuple)):
        parts = [tool_result_content_text(item) for item in value]
        return "\n".join(part for part in parts if part)
    return str(value)


def bash_shell_output(value: Any) -> str:
    """Extract combined stdout/stderr text from a Bash tool result payload."""
    if isinstance(value, dict):
        chunks = [
            value[key]
            for key in ("stdout", "stderr")
            if isinstance(value.get(key), str) and value.get(key)
        ]
        if chunks:
            return "\n".join(chunks)
    return tool_result_content_text(value)


def tool_result_summary(tool_name: str, value: Any) -> str:
    display = restore_host_tool_name(tool_name or "")
    text = bash_shell_output(value) if display == "Bash" else tool_result_content_text(value)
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
    return parsed if parsed > 0 else 0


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


def classify_claude_tool(tool_name: str, tool_input: Any) -> tuple[int, str]:
    """Map Claude built-in tool names to host ToolCategory plus Bash command preview."""
    if tool_name in READ_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_READ, ""
    if tool_name in WRITE_TOOL_NAMES:
        return harness_pb2.TOOL_CATEGORY_WRITE, ""
    if tool_name in ("Bash", "PowerShell"):
        command = ""
        if isinstance(tool_input, dict):
            command = str(tool_input.get("command") or "")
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

    host_tools = list(params.host_tools)
    host_tool_map = {f"{HOST_TOOL_PREFIX}{spec.name}": spec.name for spec in host_tools}

    mcp_servers: dict[str, Any] = {}
    allowed_tools: list[str] = []
    bridge: HostToolBridge | None = None
    if host_tools:
        server, bridge = _build_host_mcp_server(sdk, host_tools)
        mcp_servers[HOST_MCP_SERVER_NAME] = server
        allowed_tools.extend(host_tool_map.keys())
    mcp_servers.update(_external_mcp_servers(params))

    selected = select_tools(params)
    resume_id = resolve_source_session_id(params)
    # Claude Code rejects `--session-id` combined with `--resume` unless the
    # turn is forking: "--session-id with --continue or --resume also needs
    # --fork-session." An ordinary resume must let the CLI keep the source id,
    # so `session_id` is pinned only for fresh sessions and native forks.
    pinned_session_id = session_id if (not resume_id or fork_session) else ""
    options = sdk.ClaudeAgentOptions(
        cwd=params.working_directory or None,
        model=resolve_wire_model(params) or None,
        system_prompt=params.system_prompt or None,
        env=env,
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
    )


def _build_host_mcp_server(
    sdk: Any, host_tools: list[harness_pb2.HostToolSpec]
) -> tuple[Any, HostToolBridge]:
    """Expose sofa host tools as an in-process SDK MCP server named `sofa`.

    The raw McpSdkServerConfig must reach `options.mcp_servers` unwrapped: the CLI
    transport JSON-serializes every entry, so any wrapper object is rejected.
    """
    bridge = HostToolBridge()
    sdk_tools = []
    for spec in host_tools:
        schema = _schema_from_spec(spec)
        sdk_tools.append(
            sdk.tool(spec.name, spec.description or f"sofa host tool {spec.name}", schema)(
                bridge.make_handler(spec.name)
            )
        )
    server = sdk.create_sdk_mcp_server(
        name=HOST_MCP_SERVER_NAME, version="1.0.0", tools=sdk_tools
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
        self.calls: list[tuple[str, dict[str, Any]]] = []
        # The session observes in-process MCP calls so host tools show up in the
        # same tool-observability stream as built-in tools.
        self.observer: Any | None = None

    def bind(self, callbacks: TurnCallbacks | None) -> None:
        self.callbacks = callbacks

    def make_handler(self, tool_name: str) -> Callable[[dict[str, Any]], Awaitable[dict[str, Any]]]:
        async def handler(args: dict[str, Any]) -> dict[str, Any]:
            callbacks = self.callbacks
            if callbacks is None:
                return {"content": [{"type": "text", "text": "no active sofa turn"}], "is_error": True}
            observer = self.observer
            payload = dict(args or {})
            # MCP handlers receive no tool_use_id; claim the id the CLI already
            # announced for this tool so start/complete share one correlation key.
            call_id = observer._claim_pending_tool_use(tool_name) if observer is not None else ""
            if observer is not None:
                await observer._emit_tool_start(call_id, tool_name, payload)
            self.calls.append((tool_name, payload))
            response = await callbacks.invoke_host_tool(
                call_id,
                tool_name,
            sanitize_utf8(json.dumps(args or {}, ensure_ascii=False)).encode("utf-8"),
            )
            text = response.text_result_for_llm or ""
            if response.handler_error:
                if observer is not None:
                    await observer._emit_tool_complete(
                        call_id, tool_name, None, succeeded=False, error_message=response.handler_error
                    )
                return {"content": [{"type": "text", "text": response.handler_error}], "is_error": True}
            if observer is not None:
                await observer._emit_tool_complete(call_id, tool_name, text, succeeded=True)
            return {"content": [{"type": "text", "text": text}], "is_error": False}

        return handler


ClientFactory = Callable[[Any], Any]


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
        resolution = resolve_auth(params, is_container_fn=self._is_container_fn)
        for secret in resolution.secrets:
            self._scrubber.register(secret)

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
        self._registered_tool_calls: dict[str, list[str]] = {}
        self._turn_lock = asyncio.Lock()
        self._closed = False
        self._bridge = runtime.bridge
        if self._bridge is not None:
            self._bridge.observer = self
        # Per-turn tool-observability bookkeeping, reset in run_turn.
        self._emitted_tool_starts: set[str] = set()
        self._emitted_tool_completes: set[str] = set()
        self._emitted_shell_outputs: set[str] = set()
        self._tool_names_by_id: dict[str, str] = {}
        self._pending_tool_use_ids: list[tuple[str, str]] = []
        self._last_tool_use_id_by_name: dict[str, str] = {}
        self._skipped_subagent_read_tool_ids: set[str] = set()
        self._compaction_emitted = False
        self._context_usage_probed = False
        self._context_usage: Any = None

    # ---- hooks -----------------------------------------------------------
    async def _on_pre_tool_use(self, input_data: dict[str, Any], tool_use_id: str | None, _context: Any) -> dict[str, Any]:
        tool_name = str(input_data.get("tool_name") or "")
        if self._should_skip_hook(tool_name):
            return {}

        if self._params.is_read_only and self._blocks_read_only(tool_name):
            return _deny_hook(tool_name, "read-only QC session blocks write and sub-agent tools")

        if bool(input_data.get("agent_id")) and tool_name in READ_TOOL_NAMES:
            if tool_use_id:
                self._skipped_subagent_read_tool_ids.add(tool_use_id)
            return _allow_hook()

        callbacks = self._callbacks
        if callbacks is None:
            return {}

        tool_input = input_data.get("tool_input") or {}
        tool_category, command_preview = classify_claude_tool(tool_name, tool_input)
        arguments = self._scrubber.scrub(json.dumps(tool_input, ensure_ascii=False)).encode("utf-8")
        decision = await callbacks.pre_tool_use(
            tool_use_id or "",
            restore_host_tool_name(tool_name),
            arguments,
            tool_category=tool_category,
            command_preview=command_preview,
        )
        if decision.allow:
            self._remember_registered_tool_call(tool_name, tool_use_id or "")
            await self._emit_tool_start(tool_use_id or "", tool_name, tool_input)
        specific: dict[str, Any] = {
            "hookEventName": "PreToolUse",
            "permissionDecision": "deny" if not decision.allow else "allow",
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
        if bool(input_data.get("agent_id")) and tool_name in READ_TOOL_NAMES:
            return {}
        self._forget_registered_tool_call(tool_name, tool_use_id or "")
        additional_context = await self._report_tool_use(
            tool_name, tool_use_id, succeeded=True, error_message=""
        )
        await self._emit_tool_complete(
            tool_use_id or "", tool_name, input_data.get("tool_response"), succeeded=True
        )
        return _post_tool_context_hook(self._scrubber.scrub(additional_context))

    async def _on_post_tool_use_failure(self, input_data: dict[str, Any], tool_use_id: str | None, _context: Any) -> dict[str, Any]:
        tool_name = str(input_data.get("tool_name") or "")
        if self._should_skip_hook(tool_name):
            return {}
        if bool(input_data.get("agent_id")) and tool_name in READ_TOOL_NAMES:
            return {}
        self._forget_registered_tool_call(tool_name, tool_use_id or "")
        error = str(input_data.get("error") or input_data.get("tool_response") or "tool failed")
        additional_context = await self._report_tool_use(
            tool_name, tool_use_id, succeeded=False, error_message=error
        )
        await self._emit_tool_complete(
            tool_use_id or "", tool_name, None, succeeded=False, error_message=error
        )
        return _post_tool_context_hook(
            self._scrubber.scrub(additional_context), hook_event_name="PostToolUseFailure"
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

    def _remember_registered_tool_call(self, tool_name: str, tool_use_id: str) -> None:
        self._registered_tool_calls.setdefault(tool_name, []).append(tool_use_id)

    def _pop_registered_tool_call(self, tool_name: str) -> str | None:
        tool_use_ids = self._registered_tool_calls.get(tool_name)
        if not tool_use_ids:
            return None
        tool_use_id = tool_use_ids.pop()
        if not tool_use_ids:
            del self._registered_tool_calls[tool_name]
        return tool_use_id

    def _forget_registered_tool_call(self, tool_name: str, tool_use_id: str) -> None:
        tool_use_ids = self._registered_tool_calls.get(tool_name)
        if not tool_use_ids:
            return
        try:
            tool_use_ids.remove(tool_use_id)
        except ValueError:
            return
        if not tool_use_ids:
            del self._registered_tool_calls[tool_name]

    async def _release_registered_tool_call(self, tool_name: str, reason: str) -> None:
        tool_use_id = self._pop_registered_tool_call(tool_name)
        if tool_use_id is None:
            return
        await self._report_tool_use(tool_name, tool_use_id, succeeded=False, error_message=reason)

    async def _report_tool_use(
        self, tool_name: str, tool_use_id: str | None, *, succeeded: bool, error_message: str
    ) -> str:
        callbacks = self._callbacks
        if callbacks is None:
            return ""
        result = await callbacks.post_tool_use(
            tool_use_id or "", restore_host_tool_name(tool_name), succeeded, self._scrubber.scrub(error_message)
        )
        return str(result or "")

    # ---- tool observability ------------------------------------------------
    def _reset_tool_observability(self) -> None:
        self._emitted_tool_starts.clear()
        self._emitted_tool_completes.clear()
        self._emitted_shell_outputs.clear()
        self._tool_names_by_id.clear()
        self._pending_tool_use_ids.clear()
        self._last_tool_use_id_by_name.clear()
        self._skipped_subagent_read_tool_ids.clear()
        self._compaction_emitted = False

    def _remember_pending_tool_use(self, tool_use_id: str, tool_name: str) -> None:
        if tool_use_id and tool_name:
            self._pending_tool_use_ids.append((tool_use_id, tool_name))
            self._last_tool_use_id_by_name[tool_name] = tool_use_id

    def _claim_pending_tool_use(self, tool_name: str) -> str:
        """Return the id the CLI announced for `tool_name`, consuming the pending entry."""
        wanted = restore_host_tool_name(tool_name or "")
        if not wanted:
            return ""
        for index, (tool_use_id, name) in enumerate(self._pending_tool_use_ids):
            if restore_host_tool_name(name) == wanted:
                del self._pending_tool_use_ids[index]
                return tool_use_id
        # The CLI may re-invoke a tool for the same announced id after the first
        # invocation completed; fall back so the retry still dedupes.
        return self._last_tool_use_id_by_name.get(wanted, "")

    def _drop_pending_tool_use(self, tool_use_id: str) -> None:
        if not tool_use_id:
            return
        self._pending_tool_use_ids = [
            (candidate, name)
            for candidate, name in self._pending_tool_use_ids
            if candidate != tool_use_id
        ]

    def _display_tool_name(self, tool_name: str, tool_use_id: str) -> str:
        base = restore_host_tool_name(tool_name or "")
        if base:
            return base
        return self._tool_names_by_id.get(tool_use_id, "")

    def _arguments_json(self, arguments: Any, summary: str) -> bytes:
        payload = arguments if arguments is not None else {}
        try:
            raw = json.dumps(payload, ensure_ascii=False, separators=(",", ":"))
        except (TypeError, ValueError):
            raw = json.dumps({"summary": summary}, ensure_ascii=False)
        scrubbed = self._scrubber.scrub(raw).encode("utf-8")
        if len(scrubbed) > TOOL_ARGUMENTS_JSON_MAX_BYTES:
            return self._scrubber.scrub(
                json.dumps({"summary": summary, "truncated": True}, ensure_ascii=False)
            ).encode("utf-8")
        return scrubbed

    async def _emit_tool_start(self, tool_use_id: str, tool_name: str, arguments: Any) -> None:
        callbacks = self._callbacks
        if callbacks is None:
            return
        call_id = str(tool_use_id or "")
        if call_id and call_id in self._emitted_tool_starts:
            return
        name = self._display_tool_name(tool_name, call_id)
        if call_id:
            self._emitted_tool_starts.add(call_id)
            if name:
                self._tool_names_by_id[call_id] = name
                self._last_tool_use_id_by_name[name] = call_id
        summary = tool_argument_summary(name, arguments)
        await callbacks.emit_event(
            _tool_event(
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                tool_call_id=call_id,
                tool_name=name,
                text=self._scrubber.scrub(summary),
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
        if call_id and call_id in self._emitted_tool_completes:
            return
        name = self._display_tool_name(tool_name, call_id)
        if call_id:
            self._emitted_tool_completes.add(call_id)
        self._drop_pending_tool_use(call_id)
        summary = tool_result_summary(name, result) if succeeded else ""
        await callbacks.emit_event(
            _tool_event(
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
                tool_call_id=call_id,
                tool_name=name,
                text=_truncate(self._scrubber.scrub(summary), TOOL_RESULT_SUMMARY_MAX_CHARS),
                error_message=self._scrubber.scrub(str(error_message or "")),
            )
        )
        if name != "Bash" or not succeeded:
            return
        output = bash_shell_output(result)
        if not output:
            return
        shell_key = call_id or "bash"
        if shell_key in self._emitted_shell_outputs:
            return
        self._emitted_shell_outputs.add(shell_key)
        await callbacks.emit_event(
            _tool_event(
                harness_pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT,
                tool_call_id=call_id,
                tool_name=name,
                # Scrub first, then bound: redaction may lengthen the payload.
                text=_truncate(self._scrubber.scrub(output), TOOL_SHELL_OUTPUT_MAX_CHARS),
            )
        )

    async def _allow_after_pre_hook(self, tool_name: str, input_data: dict[str, Any], _context: Any) -> Any:
        """can_use_tool gate; the PreToolUse hook already asked the sofa host."""
        sdk = _load_sdk()
        if self._params.is_read_only and self._blocks_read_only(tool_name):
            await self._release_registered_tool_call(tool_name, "read-only QC session blocks write tools")
            return sdk.PermissionResultDeny(message="read-only QC session blocks write tools", interrupt=False)
        return sdk.PermissionResultAllow(updated_input=input_data)

    def _blocks_read_only(self, tool_name: str) -> bool:
        base = restore_host_tool_name(tool_name)
        # Host tools are sofa-side gated, so they are never blocked here.
        if tool_name.startswith(HOST_TOOL_PREFIX) or base in self.runtime.host_tool_names:
            return False
        if base in WRITE_TOOL_NAMES or base in READ_ONLY_DENIED_TOOLS:
            return True
        if base.startswith("mcp__"):
            allowed = {
                str(name)
                for name in self._params.harness_options.get("readonly_mcp_tools", []) or []
            }
            return base not in allowed
        return False

    def _should_skip_hook(self, tool_name: str) -> bool:
        # Anti-double-interception: host tools are already sofa-side.
        if tool_name.startswith(HOST_TOOL_PREFIX):
            return True
        return tool_name in self.runtime.host_tool_names

    # ---- client lifecycle ------------------------------------------------
    def _client_options(self) -> Any:
        options = self.runtime.options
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
        connect = getattr(client, "connect", None)
        if connect is not None:
            await connect()
        elif hasattr(client, "__aenter__"):
            await client.__aenter__()
        return client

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
        except Exception:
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
            self._reset_tool_observability()
            if self._bridge is not None:
                self._bridge.bind(callbacks)
            try:
                client = await self._ensure_client()
                await self._probe_context_usage_once(client)
                await client.query(prompt)
                return await self._consume(client, callbacks)
            finally:
                self._callbacks = None
                self._registered_tool_calls.clear()
                self._reset_tool_observability()
                if self._bridge is not None:
                    self._bridge.bind(None)

    async def _consume(self, client: Any, callbacks: TurnCallbacks) -> TurnOutcome:
        sdk = _load_sdk()
        text_parts: list[str] = []
        message_id = ""
        usage: Any | None = None
        async for message in client.receive_response():
            name = type(message).__name__
            if isinstance(message, sdk.StreamEvent):
                await self._emit_stream_event(message, callbacks)
            elif isinstance(message, sdk.AssistantMessage):
                message_id = message_id or f"msg-{uuid.uuid4().hex[:12]}"
                is_subagent = getattr(message, "parent_tool_use_id", None) is not None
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
                        if is_subagent and block_name in READ_TOOL_NAMES and block_id:
                            self._skipped_subagent_read_tool_ids.add(block_id)
                        self._remember_pending_tool_use(block_id, restore_host_tool_name(block_name))
                        await self._emit_tool_start(
                            block_id, block_name, getattr(block, "input", {}) or {}
                        )
                if getattr(message, "usage", None):
                    usage = message.usage
                if getattr(message, "parent_tool_use_id", None) is None:
                    await self._maybe_emit_context_pressure(message, message_id, callbacks)
            elif _is_sdk_instance(message, sdk, "UserMessage"):
                await self._consume_user_message(message)
            elif isinstance(message, sdk.ResultMessage):
                if getattr(message, "usage", None):
                    usage = message.usage
                if getattr(message, "result", None):
                    text_parts = [message.result]
            elif _is_sdk_instance(message, sdk, "SystemMessage") or name == "SystemMessage":
                if getattr(message, "subtype", "") == "compact_boundary":
                    await self._emit_compaction_completed()
        if usage is not None:
            await callbacks.emit_event(_usage_event(self._scrubber, usage))
        final = self._scrubber.scrub("".join(text_parts))
        return TurnOutcome(assistant_message_id=message_id, final_content=final)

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

    async def _consume_user_message(self, message: Any) -> None:
        sdk = _load_sdk()
        tool_result_cls = getattr(sdk, "ToolResultBlock", None)
        content = getattr(message, "content", None)
        if tool_result_cls is None or not isinstance(content, (list, tuple)):
            return
        is_subagent = getattr(message, "parent_tool_use_id", None) is not None
        for block in content:
            if not isinstance(block, tool_result_cls):
                continue
            tool_use_id = str(getattr(block, "tool_use_id", "") or "")
            tool_name = self._tool_names_by_id.get(tool_use_id, "")
            if tool_use_id in self._skipped_subagent_read_tool_ids or (
                is_subagent and tool_name in READ_TOOL_NAMES
            ):
                self._skipped_subagent_read_tool_ids.discard(tool_use_id)
                self._drop_pending_tool_use(tool_use_id)
                continue
            value = getattr(block, "content", None)
            if getattr(block, "is_error", False):
                await self._emit_tool_complete(
                    tool_use_id,
                    self._tool_names_by_id.get(tool_use_id, ""),
                    None,
                    succeeded=False,
                    error_message=tool_result_content_text(value) or "tool failed",
                )
            else:
                await self._emit_tool_complete(
                    tool_use_id,
                    self._tool_names_by_id.get(tool_use_id, ""),
                    value,
                    succeeded=True,
                )

    async def _emit_stream_event(self, message: Any, callbacks: TurnCallbacks) -> None:
        event = getattr(message, "event", None) or {}
        if not isinstance(event, dict):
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
        if self._proxy is not None:
            await self._proxy.aclose()
            self._proxy = None


def _deny_hook(tool_name: str, reason: str) -> dict[str, Any]:
    return {
        "hookSpecificOutput": {
            "hookEventName": "PreToolUse",
            "permissionDecision": "deny",
            "permissionDecisionReason": reason,
        }
    }


def _allow_hook() -> dict[str, Any]:
    return {
        "hookSpecificOutput": {
            "hookEventName": "PreToolUse",
            "permissionDecision": "allow",
        }
    }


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
