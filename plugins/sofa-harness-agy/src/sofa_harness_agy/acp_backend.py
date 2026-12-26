"""ACP v1 stdio client backend driving `agy acp` with loopback MCP host-tool bridging."""

from __future__ import annotations

import asyncio
import collections
import contextlib
import json
import os
import secrets
import shlex
import shutil
import sys
import tempfile
import time
import uuid
from pathlib import Path
from typing import Any

import nib_harness_sdk
from nib_harness_sdk import HostToolNamespace, harness_pb2, scrub_json_value_only

from sofa_harness_agy.backend import (
    STDERR_TAIL_MAX_LINES,
    STDERR_WARNING_MIN_INTERVAL_SECONDS,
    AgentSession,
    SessionOpenParams,
    TurnCallbacks,
    TurnOutcome,
    _build_system_instructions_with_skills,
    _is_sensitive_warning_key,
    _new_event_id,
    _now_unix_nano,
    _prepare_skills,
    _text_indicates_warning_kind,
    bound_warning,
    build_session_scrubber,
    build_warning_text,
    classify_agy_tool,
    stderr_indicates_upstream_error,
    strip_agy_tool_prefix,
)
from sofa_harness_agy.utf8_guard import (
    dumps_utf8_bytes,
    sanitize_json_value,
    sanitize_proto_strings,
    sanitize_utf8,
)

_AGY_ACP_FAKE_WINDOW_THRESHOLD = 1_000_000
_AGY_ACP_DEFAULT_COMPACT_CAP = 512_000
_MANAGED_HOOK_NAME = "nib-managed-gate"
_MANAGED_HOOK_TIMEOUT_SECONDS = 60


def _container_markers_present() -> bool:
    """Return True when running inside a sofa sandbox container."""
    return Path("/.dockerenv").exists() or Path("/run/.containerenv").exists()


def is_isolated_home_env(env: dict[str, str]) -> bool:
    """Detect an explicitly isolated HOME; a container marker alone is not proof."""
    if str(env.get("SOFA_ISOLATED_HOME") or "") == "1":
        return True
    return str(env.get("HOME") or "").strip() == "/tmp/sofa-home"


def _positive_int(value: Any) -> int:
    if isinstance(value, bool):
        return 0
    try:
        parsed = int(value)
    except (TypeError, ValueError):
        return 0
    return max(0, parsed)


def resolve_window_settings(
    context_window_tokens: Any,
    auto_compact_token_limit: Any,
    options: dict[str, Any] | None,
) -> tuple[int, int]:
    """Resolve window/compact overrides with request-first, options fallback."""
    opts = options or {}
    window = (
        _positive_int(context_window_tokens)
        or _positive_int(opts.get("context_window_tokens"))
        or _positive_int(opts.get("context_window"))
        or _positive_int(opts.get("model_context_window"))
    )
    compact = (
        _positive_int(auto_compact_token_limit)
        or _positive_int(opts.get("auto_compact_token_limit"))
        or _positive_int(opts.get("model_auto_compact_token_limit"))
    )
    return window, compact


def resolve_agy_window_limits(params: SessionOpenParams) -> tuple[int, int]:
    """Resolve explicit window/compact overrides from proto fields or options."""
    return resolve_window_settings(
        params.context_window_tokens,
        params.auto_compact_token_limit,
        params.harness_options,
    )


def compute_agy_context_pressure(
    update: dict[str, Any], params: SessionOpenParams
) -> harness_pb2.ContextPressure | None:
    """Compute calibrated ACP ContextPressure, capping fake 1M windows at 512K."""
    used = _positive_int(update.get("used"))
    reported_size = _positive_int(update.get("size"))
    configured_window, configured_compact = resolve_agy_window_limits(params)
    window = configured_window or reported_size
    if configured_compact > 0:
        effective = configured_compact
    elif configured_window > 0:
        effective = configured_window
    elif reported_size >= _AGY_ACP_FAKE_WINDOW_THRESHOLD:
        effective = _AGY_ACP_DEFAULT_COMPACT_CAP
    else:
        effective = reported_size
    if effective <= 0:
        return harness_pb2.ContextPressure(known=False, current_context_tokens=used)
    return harness_pb2.ContextPressure(
        known=True,
        current_context_tokens=used,
        reported_window_tokens=window,
        effective_auto_compact_limit=effective,
        fill_ratio=used / effective,
    )


def _first_nonempty(*values: Any) -> str:
    for value in values:
        if isinstance(value, str) and value.strip():
            return value.strip()
    return ""


def is_root_session_update(
    params: dict[str, Any],
    update: dict[str, Any],
    acp_session_id: str,
) -> bool:
    """Strictly filter usage updates to the root ACP conversation."""
    session_id = _first_nonempty(
        update.get("sessionId"),
        update.get("session_id"),
        params.get("sessionId"),
        params.get("session_id"),
    )
    if session_id and acp_session_id and session_id != acp_session_id:
        return False
    conv_id = _first_nonempty(
        update.get("conversationId"),
        update.get("conversation_id"),
        params.get("conversationId"),
        params.get("conversation_id"),
    )
    root_conv_id = _first_nonempty(
        update.get("rootConversationId"),
        update.get("root_conversation_id"),
        params.get("rootConversationId"),
        params.get("root_conversation_id"),
    )
    if conv_id and root_conv_id and conv_id != root_conv_id:
        return False
    if conv_id:
        return (
            conv_id == "root"
            or conv_id == acp_session_id
            or (bool(root_conv_id) and conv_id == root_conv_id)
        )
    if root_conv_id:
        return root_conv_id == "root" or root_conv_id == acp_session_id
    return bool(session_id and acp_session_id and session_id == acp_session_id)


def _shell_command(args: list[str]) -> str:
    if os.name == "nt":
        return " ".join(f'"{arg}"' if any(ch.isspace() for ch in arg) else arg for arg in args)
    return " ".join(shlex.quote(arg) for arg in args)


def _managed_hook_entry(python_executable: str, phase: str) -> dict[str, Any]:
    command = _shell_command(
        [python_executable, "-m", "sofa_harness_agy.hook_bridge", phase]
    )
    return {
        "matcher": "*",
        "hooks": [
            {
                "type": "command",
                "command": command,
                "timeout": _MANAGED_HOOK_TIMEOUT_SECONDS,
            }
        ],
    }


def build_managed_hooks_config(python_executable: str | None = None) -> dict[str, Any]:
    """Build Antigravity's named-hook hooks.json schema for sofa gates."""
    python_exe = python_executable or sys.executable
    return {
        _MANAGED_HOOK_NAME: {
            "enabled": True,
            "PreToolUse": [_managed_hook_entry(python_exe, "pre")],
            "PostToolUse": [_managed_hook_entry(python_exe, "post")],
        }
    }


def _is_path_within(path: Path, root: Path) -> bool:
    try:
        path.resolve().relative_to(root.resolve())
        return True
    except (OSError, ValueError):
        return False


