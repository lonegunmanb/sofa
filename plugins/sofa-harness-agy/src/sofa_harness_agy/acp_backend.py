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
import uuid
from collections.abc import Awaitable, Callable
from pathlib import Path
from typing import Any

from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.backend import (
    _AGY_EXEC_TOOL_NAMES,
    _AGY_WRITE_TOOL_NAMES,
    AgentSession,
    SessionOpenParams,
    TurnCallbacks,
    TurnOutcome,
    _build_system_instructions_with_skills,
    _new_event_id,
    _now_unix_nano,
    _prepare_skills,
    classify_agy_tool,
    strip_agy_tool_prefix,
)
from sofa_harness_agy.utf8_guard import (
    dumps_utf8_bytes,
    sanitize_json_value,
    sanitize_proto_strings,
    sanitize_utf8,
)

_MUTATING_TOOL_NAMES = frozenset(
    _AGY_WRITE_TOOL_NAMES | _AGY_EXEC_TOOL_NAMES | {"generate_image"}
)
_MUTATING_TOOL_KINDS = frozenset({"edit", "delete", "move", "execute"})
_OBSERVER_SOURCES = frozenset({"hook", "acp_perm", "acp_update"})
_PATH_ARG_KEYS = frozenset(
    {
        "path",
        "paths",
        "file",
        "files",
        "filepath",
        "filepaths",
        "abspath",
        "absolutepath",
        "targetfile",
        "targetfiles",
        "directory",
        "directories",
        "directorypath",
        "directorypaths",
        "searchpath",
        "searchpaths",
        "source",
        "destination",
        "oldpath",
        "newpath",
        "frompath",
        "topath",
        "uri",
        "url",
        "urls",
    }
)


def _normalize_path_uri(value: str) -> str:
    if value.startswith("file://localhost/"):
        return value[len("file://localhost") :]
    if value.startswith("file://"):
        rest = value[len("file://") :]
        return rest if rest.startswith("/") else f"/{rest}"
    return value


def _normalize_signature_input(key: str, value: Any) -> Any:
    normalized_key = str(key).replace("_", "").replace("-", "").lower()
    if isinstance(value, str) and normalized_key in _PATH_ARG_KEYS:
        return _normalize_path_uri(value)
    if isinstance(value, dict):
        return {
            str(k): _normalize_signature_input(str(k), nested)
            for k, nested in value.items()
        }
    if isinstance(value, (list, tuple)):
        return [_normalize_signature_input(str(key), item) for item in value]
    return value


_AGY_ACP_FAKE_WINDOW_THRESHOLD = 1_000_000
_AGY_ACP_DEFAULT_COMPACT_CAP = 512_000
_MANAGED_HOOK_NAME = "sofa-managed-gate"
_MANAGED_HOOK_TIMEOUT_SECONDS = 60


class _DecisionEntry:
    __slots__ = ("task", "sources", "signature")

    def __init__(self, task: asyncio.Task[Any], source: str, signature: str) -> None:
        self.task = task
        self.sources = {source}
        self.signature = signature


class _DualObserverDecisionCache:
    """Correlate managed-hook and ACP observations across three observer sources."""

    def __init__(self) -> None:
        self._by_id: dict[str, _DecisionEntry] = {}
        self._by_signature: dict[str, list[_DecisionEntry]] = {}

    def clear(self) -> None:
        self._by_id.clear()
        self._by_signature.clear()

    def _remove(self, entry: _DecisionEntry) -> None:
        entries = self._by_signature.get(entry.signature)
        if not entries:
            return
        try:
            entries.remove(entry)
        except ValueError:
            return
        if not entries:
            self._by_signature.pop(entry.signature, None)

    def _forget_entry(self, entry: _DecisionEntry) -> None:
        self._remove(entry)
        for key, value in list(self._by_id.items()):
            if value is entry:
                self._by_id.pop(key, None)

    def _claim(self, entry: _DecisionEntry, call_id: str, source: str) -> None:
        entry.sources.add(source)
        if call_id:
            self._by_id[call_id] = entry
        if len(entry.sources) >= len(_OBSERVER_SOURCES):
            self._remove(entry)

    def evict(self, call_id: str, signature: str = "") -> None:
        """Evict a completed invocation so later identical calls re-enter the gate."""
        entry = self._by_id.get(call_id) if call_id else None
        if entry is None and signature:
            candidates = list(self._by_signature.get(signature, ()))
            entry = next(
                (candidate for candidate in candidates if "acp_update" in candidate.sources),
                None,
            )
            if entry is None and candidates:
                entry = candidates[0]
        if entry is not None:
            self._forget_entry(entry)

    async def resolve(
        self,
        call_id: str,
        signature: str,
        source: str,
        factory: Callable[[], Awaitable[Any]],
    ) -> Any:
        if call_id and call_id in self._by_id:
            entry = self._by_id[call_id]
            self._claim(entry, call_id, source)
            return await entry.task
        for entry in list(self._by_signature.get(signature, ())):
            if source not in entry.sources:
                self._claim(entry, call_id, source)
                return await entry.task
        task = asyncio.create_task(factory())
        entry = _DecisionEntry(task, source, signature)
        if call_id:
            self._by_id[call_id] = entry
        self._by_signature.setdefault(signature, []).append(entry)
        try:
            return await task
        except BaseException:
            self._forget_entry(entry)
            raise


def _container_markers_present() -> bool:
    """Return True when running inside a sofa sandbox container."""
    return Path("/.dockerenv").exists() or Path("/run/.containerenv").exists()


def is_isolated_home_env(env: dict[str, str]) -> bool:
    """Detect container-isolated / explicit temporary HOME environments."""
    if _container_markers_present():
        return True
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
    return parsed if parsed > 0 else 0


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


def _managed_hook_entry(python_executable: str) -> dict[str, Any]:
    command = _shell_command([python_executable, "-m", "sofa_harness_agy.hook_bridge"])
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
            "PreToolUse": [_managed_hook_entry(python_exe)],
            "PostToolUse": [_managed_hook_entry(python_exe)],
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
    proto_src = str(Path(__file__).resolve().parent / "proto")
    if existing is None:
        existing = os.environ.get("PYTHONPATH", "")
    parts = [pkg_src, proto_src]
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


def _extract_chunk_text(update: dict[str, Any]) -> str:
    content = update.get("content")
    if isinstance(content, dict) and content.get("type") == "text":
        return str(content.get("text") or "")
    if isinstance(update.get("text"), str):
        return update["text"]
    return ""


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
        self._host_tool_specs = list(params.host_tools)
        self._host_tool_names = {spec.name for spec in params.host_tools}
        self._proc: asyncio.subprocess.Process | None = None
        self._reader_task: asyncio.Task[None] | None = None
        self._stderr_task: asyncio.Task[None] | None = None
        self._stderr_tail: collections.deque[str] = collections.deque(maxlen=32)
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
        self._tool_names_by_id: dict[str, str] = {}
        self._tool_previews_by_id: dict[str, str] = {}
        self._tool_inputs_by_id: dict[str, dict[str, Any]] = {}
        self._tool_kinds_by_id: dict[str, str] = {}
        self._pre_cache = _DualObserverDecisionCache()
        self._post_cache = _DualObserverDecisionCache()
        self._turn_text_parts: list[str] = []
        self._turn_message_id = ""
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

        await self._start_host_tool_bridge()
        cli_bin, cli_args = _resolve_agy_cli(self._params.harness_options)

        child_env = dict(os.environ)
        for k, v in self._params.harness_env.items():
            child_env[str(k)] = str(v)

        if self._bridge_port > 0:
            child_env["SOFA_MCP_BRIDGE_PORT"] = str(self._bridge_port)
            child_env["SOFA_MCP_BRIDGE_TOKEN"] = self._bridge_token
            child_env["SOFA_HOST_TOOL_NAMES"] = ",".join(sorted(self._host_tool_names))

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
                f"Host protocol tools ({tool_list_str}) are available via the `sofa` MCP server. "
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
                    "name": "sofa",
                    "command": sys.executable,
                    "args": [
                        "-m",
                        "sofa_harness_agy.mcp_stdio_bridge",
                        "--port",
                        str(self._bridge_port),
                    ],
                    "env": [
                        {"name": "SOFA_MCP_BRIDGE_TOKEN", "value": self._bridge_token},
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

    @staticmethod
    def _normalized_tool_signature(tool_name: str, raw_input: dict[str, Any]) -> str:
        normalized_name = strip_agy_tool_prefix(tool_name)
        normalized_input = _normalize_signature_input("", raw_input)
        try:
            args_json = json.dumps(
                normalized_input,
                sort_keys=True,
                separators=(",", ":"),
                ensure_ascii=False,
                default=str,
            )
        except (TypeError, ValueError):
            args_json = "{}"
        return f"{normalized_name}\x00{args_json}"

    def _remember_tool_metadata(
        self,
        call_id: str,
        tool_name: str,
        raw_input: Any,
        tool_kind: str,
    ) -> tuple[int, str]:
        args_dict = raw_input if isinstance(raw_input, dict) else {}
        if not args_dict and call_id in self._tool_inputs_by_id:
            args_dict = self._tool_inputs_by_id[call_id]
        if (not tool_name or tool_name == "tool") and call_id in self._tool_names_by_id:
            tool_name = self._tool_names_by_id[call_id]
        category, preview = classify_agy_tool(tool_name, args_dict, tool_kind)
        if call_id:
            self._tool_names_by_id[call_id] = tool_name
            self._tool_previews_by_id[call_id] = preview
            self._tool_inputs_by_id[call_id] = args_dict
            self._tool_kinds_by_id[call_id] = tool_kind
        return category, preview

    async def _compute_pre_tool_decision(
        self,
        call_id: str,
        tool_name: str,
        args_dict: dict[str, Any],
        tool_kind: str,
    ) -> dict[str, Any]:
        call_id = sanitize_utf8(call_id)
        tool_name = sanitize_utf8(tool_name)
        normalized_name = sanitize_utf8(strip_agy_tool_prefix(tool_name))
        if self._is_sofa_mcp_tool(normalized_name, args_dict):
            return _allow_decision()
        if self._params.permission_mode == "read_only" and (
            normalized_name in _MUTATING_TOOL_NAMES
            or tool_kind.strip().lower() in _MUTATING_TOOL_KINDS
        ):
            return _deny_decision("tool is blocked by read-only permission mode")
        if self._is_forbidden_by_tool_filters(normalized_name):
            return _deny_decision("tool is excluded by sofa tool filters")
        cb = self._callbacks
        if cb is None:
            return _deny_decision("no active sofa turn")
        category, preview = classify_agy_tool(tool_name, args_dict, tool_kind)
        preview = sanitize_utf8(preview)
        try:
            args_bytes = dumps_utf8_bytes(args_dict)
            decision = await cb.pre_tool_use(
                call_id, tool_name, args_bytes, category, preview
            )
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - host gate failure is fail-closed
            return _deny_decision(f"sofa pre_tool_use error: {sanitize_utf8(str(exc))}")
        return _decision_to_dict(decision)

    async def _resolve_pre_tool_use(
        self,
        call_id: str,
        tool_name: str,
        raw_input: Any,
        tool_kind: str,
        *,
        source: str,
    ) -> dict[str, Any]:
        call_id = sanitize_utf8(call_id)
        tool_name = sanitize_utf8(tool_name)
        tool_kind = sanitize_utf8(tool_kind)
        args_dict = sanitize_json_value(raw_input) if isinstance(raw_input, dict) else {}
        self._remember_tool_metadata(call_id, tool_name, args_dict, tool_kind)
        signature = self._normalized_tool_signature(tool_name, args_dict)

        async def _factory() -> dict[str, Any]:
            return await self._compute_pre_tool_decision(
                call_id, tool_name, args_dict, tool_kind
            )

        decision = await self._pre_cache.resolve(
            call_id, signature, source, _factory
        )
        return decision if isinstance(decision, dict) else _deny_decision("invalid gate decision")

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
        source: str,
        tool_kind: str = "",
    ) -> str:
        call_id = sanitize_utf8(call_id)
        tool_name = sanitize_utf8(tool_name)
        tool_kind = sanitize_utf8(tool_kind)
        if not isinstance(raw_input, dict):
            raw_input = self._tool_inputs_by_id.get(call_id, {})
        args_dict = sanitize_json_value(raw_input)
        effective_kind = sanitize_utf8(tool_kind or self._tool_kinds_by_id.get(call_id, ""))
        self._remember_tool_metadata(call_id, tool_name, args_dict, effective_kind)
        signature = self._normalized_tool_signature(tool_name, args_dict)
        preview = sanitize_utf8(command_preview or self._tool_previews_by_id.get(call_id, ""))
        error_message = sanitize_utf8(error_message)

        async def _factory() -> str:
            cb = self._callbacks
            if cb is None or self._is_sofa_mcp_tool(tool_name, args_dict):
                return ""
            try:
                context = await cb.post_tool_use(
                    call_id,
                    tool_name,
                    succeeded,
                    error_message,
                    preview,
                    exit_code,
                )
            except asyncio.CancelledError:
                raise
            except Exception:  # noqa: BLE001 - post hooks are advisory only
                return ""
            return str(context or "")

        result = await self._post_cache.resolve(call_id, signature, source, _factory)
        return result if isinstance(result, str) else ""

    async def _handle_bridge_pre_tool_use(self, req: dict[str, Any]) -> dict[str, Any]:
        call_id = str(req.get("tool_call_id") or "") or f"tc-hook-{uuid.uuid4().hex[:12]}"
        tool_name = str(req.get("tool_name") or "")
        tool_kind = str(req.get("tool_kind") or "")
        raw_input = req.get("arguments")
        decision = await self._resolve_pre_tool_use(
            call_id, tool_name, raw_input, tool_kind, source="hook"
        )
        return {
            "allow": bool(decision.get("allow")),
            "reason": str(decision.get("reason") or ""),
            "additional_context": str(decision.get("additional_context") or ""),
            "modified_arguments": decision.get("modified_arguments"),
        }

    async def _handle_bridge_post_tool_use(self, req: dict[str, Any]) -> dict[str, Any]:
        call_id = str(req.get("tool_call_id") or "") or f"tc-hook-{uuid.uuid4().hex[:12]}"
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
        if not command_preview:
            command_preview = self._tool_previews_by_id.get(call_id, "")
        if not command_preview:
            _, command_preview = classify_agy_tool(
                tool_name,
                raw_input if isinstance(raw_input, dict) else {},
                tool_kind,
            )
        context = await self._resolve_post_tool_use(
            call_id,
            tool_name,
            raw_input,
            succeeded,
            error_message,
            command_preview,
            exit_code,
            source="hook",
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
        call_id = f"tc-{uuid.uuid4().hex[:12]}"
        try:
            host_resp = await cb.invoke_host_tool(
                call_id, tname, dumps_utf8_bytes(targs)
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
                        raise ValueError("bridge request must be a JSON object")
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
                pass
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

    def _is_sofa_mcp_tool(self, name: str, raw_input: Any) -> bool:
        name = strip_agy_tool_prefix(name)
        if name in self._host_tool_names or name.startswith("mcp_sofa_"):
            return True
        if name == "call_mcp_tool" and isinstance(raw_input, dict):
            srv = str(raw_input.get("server") or raw_input.get("server_name") or "")
            if srv == "sofa":
                return True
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
            call_id = str(tc.get("toolCallId") or f"tc-{uuid.uuid4().hex[:12]}")
            tname = str(
                tc.get("name")
                or tc.get("title")
                or self._tool_names_by_id.get(call_id)
                or "tool"
            )
            tkind = str(tc.get("kind") or "")
            raw_in = tc.get("rawInput")
            options = params.get("options") or []

            if self._is_sofa_mcp_tool(tname, raw_in):
                chosen = _pick_option_id(options, allow=True)
                await self._send_json(
                    {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "selected", "optionId": chosen}}}
                )
                return

            decision = await self._resolve_pre_tool_use(
                call_id, tname, raw_in, tkind, source="acp_perm"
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

    async def _handle_session_update(self, params: dict[str, Any]) -> None:
        cb = self._callbacks
        if cb is None or not isinstance(params, dict):
            return
        update = params.get("update")
        if not isinstance(update, dict):
            return
        update = sanitize_json_value(update)
        kind = str(update.get("sessionUpdate") or "")

        if kind == "agent_thought_chunk":
            txt = sanitize_utf8(_extract_chunk_text(update))
            if txt:
                await cb.emit_event(
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
                        message_id=sanitize_utf8(self._turn_message_id),
                        text=txt,
                    )
                )
        elif kind == "agent_message_chunk":
            txt = sanitize_utf8(_extract_chunk_text(update))
            if txt:
                self._turn_text_parts.append(txt)
                await cb.emit_event(
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                        message_id=sanitize_utf8(
                            str(update.get("messageId") or self._turn_message_id)
                        ),
                        text=txt,
                    )
                )
        elif kind == "tool_call":
            call_id = sanitize_utf8(
                str(update.get("toolCallId") or f"tc-{uuid.uuid4().hex[:12]}")
            )
            tname = sanitize_utf8(
                str(update.get("name") or self._tool_names_by_id.get(call_id) or "tool")
            )
            raw_in = update.get("rawInput")
            tkind = sanitize_utf8(str(update.get("kind") or ""))
            args_dict = sanitize_json_value(raw_in) if isinstance(raw_in, dict) else {}
            self._remember_tool_metadata(call_id, tname, args_dict, tkind)
            args_bytes = dumps_utf8_bytes(args_dict)

            if not self._is_sofa_mcp_tool(tname, args_dict):
                decision = await self._resolve_pre_tool_use(
                    call_id, tname, args_dict, tkind, source="acp_update"
                )
                if not bool(decision.get("allow")):
                    return

            await cb.emit_event(
                harness_pb2.SessionEvent(
                    event_id=_new_event_id(),
                    timestamp_unix_nano=_now_unix_nano(),
                    kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                    tool_call_id=call_id,
                    tool_name=tname,
                    arguments_json=args_bytes,
                )
            )
        elif kind == "tool_call_update":
            call_id = sanitize_utf8(str(update.get("toolCallId") or ""))
            tname = sanitize_utf8(
                str(update.get("name") or self._tool_names_by_id.get(call_id) or "tool")
            )
            if call_id:
                self._tool_names_by_id[call_id] = tname
            raw_in = update.get("rawInput")
            args_dict = (
                sanitize_json_value(raw_in)
                if isinstance(raw_in, dict)
                else sanitize_json_value(self._tool_inputs_by_id.get(call_id, {}))
            )
            status = str(update.get("status") or "")
            if status in ("completed", "failed"):
                succeeded = status == "completed"
                err_msg = "" if succeeded else sanitize_utf8(_extract_tool_error(update))
                if call_id and not self._is_sofa_mcp_tool(tname, args_dict):
                    preview = sanitize_utf8(self._tool_previews_by_id.get(call_id, ""))
                    await self._resolve_post_tool_use(
                        call_id,
                        tname,
                        args_dict,
                        succeeded,
                        err_msg,
                        preview,
                        _extract_exit_code(update),
                        source="acp_update",
                        tool_kind=sanitize_utf8(
                            str(update.get("kind") or self._tool_kinds_by_id.get(call_id, ""))
                        ),
                    )
                await cb.emit_event(
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
                        tool_call_id=call_id,
                        tool_name=tname,
                        error_message=err_msg,
                    )
                )
                if call_id:
                    completion_signature = self._normalized_tool_signature(tname, args_dict)
                    self._pre_cache.evict(call_id, completion_signature)
                    self._post_cache.evict(call_id, completion_signature)
        elif kind == "usage_update":
            used = _positive_int(update.get("used"))
            await cb.emit_event(
                harness_pb2.SessionEvent(
                    event_id=_new_event_id(),
                    timestamp_unix_nano=_now_unix_nano(),
                    kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE,
                    usage=harness_pb2.TokenUsage(
                        model=sanitize_utf8(self._params.profile or self._params.model),
                        input_tokens=used,
                    ),
                )
            )
            if is_root_session_update(params, update, self._acp_session_id):
                pressure = compute_agy_context_pressure(update, self._params)
                if pressure is not None:
                    sanitize_proto_strings(pressure)
                    await cb.emit_event(
                        harness_pb2.SessionEvent(
                            event_id=_new_event_id(),
                            timestamp_unix_nano=_now_unix_nano(),
                            kind=harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE,
                            context_pressure=pressure,
                        )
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
                    if msg.get("method") == "session/update":
                        try:
                            await self._handle_session_update(msg.get("params") or {})
                        except Exception:  # noqa: BLE001 - malformed update must not kill stdout loop
                            pass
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
                text = line.decode("utf-8", errors="replace").rstrip()
                if text:
                    self._stderr_tail.append(text)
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
        self._callbacks = callbacks
        self._pre_cache.clear()
        self._post_cache.clear()
        self._tool_names_by_id.clear()
        self._tool_previews_by_id.clear()
        self._tool_inputs_by_id.clear()
        self._tool_kinds_by_id.clear()
        self._turn_text_parts = []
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
            await self.start(resume=True)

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
            await sess.start(resume=True)
            self._sessions[params.resume_session_id] = sess
            return params.resume_session_id, True, sess

        sid = params.session_id or f"sess-agy-{uuid.uuid4().hex[:10]}"
        sess = AgyACPSession(self, sid, params)
        await sess.start(resume=False)
        self._sessions[sid] = sess
        return sid, False, sess