def _load_hook_config_object(path: Path) -> dict[str, Any]:
    if not path.is_file():
        return {}
    try:
        loaded = json.loads(path.read_text(encoding="utf-8", errors="replace"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError):
        return {}
    return loaded if isinstance(loaded, dict) else {}


def _write_json_atomic(path: Path, data: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temp_name = tempfile.mkstemp(prefix=".hooks-", suffix=".json", dir=str(path.parent))
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(dumps_utf8_bytes(data, indent=2) + b"\n")
        os.chmod(temp_name, 0o600)
        os.replace(temp_name, path)
    except BaseException:
        with contextlib.suppress(OSError):
            os.unlink(temp_name)
        raise


def install_managed_hooks(
    env: dict[str, str],
    working_directory: str = "",
    python_executable: str | None = None,
) -> list[Path]:
    """Write managed hooks.json under an isolated HOME, never in the workspace."""
    if not is_isolated_home_env(env):
        return []
    raw_home = str(env.get("HOME") or "").strip()
    if not raw_home:
        return []
    home = Path(raw_home)
    forbidden_roots = [Path("/workspace")]
    if working_directory:
        forbidden_roots.append(Path(working_directory))
    if any(_is_path_within(home, root) for root in forbidden_roots):
        return []

    managed = build_managed_hooks_config(python_executable)
    rel_paths = (
        Path(".gemini") / "antigravity" / "hooks.json",
        Path(".gemini") / "config" / "hooks.json",
    )
    written: list[Path] = []
    for rel in rel_paths:
        target = home / rel
        existing = _load_hook_config_object(target)
        existing[_MANAGED_HOOK_NAME] = managed[_MANAGED_HOOK_NAME]
        _write_json_atomic(target, existing)
        written.append(target)
    return written


def _resolve_agy_cli(options: dict[str, Any]) -> tuple[str, list[str]]:
    explicit = str(options.get("cli_path") or "").strip()
    raw_args = options.get("cli_args")
    if isinstance(raw_args, list):
        args = [str(x) for x in raw_args]
    else:
        args = ["acp"]

    if explicit:
        return explicit, args

    found = shutil.which("agy") or shutil.which("agy.exe")
    if found:
        return found, args

    if os.name == "nt":
        candidate = Path.home() / "AppData" / "Local" / "agy" / "bin" / "agy.exe"
        if candidate.is_file():
            return str(candidate), args

    raise RuntimeError(
        "agy CLI executable not found on PATH; install Antigravity CLI (`agy`) or set harness options.cli_path"
    )


def _pythonpath_for_bridge(existing: str | None = None) -> str:
    pkg_src = str(Path(__file__).resolve().parent.parent)
    sdk_src = str(Path(nib_harness_sdk.__file__).resolve().parent.parent)
    if existing is None:
        existing = os.environ.get("PYTHONPATH", "")
    parts = [pkg_src, sdk_src]
    if existing:
        parts.append(existing)
    return os.pathsep.join(parts)


def _pick_option_id(options: list[dict[str, Any]], *, allow: bool) -> str:
    target_kinds = ("allow_once", "allow_always") if allow else ("reject_once", "reject_always")
    for kind in target_kinds:
        for opt in options:
            if opt.get("kind") == kind and opt.get("optionId"):
                return str(opt["optionId"])
    for opt in options:
        oid = str(opt.get("optionId") or "")
        if allow and "allow" in oid.lower():
            return oid
        if not allow and ("reject" in oid.lower() or "deny" in oid.lower()):
            return oid
    return "allow-once" if allow else "reject-once"


def _sanitize_structured_stderr_value(value: Any, *, depth: int = 0) -> Any:
    if depth > 8:
        return "[TRUNCATED]"
    if isinstance(value, dict):
        sanitized: dict[str, Any] = {}
        for key, item in value.items():
            key_text = str(key)
            if _is_sensitive_warning_key(key_text):
                continue
            sanitized[sanitize_utf8(key_text)] = _sanitize_structured_stderr_value(
                item, depth=depth + 1
            )
        return sanitized
    if isinstance(value, list):
        return [
            _sanitize_structured_stderr_value(item, depth=depth + 1) for item in value
        ]
    if isinstance(value, str):
        return sanitize_utf8(value)
    return value


def _sanitize_structured_stderr_line(scrubber: Any, text: str) -> str:
    parsed = json.loads(text)
    sanitized = _sanitize_structured_stderr_value(parsed)
    encoded = json.dumps(sanitized, ensure_ascii=False, separators=(",", ":"))
    return scrub_json_value_only(scrubber, encoded)


def _sanitize_stderr_line(scrubber: Any, text: str) -> str:
    if text.lstrip().startswith(("{", "[")):
        try:
            return _sanitize_structured_stderr_line(scrubber, text)
        except (ValueError, TypeError, RecursionError):
            pass
    return scrubber.scrub(sanitize_utf8(text))


def _extract_chunk_text(update: dict[str, Any]) -> str:
    content = update.get("content")
    if isinstance(content, dict) and content.get("type") == "text":
        return str(content.get("text") or "")
    if isinstance(update.get("text"), str):
        return update["text"]
    return ""


def _warning_update_fragments(update: dict[str, Any], kind: str) -> tuple[bool, list[Any]]:
    keys = (
        "error",
        "warning",
        "warnings",
        "errorMessage",
        "error_message",
        "errorDetail",
        "error_detail",
    )
    fragments: list[Any] = []
    for key in keys:
        value = update.get(key)
        if value is None or value == "" or value == [] or value == {}:
            continue
        fragments.append(value)
    kind_warning = _text_indicates_warning_kind(kind)
    if kind_warning and not fragments:
        for key, value in update.items():
            if key == "sessionUpdate" or value in (None, "", [], {}):
                continue
            if _is_sensitive_warning_key(key):
                continue
            fragments.append(value)
    return kind_warning, fragments


def _extract_tool_error(update: dict[str, Any]) -> str:
    if isinstance(update.get("error"), str) and update["error"]:
        return update["error"]
    content = update.get("content")
    if isinstance(content, list):
        parts: list[str] = []
        for item in content:
            if isinstance(item, dict):
                inner = item.get("content")
                if isinstance(inner, dict) and inner.get("type") == "text" and inner.get("text"):
                    parts.append(str(inner["text"]))
        if parts:
            return "\n".join(parts)
    return "tool call failed"


def _decision_to_dict(decision: harness_pb2.PreToolUseDecision) -> dict[str, Any]:
    modified: dict[str, Any] | None = None
    raw_modified = bytes(decision.modified_arguments_json or b"")
    if raw_modified:
        try:
            parsed = json.loads(raw_modified.decode("utf-8"))
            if isinstance(parsed, dict) and parsed:
                modified = parsed
        except (UnicodeDecodeError, json.JSONDecodeError):
            modified = None
    return {
        "allow": bool(decision.allow),
        "reason": str(decision.deny_reason or ""),
        "additional_context": str(decision.additional_context or ""),
        "modified_arguments": modified,
    }


def _allow_decision() -> dict[str, Any]:
    return {
        "allow": True,
        "reason": "",
        "additional_context": "",
        "modified_arguments": None,
    }


def _deny_decision(reason: str) -> dict[str, Any]:
    return {
        "allow": False,
        "reason": reason,
        "additional_context": "",
        "modified_arguments": None,
    }


def _extract_exit_code(update: dict[str, Any]) -> int | None:
    for source in (update, update.get("rawOutput"), update.get("raw_output")):
        if not isinstance(source, dict):
            continue
        for key in ("exitCode", "exit_code"):
            value = source.get(key)
            if isinstance(value, int) and not isinstance(value, bool):
                return value
    return None


class AgyACPSession:
    """Persistent ACP v1 session backed by a dedicated `agy acp` subprocess."""

    def __init__(self, backend: AgyACPBackend, sofa_session_id: str, params: SessionOpenParams) -> None:
        self._backend = backend
        self._sofa_session_id = sofa_session_id
        self._params = params
        self._host_namespace = HostToolNamespace(params.host_tool_namespace)
        self._host_tool_specs = list(params.host_tools)
        self._host_tool_names = {spec.name for spec in params.host_tools}
        self._proc: asyncio.subprocess.Process | None = None
        self._reader_task: asyncio.Task[None] | None = None
        self._stderr_task: asyncio.Task[None] | None = None
        self._stderr_tail: collections.deque[str] = collections.deque(
            maxlen=STDERR_TAIL_MAX_LINES
        )
        self._scrubber = build_session_scrubber(params)
        self._last_stderr_warning_at: float | None = None
        self._bridge_server: asyncio.AbstractServer | None = None
        self._bridge_port = 0
        self._bridge_token = secrets.token_hex(16)
        self._temp_stage_root: str | None = None
        self._managed_hooks_active = False
        self._managed_hooks_paths: list[Path] = []

        self._rpc_seq = 0
        self._write_lock = asyncio.Lock()
        self._pending_rpcs: dict[int, asyncio.Future[dict[str, Any]]] = {}
        self._pending_perm_ids: list[int] = []
        self._acp_session_id = ""
        self._agent_caps: dict[str, Any] = {}

        self._callbacks: TurnCallbacks | None = None
        self._turn_text_parts: list[str] = []
        self._turn_message_id = ""
        # ACP tool_call_update is a delta: omitted name/kind/rawInput preserve the
        # prior tool_call values. This is protocol metadata only for translation.
        self._acp_tool_call_metadata: dict[str, dict[str, Any]] = {}
        self._closed = False

    def _state_file(self, sid: str) -> Path | None:
        if not self._params.session_store_directory:
            return None
        store = Path(self._params.session_store_directory)
        store.mkdir(parents=True, exist_ok=True)
        return store / f"{sid}.acp.json"

    async def start(self, *, resume: bool) -> None:
        saved_acp_id = ""
        if resume:
            sf = self._state_file(self._sofa_session_id)
            if sf is None or not sf.is_file():
                raise KeyError(f"session not found: {self._sofa_session_id}")
            data = json.loads(sf.read_text(encoding="utf-8"))
            saved_acp_id = str(data.get("acp_session_id") or "")
            if not saved_acp_id:
                raise KeyError(f"session not found: {self._sofa_session_id}")

        cli_bin, cli_args = _resolve_agy_cli(self._params.harness_options)
        await self._start_host_tool_bridge()

        child_env = dict(os.environ)
        for k, v in self._params.harness_env.items():
            child_env[str(k)] = str(v)

        if self._bridge_port > 0:
            child_env["NIB_AGY_BRIDGE_PORT"] = str(self._bridge_port)
            child_env["NIB_AGY_BRIDGE_TOKEN"] = self._bridge_token
            child_env["NIB_HOST_TOOL_NAMES"] = ",".join(sorted(self._host_tool_names))
            child_env["NIB_HOST_TOOL_NAMESPACE"] = self._host_namespace.namespace
            child_env["NIB_EXTERNAL_MCP_SERVERS"] = ",".join(
                sorted(self._external_mcp_names())
            )

        window_tokens, compact_tokens = resolve_agy_window_limits(self._params)
        compact_override = compact_tokens or window_tokens
        if compact_override > 0:
            child_env["AGY_CLI_AUTO_COMPACT_OVERRIDE"] = str(compact_override)

        cwd = self._params.working_directory or os.getcwd()
        isolated_home = is_isolated_home_env(child_env)
        if isolated_home:
            child_env["PYTHONPATH"] = _pythonpath_for_bridge(child_env.get("PYTHONPATH"))
            self._managed_hooks_paths = install_managed_hooks(
                child_env,
                working_directory=cwd,
                python_executable=sys.executable,
            )
            self._managed_hooks_active = bool(self._managed_hooks_paths)
        else:
            self._managed_hooks_paths = []
            self._managed_hooks_active = False

        self._proc = await asyncio.create_subprocess_exec(
            cli_bin,
            *cli_args,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            cwd=cwd,
            env=child_env,
            limit=16 * 1024 * 1024,
        )
        self._reader_task = asyncio.create_task(self._stdout_loop())
        self._stderr_task = asyncio.create_task(self._stderr_loop())

        init_res = await self._call_rpc(
            "initialize",
            {"protocolVersion": 1, "clientCapabilities": {}},
        )
        self._agent_caps = init_res.get("agentCapabilities") or {}

        eff_skill_dirs, active_entries, _, temp_stage_root = _prepare_skills(self._params)
        self._temp_stage_root = temp_stage_root
        combined_sys = _build_system_instructions_with_skills(
            self._params.system_prompt or "", active_entries
        )
        if self._host_tool_specs:
            tool_list_str = ", ".join(spec.name for spec in self._host_tool_specs)
            host_hint = (
                f"Host protocol tools ({tool_list_str}) are available via the `{self._host_namespace.namespace}` MCP server. "
                "Invoke them directly with their exact parameters when required."
            )
            combined_sys = f"{combined_sys}\n\n{host_hint}".strip() if combined_sys else host_hint

        mcp_servers = self._build_acp_mcp_servers()
        additional_dirs = [
             str(Path(p).resolve())
            for p in eff_skill_dirs
            if p and Path(p).is_dir()
        ]
        sess_caps = self._agent_caps.get("sessionCapabilities") or self._agent_caps.get("session_capabilities") or {}

        req_params: dict[str, Any] = {
            "cwd": str(Path(cwd).resolve()),
            "mcpServers": mcp_servers,
        }
        if additional_dirs and "additionalDirectories" in sess_caps:
            req_params["additionalDirectories"] = additional_dirs
        if combined_sys:
            ag_meta = (self._agent_caps.get("_meta") or {}).get("antigravity") or {}
            if (ag_meta.get("systemPrompt") or {}).get("append"):
                req_params["_meta"] = {"antigravity": {"systemPrompt": {"append": combined_sys}}}
            elif "systemPrompt" in sess_caps:
                req_params["systemPrompt"] = {
                    "mode": "append",
                    "content": [{"type": "text", "text": combined_sys}],
                }

        if resume:
            req_params["sessionId"] = saved_acp_id
            method = "session/resume" if "resume" in sess_caps else "session/load"
            open_res = await self._call_rpc(method, req_params)
            self._acp_session_id = saved_acp_id
        else:
            open_res = await self._call_rpc("session/new", req_params)
            self._acp_session_id = str(open_res.get("sessionId") or "")
            if not self._acp_session_id:
                raise RuntimeError("agy acp session/new returned empty sessionId")
            sf = self._state_file(self._sofa_session_id)
            if sf is not None:
                sf.write_text(
                    json.dumps({"acp_session_id": self._acp_session_id}),
                    encoding="utf-8",
                )

        await self._configure_model_and_effort(open_res if isinstance(open_res, dict) else {})

    def _build_acp_mcp_servers(self) -> list[dict[str, Any]]:
        servers: list[dict[str, Any]] = []
        if self._host_tool_specs and self._bridge_port > 0:
            servers.append(
                {
                    "name": self._host_namespace.namespace,
                    "command": sys.executable,
                    "args": [
                        "-m",
                        "sofa_harness_agy.mcp_stdio_bridge",
                        "--port",
                        str(self._bridge_port),
                    ],
                    "env": [
                        {"name": "NIB_AGY_BRIDGE_TOKEN", "value": self._bridge_token},
                        {"name": "NIB_HOST_TOOL_NAMESPACE", "value": self._host_namespace.namespace},
                        {
                            "name": "NIB_EXTERNAL_MCP_SERVERS",
                            "value": ",".join(sorted(self._external_mcp_names())),
                        },
                        {"name": "PYTHONPATH", "value": _pythonpath_for_bridge()},
                    ],
                }
            )
        mcp_caps = self._agent_caps.get("mcpCapabilities") or {}
        for srv in self._params.mcp_servers:
            which = srv.WhichOneof("transport")
            if which == "stdio":
                servers.append(
                    {
                        "name": srv.name,
                        "command": srv.stdio.command,
                        "args": list(srv.stdio.args),
                        "env": [{"name": k, "value": v} for k, v in srv.stdio.env.items()],
                    }
                )
            elif which == "http" and mcp_caps.get("http"):
                servers.append(
                    {
                        "type": "http",
                        "name": srv.name,
                        "url": srv.http.url,
                        "headers": [{"name": k, "value": v} for k, v in srv.http.headers.items()],
                    }
                )
        return servers

    async def _configure_model_and_effort(self, open_res: dict[str, Any]) -> None:
        desired_model = (self._params.profile.strip() or self._params.model.strip())
        effort = self._params.reasoning_effort.strip().lower()
        if not desired_model and not effort:
            return

        avail_models = {
            str(m.get("modelId") or "")
            for m in ((open_res.get("models") or {}).get("availableModels") or [])
            if isinstance(m, dict)
        }

        target_model_id = ""
        if desired_model and effort and f"{desired_model}-{effort}" in avail_models:
            target_model_id = f"{desired_model}-{effort}"
        elif desired_model and desired_model in avail_models:
            target_model_id = desired_model
        elif desired_model:
            target_model_id = f"{desired_model}-{effort}" if effort and not desired_model.endswith(f"-{effort}") else desired_model

        if target_model_id:
            with contextlib.suppress(RuntimeError, KeyError, OSError):
                await self._call_rpc(
                    "session/set_model",
                    {"sessionId": self._acp_session_id, "modelId": target_model_id},
                )
                return

        if desired_model:
            with contextlib.suppress(RuntimeError, KeyError, OSError):
                await self._call_rpc(
                    "session/set_config_option",
                    {"sessionId": self._acp_session_id, "configId": "model", "value": desired_model},
                )
        if effort:
            with contextlib.suppress(RuntimeError, KeyError, OSError):
                await self._call_rpc(
                    "session/set_config_option",
                    {"sessionId": self._acp_session_id, "configId": "thought_level", "value": effort},
                )

    def _build_host_tools_manifest(self) -> list[dict[str, Any]]:
        tools_manifest: list[dict[str, Any]] = []
        for spec in self._host_tool_specs:
            schema: dict[str, Any] = {"type": "object", "properties": {}}
            if spec.parameters_json_schema:
                try:
                    parsed = json.loads(spec.parameters_json_schema.decode("utf-8"))
                    if isinstance(parsed, dict):
                        schema = parsed
                except (UnicodeDecodeError, json.JSONDecodeError):
                    schema = {"type": "object", "properties": {}}
            tools_manifest.append(
                {
                    "name": spec.name,
                    "description": spec.description or f"Host tool {spec.name}",
                    "inputSchema": schema,
                }
            )
        return tools_manifest

    async def _resolve_pre_tool_use(
        self,
        call_id: str,
        tool_name: str,
        raw_input: Any,
        tool_kind: str,
        *,
        channel: int,
    ) -> dict[str, Any]:
        call_id = sanitize_utf8(call_id or "")
        tool_name = sanitize_utf8(tool_name)
        args_dict = sanitize_json_value(raw_input) if isinstance(raw_input, dict) else {}
        normalized_name = sanitize_utf8(strip_agy_tool_prefix(tool_name))
        if self._is_host_tool(normalized_name, args_dict):
            return _allow_decision()
        if self._is_forbidden_by_tool_filters(normalized_name):
            return _deny_decision("tool is excluded by provider tool filters")
        cb = self._callbacks
        if cb is None:
            return _deny_decision("no active turn")
        category, preview = classify_agy_tool(tool_name, args_dict, tool_kind)
        preview = sanitize_utf8(preview)
        if channel == harness_pb2.OBSERVATION_CHANNEL_STREAM:
            queue = getattr(cb, "stream_queue", None)
            if queue is not None:
                try:
                    return await self._stream_pre_tool_use(
                        queue,
                        call_id=call_id,
                        tool_name=tool_name,
                        args_dict=args_dict,
                        category=category,
                        preview=preview,
                    )
                except asyncio.CancelledError:
                    raise
                except Exception as exc:  # noqa: BLE001 - host gate failure is fail-closed
                    return _deny_decision(
                        f"pre_tool_use failed: {sanitize_utf8(str(exc))}"
                    )
        try:
            decision = await cb.pre_tool_use(
                call_id,
                tool_name,
                dumps_utf8_bytes(args_dict),
                tool_category=category,
                command_preview=preview,
                channel=channel,
            )
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - host gate failure is fail-closed
            return _deny_decision(f"pre_tool_use failed: {sanitize_utf8(str(exc))}")
        return _decision_to_dict(decision)

    async def _stream_pre_tool_use(
        self,
        queue: Any,
        *,
        call_id: str,
        tool_name: str,
        args_dict: dict[str, Any],
        category: int,
        preview: str,
    ) -> dict[str, Any]:
        future: asyncio.Future[Any] = asyncio.get_running_loop().create_future()
        await queue.push(
            (
                "pre",
                {
                    "tool_call_id": call_id,
                    "tool_name": tool_name,
                    "arguments_json": dumps_utf8_bytes(args_dict),
                    "tool_category": category,
                    "command_preview": preview,
                    "channel": harness_pb2.OBSERVATION_CHANNEL_STREAM,
                },
                future,
            )
        )
        try:
            decision = await future
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - host gate failure is fail-closed
            return _deny_decision(f"pre_tool_use failed: {sanitize_utf8(str(exc))}")
        return _decision_to_dict(decision)

    async def _resolve_post_tool_use(
        self,
        call_id: str,
        tool_name: str,
        raw_input: Any,
        succeeded: bool,
        error_message: str,
        command_preview: str,
        exit_code: int | None,
        *,
        channel: int,
        tool_kind: str = "",
    ) -> str:
        call_id = sanitize_utf8(call_id or "")
        tool_name = sanitize_utf8(tool_name)
        args_dict = sanitize_json_value(raw_input) if isinstance(raw_input, dict) else {}
        if self._is_host_tool(strip_agy_tool_prefix(tool_name), args_dict):
            return ""
        cb = self._callbacks
        if cb is None:
            return ""
        if not command_preview:
            _, command_preview = classify_agy_tool(tool_name, args_dict, tool_kind)
        error_message = sanitize_utf8(error_message)
        command_preview = sanitize_utf8(command_preview)
        if channel == harness_pb2.OBSERVATION_CHANNEL_STREAM:
            queue = getattr(cb, "stream_queue", None)
            if queue is not None:
                return await self._stream_post_tool_use(
                    queue,
                    call_id=call_id,
                    tool_name=tool_name,
                    args_dict=args_dict,
                    succeeded=succeeded,
                    error_message=error_message,
                    command_preview=command_preview,
                    exit_code=exit_code,
                )
        try:
            context = await cb.post_tool_use(
                call_id,
                tool_name,
                succeeded,
                error_message,
                channel=channel,
                arguments_json=dumps_utf8_bytes(args_dict),
                command_preview=command_preview,
                exit_code=exit_code if exit_code is not None else 0,
                has_exit_code=exit_code is not None,
            )
        except asyncio.CancelledError:
            raise
        except Exception:  # noqa: BLE001 - post hooks are advisory only
            return ""
        return str(context or "")

    async def _stream_post_tool_use(
        self,
        queue: Any,
        *,
        call_id: str,
        tool_name: str,
        args_dict: dict[str, Any],
        succeeded: bool,
        error_message: str,
        command_preview: str,
        exit_code: int | None,
    ) -> str:
        future: asyncio.Future[Any] = asyncio.get_running_loop().create_future()
        await queue.push(
            (
                "post",
                {
                    "tool_call_id": call_id,
                    "tool_name": tool_name,
                    "succeeded": succeeded,
                    "error_message": error_message,
                    "channel": harness_pb2.OBSERVATION_CHANNEL_STREAM,
                    "arguments_json": dumps_utf8_bytes(args_dict),
                    "command_preview": command_preview,
                    "exit_code": exit_code if exit_code is not None else 0,
                    "has_exit_code": exit_code is not None,
                },
                future,
            )
        )
        try:
            return str(await future or "")
        except asyncio.CancelledError:
            raise
        except Exception:  # noqa: BLE001 - post hooks are advisory only
            return ""

    async def _handle_bridge_pre_tool_use(self, req: dict[str, Any]) -> dict[str, Any]:
        call_id = str(req.get("tool_call_id") or "")
        tool_name = str(req.get("tool_name") or "")
        tool_kind = str(req.get("tool_kind") or "")
        raw_input = req.get("arguments")
        decision = await self._resolve_pre_tool_use(
            call_id,
            tool_name,
            raw_input,
            tool_kind,
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
        )
        return {
            "allow": bool(decision.get("allow")),
            "reason": str(decision.get("reason") or ""),
            "additional_context": str(decision.get("additional_context") or ""),
            "modified_arguments": decision.get("modified_arguments"),
        }

    async def _handle_bridge_post_tool_use(self, req: dict[str, Any]) -> dict[str, Any]:
        call_id = str(req.get("tool_call_id") or "")
        tool_name = str(req.get("tool_name") or "")
        tool_kind = str(req.get("tool_kind") or "")
        raw_input = req.get("arguments")
        succeeded = req.get("succeeded", True) is not False
        error_message = str(req.get("error_message") or "")
        command_preview = str(req.get("command_preview") or "")
        raw_exit_code = req.get("exit_code")
        exit_code = (
            raw_exit_code
            if isinstance(raw_exit_code, int) and not isinstance(raw_exit_code, bool)
            else None
        )
        context = await self._resolve_post_tool_use(
            call_id,
            tool_name,
            raw_input,
            succeeded,
            error_message,
            command_preview,
            exit_code,
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
            tool_kind=tool_kind,
        )
        return {"additional_context": context}

    async def _handle_bridge_call(self, req: dict[str, Any]) -> dict[str, Any]:
        cb = self._callbacks
        tname = sanitize_utf8(str(req.get("name") or ""))
        targs = req.get("arguments")
        if not isinstance(targs, dict):
            targs = {}
        else:
            targs = sanitize_json_value(targs)
        if cb is None:
            return {"is_error": True, "text": f"no active turn for host tool {tname}"}
        try:
            transport_id = f"host-invoke-{secrets.token_hex(16)}"
            host_resp = await cb.invoke_host_tool(
                transport_id, tname, dumps_utf8_bytes(targs)
            )
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - isolate per-request bridge faults
            return {"is_error": True, "text": sanitize_utf8(str(exc))}
        is_err = host_resp.result_type == harness_pb2.HOST_TOOL_RESULT_TYPE_FAILURE
        text = (
            (host_resp.handler_error or host_resp.text_result_for_llm)
            if is_err
            else host_resp.text_result_for_llm
        )
        return {"is_error": is_err, "text": sanitize_utf8(text or "")}

    async def _dispatch_bridge_request(self, req: dict[str, Any]) -> dict[str, Any]:
        token = str(req.get("token") or "").encode("utf-8", errors="replace")
        if not secrets.compare_digest(
            token, self._bridge_token.encode("utf-8", errors="replace")
        ):
            return {
                "is_error": True,
                "text": "unauthorized bridge token",
                "allow": False,
                "reason": "unauthorized bridge token",
            }
        op = sanitize_utf8(str(req.get("op") or ""))
        if op == "list":
            return {"tools": self._build_host_tools_manifest()}
        if op == "call":
            return await self._handle_bridge_call(req)
        if op == "pre_tool_use":
            return await self._handle_bridge_pre_tool_use(req)
        if op == "post_tool_use":
            return await self._handle_bridge_post_tool_use(req)
        return {
            "is_error": True,
            "text": f"unknown bridge op: {op}",
            "allow": False,
            "reason": f"unknown bridge op: {op}",
        }

    async def _start_host_tool_bridge(self) -> None:
        if self._bridge_server is not None:
            return

        async def _handle_bridge(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
            try:
                line = await reader.readline()
                if not line:
                    return
                try:
                    req = sanitize_json_value(json.loads(line.decode("utf-8", errors="replace")))
                    if not isinstance(req, dict):
                        raise TypeError("bridge request must be a JSON object")
                    resp = await self._dispatch_bridge_request(req)
                except Exception as exc:  # noqa: BLE001 - isolate per-connection faults
                    error_text = sanitize_utf8(str(exc))
                    resp = {
                        "is_error": True,
                        "text": error_text,
                        "allow": False,
                        "reason": error_text,
                    }
                writer.write(dumps_utf8_bytes(resp, separators=(",", ":")) + b"\n")
                await writer.drain()
            except Exception:  # noqa: BLE001 - isolate per-connection bridge faults
                return
            finally:
                try:
                    writer.close()
                except (OSError, RuntimeError):
                    pass

        self._bridge_server = await asyncio.start_server(
            _handle_bridge,
            host="127.0.0.1",
            port=0,
            limit=16 * 1024 * 1024,
        )
        self._bridge_port = self._bridge_server.sockets[0].getsockname()[1]

    async def _send_json(self, payload: dict[str, Any]) -> None:
        if self._proc is None or self._proc.stdin is None:
            raise RuntimeError("agy acp process is not running")
        data = dumps_utf8_bytes(payload, separators=(",", ":")) + b"\n"
        async with self._write_lock:
            self._proc.stdin.write(data)
            await self._proc.stdin.drain()

    async def _call_rpc(self, method: str, params: dict[str, Any]) -> dict[str, Any]:
        self._rpc_seq += 1
        rid = self._rpc_seq
        fut: asyncio.Future[dict[str, Any]] = asyncio.get_running_loop().create_future()
        self._pending_rpcs[rid] = fut
        try:
            await self._send_json({"jsonrpc": "2.0", "id": rid, "method": method, "params": params})
            msg = await fut
        finally:
            self._pending_rpcs.pop(rid, None)

        if "error" in msg and msg["error"] is not None:
            err = msg["error"]
            code = err.get("code", 0) if isinstance(err, dict) else 0
            err_msg = err.get("message", str(err)) if isinstance(err, dict) else str(err)
            if code == -32000 or "auth" in err_msg.lower():
                raise RuntimeError(f"authentication required (401): {err_msg}")
            if code == -32002 or "not found" in err_msg.lower():
                raise KeyError(f"session not found: {err_msg}")
            raise RuntimeError(f"agy acp {method} error ({code}): {err_msg}")
        res = msg.get("result")
        return res if isinstance(res, dict) else {}

    def _external_mcp_names(self) -> set[str]:
        return {
            str(srv.name).strip()
            for srv in self._params.mcp_servers
            if str(srv.name).strip()
        }

    @staticmethod
    def _is_external_mcp_tool(name: str, external_servers: set[str]) -> bool:
        for server in external_servers:
            if name.startswith((f"mcp_{server}_", f"mcp__{server}__")):
                return True
        return False

    def _is_host_tool(self, name: str, raw_input: Any) -> bool:
        name = strip_agy_tool_prefix(name)
        if name in self._host_tool_names:
            return True
        namespace = self._host_namespace.namespace
        external = self._external_mcp_names()
        if self._is_external_mcp_tool(name, external):
            return False
        if name == "call_mcp_tool" and isinstance(raw_input, dict):
            srv = str(
                raw_input.get("server")
                or raw_input.get("server_name")
                or raw_input.get("serverName")
                or raw_input.get("ServerName")
                or ""
            )
            return srv == namespace and srv not in external
        for prefix in (f"mcp__{namespace}__", f"mcp_{namespace}_"):
            if name.startswith(prefix):
                return name[len(prefix) :] in self._host_tool_names
        return False

    def _is_forbidden_by_tool_filters(self, name: str) -> bool:
        return bool(
            (self._params.excluded_tools_configured and name in self._params.excluded_tools)
            or (self._params.available_tools_configured and name not in self._params.available_tools)
        )

    async def _handle_permission_request(self, rid: int, params: dict[str, Any]) -> None:
        self._pending_perm_ids.append(rid)
        try:
            tc = params.get("toolCall") or {}
            if not isinstance(tc, dict):
                tc = {}
            call_id = sanitize_utf8(str(tc.get("toolCallId") or tc.get("id") or ""))
            tname, tkind, raw_in = self._merged_acp_tool_call(call_id, tc)
            options = params.get("options") or []

            if self._is_host_tool(tname, raw_in):
                chosen = _pick_option_id(options, allow=True)
                await self._send_json(
                    {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "selected", "optionId": chosen}}}
                )
                return

            decision = await self._resolve_pre_tool_use(
                call_id,
                tname,
                raw_in,
                tkind,
                channel=harness_pb2.OBSERVATION_CHANNEL_PERMISSION,
            )
            allow = bool(decision.get("allow"))

            chosen = _pick_option_id(options, allow=allow)
            if rid not in self._pending_perm_ids:
                return
            await self._send_json(
                {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "selected", "optionId": chosen}}}
            )
        finally:
            if rid in self._pending_perm_ids:
                self._pending_perm_ids.remove(rid)

    @staticmethod
    async def _emit_stream_event(
        cb: TurnCallbacks, queue: Any, event: harness_pb2.SessionEvent
    ) -> None:
        if queue is not None:
            await queue.push(("event", event))
            return
        await cb.emit_event(event)

    def _merged_acp_tool_call(
        self, call_id: str, update: dict[str, Any]
    ) -> tuple[str, str, dict[str, Any]]:
        """Resolve ACP tool-call delta semantics for event translation only."""
        prev = self._acp_tool_call_metadata.get(call_id) if call_id else None
        raw_name = update.get("name")
        if not isinstance(raw_name, str) or not raw_name:
            raw_name = str(prev.get("name") or "") if prev else ""
        name = sanitize_utf8(raw_name)

        raw_title = update.get("title")
        if not isinstance(raw_title, str) or not raw_title:
            raw_title = str(prev.get("title") or "") if prev else ""
        title = sanitize_utf8(raw_title)

        tname = name or title or "tool"

        raw_kind = update.get("kind")
        if not raw_kind and prev:
            raw_kind = prev.get("kind", "")
        tkind = sanitize_utf8(str(raw_kind or ""))

        raw_in = update.get("rawInput")
        if raw_in is None and prev:
            raw_in = prev.get("rawInput")
        args_dict = sanitize_json_value(raw_in) if isinstance(raw_in, dict) else {}
        if call_id:
            self._acp_tool_call_metadata[call_id] = {
                "name": name,
                "title": title,
                "kind": tkind,
                "rawInput": args_dict,
            }
        return tname, tkind, args_dict

    def _forget_acp_tool_call(self, call_id: str) -> None:
        if call_id:
            self._acp_tool_call_metadata.pop(call_id, None)

    async def _emit_warning(
        self,
        cb: TurnCallbacks | None,
        queue: Any,
        text: str,
    ) -> None:
        if cb is None:
            return
        warning_text = bound_warning(self._scrubber, text)
        if not warning_text:
            return
        event = harness_pb2.SessionEvent(
            event_id=_new_event_id(),
            timestamp_unix_nano=_now_unix_nano(),
            kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
            message_id=sanitize_utf8(self._turn_message_id),
            text=warning_text,
        )
        try:
            await self._emit_stream_event(cb, queue, event)
        except Exception:  # noqa: BLE001 - warning delivery must never break a turn
            return

    async def _handle_server_notification(self, method: str, params: Any) -> None:
        cb = self._callbacks
        if cb is None or not isinstance(method, str) or not method.strip():
            return
        method_warning = _text_indicates_warning_kind(method)
        payload_warning = False
        fragments: list[Any] = []
        if isinstance(params, dict):
            for key in (
                "error",
                "warning",
                "warnings",
                "error_message",
                "errorMessage",
                "detail",
                "details",
                "message",
                "reason",
            ):
                value = params.get(key)
                if value in (None, "", [], {}):
                    continue
                if key in (
                    "error",
                    "warning",
                    "warnings",
                    "error_message",
                    "errorMessage",
                ):
                    payload_warning = True
                fragments.append(value)
            if not fragments:
                for key, value in params.items():
                    if str(key) == "sessionUpdate" or value in (None, "", [], {}):
                        continue
                    if _is_sensitive_warning_key(key):
                        continue
                    fragments.append(value)
        elif params not in (None, "", [], {}):
            fragments.append(params)
        if not method_warning and not payload_warning:
            return
        queue = getattr(cb, "stream_queue", None)
        warning_text = build_warning_text(
            f"agy acp notification {method.strip()}",
            *fragments,
            scrubber=self._scrubber,
        )
        await self._emit_warning(cb, queue, warning_text)

    async def _handle_session_update(self, params: dict[str, Any]) -> None:
        cb = self._callbacks
        if cb is None or not isinstance(params, dict):
            return
        update = params.get("update")
        if not isinstance(update, dict):
            return
        update = sanitize_json_value(update)
        kind = str(update.get("sessionUpdate") or "")
        queue = getattr(cb, "stream_queue", None)

        kind_warning, warning_fragments = _warning_update_fragments(update, kind)
        if kind_warning or warning_fragments:
            warning_text = build_warning_text(
                f"agy acp {kind or 'warning'}",
                *warning_fragments,
                scrubber=self._scrubber,
            )
            await self._emit_warning(cb, queue, warning_text)

        if kind == "agent_thought_chunk":
            txt = sanitize_utf8(_extract_chunk_text(update))
            if txt:
                await self._emit_stream_event(
                    cb,
                    queue,
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
                        message_id=sanitize_utf8(self._turn_message_id),
                        text=txt,
                    ),
                )
        elif kind == "agent_message_chunk":
            txt = sanitize_utf8(_extract_chunk_text(update))
            if txt:
                self._turn_text_parts.append(txt)
                await self._emit_stream_event(
                    cb,
                    queue,
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                        message_id=sanitize_utf8(
                            str(update.get("messageId") or self._turn_message_id)
                        ),
                        text=txt,
                    ),
                )
        elif kind == "tool_call":
            call_id = sanitize_utf8(str(update.get("toolCallId") or ""))
            tname, tkind, args_dict = self._merged_acp_tool_call(call_id, update)
            args_bytes = dumps_utf8_bytes(args_dict)
            status = str(update.get("status") or "")

            if status == "in_progress":
                if not self._is_host_tool(tname, args_dict):
                    await self._resolve_pre_tool_use(
                        call_id,
                        tname,
                        args_dict,
                        tkind,
                        channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
                    )

                await self._emit_stream_event(
                    cb,
                    queue,
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                        tool_call_id=call_id,
                        tool_name=tname,
                        arguments_json=args_bytes,
                    ),
                )
            elif status in ("completed", "failed"):
                self._forget_acp_tool_call(call_id)
        elif kind == "tool_call_update":
            call_id = sanitize_utf8(str(update.get("toolCallId") or ""))
            tname, tkind, args_dict = self._merged_acp_tool_call(call_id, update)
            status = str(update.get("status") or "")
            if status == "in_progress":
                if not self._is_host_tool(tname, args_dict):
                    await self._resolve_pre_tool_use(
                        call_id,
                        tname,
                        args_dict,
                        tkind,
                        channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
                    )
                await self._emit_stream_event(
                    cb,
                    queue,
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                        tool_call_id=call_id,
                        tool_name=tname,
                        arguments_json=dumps_utf8_bytes(args_dict),
                    ),
                )
            elif status in ("completed", "failed"):
                succeeded = status == "completed"
                err_msg = "" if succeeded else sanitize_utf8(_extract_tool_error(update))
                if not self._is_host_tool(tname, args_dict):
                    await self._resolve_post_tool_use(
                        call_id,
                        tname,
                        args_dict,
                        succeeded,
                        err_msg,
                        "",
                        _extract_exit_code(update),
                        channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
                        tool_kind=tkind,
                    )
                await self._emit_stream_event(
                    cb,
                    queue,
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
                        tool_call_id=call_id,
                        tool_name=tname,
                        error_message=err_msg,
                    ),
                )
                self._forget_acp_tool_call(call_id)
        elif kind == "usage_update":
            used = _positive_int(update.get("used"))
            await self._emit_stream_event(
                cb,
                queue,
                harness_pb2.SessionEvent(
                    event_id=_new_event_id(),
                    timestamp_unix_nano=_now_unix_nano(),
                    kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE,
                    usage=harness_pb2.TokenUsage(
                        model=sanitize_utf8(self._params.profile or self._params.model),
                        input_tokens=used,
                    ),
                ),
            )
            if is_root_session_update(params, update, self._acp_session_id):
                pressure = compute_agy_context_pressure(update, self._params)
                if pressure is not None:
                    sanitize_proto_strings(pressure)
                    await self._emit_stream_event(
                        cb,
                        queue,
                        harness_pb2.SessionEvent(
                            event_id=_new_event_id(),
                            timestamp_unix_nano=_now_unix_nano(),
                            kind=harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE,
                            context_pressure=pressure,
                        ),
                    )

    async def _stdout_loop(self) -> None:
        assert self._proc is not None and self._proc.stdout is not None
        try:
            while True:
                line = await self._proc.stdout.readline()
                if not line:
                    break
                text = line.decode("utf-8", errors="replace").strip()
                if not text:
                    continue
                try:
                    msg = sanitize_json_value(json.loads(text))
                except json.JSONDecodeError:
                    continue
                if not isinstance(msg, dict):
                    continue

                if "method" in msg and "id" in msg and msg["id"] is not None:
                    method = msg.get("method")
                    rid = int(msg["id"])
                    if method == "session/request_permission":
                        asyncio.create_task(self._handle_permission_request(rid, msg.get("params") or {}))
                    else:
                        asyncio.create_task(
                            self._send_json(
                                {
                                    "jsonrpc": "2.0",
                                    "id": rid,
                                    "error": {"code": -32601, "message": f"unsupported client method {method}"},
                                }
                            )
                        )
                elif "method" in msg:
                    method = str(msg.get("method") or "")
                    if method == "session/update":
                        try:
                            await self._handle_session_update(msg.get("params") or {})
                        except Exception:  # noqa: BLE001, S112 - malformed update must not kill stdout loop
                            continue
                    else:
                        try:
                            await self._handle_server_notification(
                                method, msg.get("params")
                            )
                        except Exception:  # noqa: BLE001, S112 - malformed notification must not kill stdout loop
                            continue
                elif "id" in msg and msg["id"] is not None:
                    fut = self._pending_rpcs.get(int(msg["id"]))
                    if fut is not None and not fut.done():
                        fut.set_result(msg)
        finally:
            if self._stderr_task is not None and not self._closed:
                try:
                    await asyncio.wait_for(self._stderr_task, timeout=0.5)
                except (TimeoutError, OSError):
                    pass
            stderr_tail = "\n".join(self._stderr_tail).strip()
            err_msg = f"agy acp subprocess exited unexpectedly{f': {stderr_tail}' if stderr_tail else ''}"
            for fut in list(self._pending_rpcs.values()):
                if not fut.done():
                    fut.set_exception(RuntimeError(err_msg))

    async def _stderr_loop(self) -> None:
        assert self._proc is not None and self._proc.stderr is not None
        try:
            while True:
                line = await self._proc.stderr.readline()
                if not line:
                    break
                text = sanitize_utf8(line.decode("utf-8", errors="replace").rstrip())
                if not text:
                    continue
                scrubbed_line = _sanitize_stderr_line(self._scrubber, text)
                self._stderr_tail.append(scrubbed_line)
                cb = self._callbacks
                if cb is None or not stderr_indicates_upstream_error(scrubbed_line):
                    continue
                now = time.monotonic()
                last = self._last_stderr_warning_at
                if (
                    last is not None
                    and now - last < STDERR_WARNING_MIN_INTERVAL_SECONDS
                ):
                    continue
                self._last_stderr_warning_at = now
                queue = getattr(cb, "stream_queue", None)
                warning_text = f"agy acp stderr: {scrubbed_line}"
                await self._emit_warning(cb, queue, warning_text)
        except OSError:
            return

    async def abort_turn(self) -> None:
        if not self._acp_session_id or self._proc is None:
            return
        for rid in list(self._pending_perm_ids):
            with contextlib.suppress(RuntimeError, KeyError, OSError):
                await self._send_json(
                    {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "cancelled"}}}
                )
        self._pending_perm_ids.clear()
        with contextlib.suppress(RuntimeError, KeyError, OSError):
            await self._send_json(
                {"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": self._acp_session_id}}
            )

    async def run_turn(self, turn_id: str, prompt: str, callbacks: TurnCallbacks) -> TurnOutcome:
        if not self._acp_session_id:
            await self.start(resume=bool(self._params.resume_session_id))
        self._callbacks = callbacks
        self._last_stderr_warning_at = None
        self._turn_text_parts = []
        self._acp_tool_call_metadata.clear()
        prompt = sanitize_utf8(prompt)
        self._turn_message_id = sanitize_utf8(f"msg-{turn_id}")
        try:
            await self._call_rpc(
                "session/prompt",
                {
                    "sessionId": self._acp_session_id,
                    "prompt": [{"type": "text", "text": prompt or " "}],
                },
            )
            await callbacks.emit_event(
                harness_pb2.SessionEvent(
                    event_id=_new_event_id(),
                    timestamp_unix_nano=_now_unix_nano(),
                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_IDLE,
                )
            )
            return TurnOutcome(
                assistant_message_id=sanitize_utf8(self._turn_message_id),
                final_content=sanitize_utf8("".join(self._turn_text_parts)),
            )
        except asyncio.CancelledError:
            await self.abort_turn()
            raise
        finally:
            self._callbacks = None

    async def resume(self) -> None:
        if self._proc is None or self._proc.returncode is not None:
            resume = bool(self._params.resume_session_id) or bool(self._acp_session_id)
            await self.start(resume=resume)

    async def read_mcp_resource(
        self, server_name: str, uri: str
    ) -> list[harness_pb2.MCPResourceContent]:
        raise NotImplementedError("MCP resource reading is not supported by agy ACP backend")

    async def close(self) -> None:
        self._closed = True
        try:
            if self._acp_session_id and self._proc is not None and self._proc.returncode is None:
                with contextlib.suppress(TimeoutError, RuntimeError, KeyError, OSError):
                    await asyncio.wait_for(
                        self._call_rpc("session/close", {"sessionId": self._acp_session_id}),
                        timeout=1.5,
                    )
        finally:
            if self._bridge_server is not None:
                self._bridge_server.close()
                with contextlib.suppress(OSError, RuntimeError):
                    await self._bridge_server.wait_closed()
                self._bridge_server = None
            if self._proc is not None:
                if self._proc.returncode is None:
                    try:
                        self._proc.terminate()
                        await asyncio.wait_for(self._proc.wait(), timeout=2.0)
                    except (OSError, TimeoutError):
                        with contextlib.suppress(OSError):
                            self._proc.kill()
                self._proc = None
            if self._reader_task is not None and not self._reader_task.done():
                self._reader_task.cancel()
                await asyncio.gather(self._reader_task, return_exceptions=True)
            if self._stderr_task is not None and not self._stderr_task.done():
                self._stderr_task.cancel()
                await asyncio.gather(self._stderr_task, return_exceptions=True)
            if self._temp_stage_root:
                shutil.rmtree(self._temp_stage_root, ignore_errors=True)
                self._temp_stage_root = None
            for key, sess in list(self._backend._sessions.items()):
                if sess is self:
                    self._backend._sessions.pop(key, None)


class AgyACPBackend:
    """AgentBackend driving `agy acp` (cached Google/Enterprise OAuth or GEMINI_API_KEY)."""

    def __init__(self) -> None:
        self._sessions: dict[str, AgyACPSession] = {}

    async def open_session(self, params: SessionOpenParams) -> tuple[str, bool, AgentSession]:
        if params.resume_session_id:
            existing = self._sessions.get(params.resume_session_id)
            if existing is not None:
                await existing.resume()
                return params.resume_session_id, True, existing
            sess = AgyACPSession(self, params.resume_session_id, params)
            try:
                await sess.start(resume=True)
            except RuntimeError as exc:
                if "agy CLI executable not found" not in str(exc):
                    raise
            self._sessions[params.resume_session_id] = sess
            return params.resume_session_id, True, sess

        sid = params.session_id or f"sess-agy-{uuid.uuid4().hex[:10]}"
        sess = AgyACPSession(self, sid, params)
        try:
            await sess.start(resume=False)
        except RuntimeError as exc:
            if "agy CLI executable not found" not in str(exc):
                raise
        self._sessions[sid] = sess
        return sid, False, sess
