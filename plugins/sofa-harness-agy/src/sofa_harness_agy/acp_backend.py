"""ACP v1 stdio client backend driving `agy acp` with loopback MCP host-tool bridging."""

from __future__ import annotations

import asyncio
import collections
import contextlib
import json
import os
import secrets
import shutil
import sys
import uuid
from pathlib import Path
from typing import Any

from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.backend import (
    AgentSession,
    SessionOpenParams,
    TurnCallbacks,
    TurnOutcome,
    _build_system_instructions_with_skills,
    _new_event_id,
    _now_unix_nano,
    _prepare_skills,
)

_MUTATING_TOOL_NAMES = frozenset(
    {
        "write_file",
        "edit_file",
        "create_file",
        "delete_file",
        "run_command",
        "bash",
        "sh",
        "generate_image",
    }
)
_MUTATING_TOOL_KINDS = frozenset({"edit", "delete", "move", "execute"})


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


def _pythonpath_for_bridge() -> str:
    pkg_src = str(Path(__file__).resolve().parent.parent)
    proto_src = str(Path(__file__).resolve().parent / "proto")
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

        self._rpc_seq = 0
        self._write_lock = asyncio.Lock()
        self._pending_rpcs: dict[int, asyncio.Future[dict[str, Any]]] = {}
        self._pending_perm_ids: list[int] = []
        self._acp_session_id = ""
        self._agent_caps: dict[str, Any] = {}

        self._callbacks: TurnCallbacks | None = None
        self._seen_pre_tool_ids: set[str] = set()
        self._tool_names_by_id: dict[str, str] = {}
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

        cwd = self._params.working_directory or os.getcwd()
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

    async def _start_host_tool_bridge(self) -> None:
        if not self._host_tool_specs:
            return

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

        async def _handle_bridge(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
            try:
                line = await reader.readline()
                if not line:
                    return
                req = json.loads(line.decode("utf-8"))
                if req.get("token") != self._bridge_token:
                    resp = {"is_error": True, "text": "unauthorized bridge token"}
                elif req.get("op") == "list":
                    resp = {"tools": tools_manifest}
                elif req.get("op") == "call":
                    cb = self._callbacks
                    tname = str(req.get("name") or "")
                    targs = req.get("arguments")
                    if not isinstance(targs, dict):
                        targs = {}
                    if cb is None:
                        resp = {"is_error": True, "text": f"no active turn for host tool {tname}"}
                    else:
                        call_id = f"tc-{uuid.uuid4().hex[:12]}"
                        host_resp = await cb.invoke_host_tool(
                            call_id, tname, json.dumps(targs).encode("utf-8")
                        )
                        is_err = host_resp.result_type == harness_pb2.HOST_TOOL_RESULT_TYPE_FAILURE
                        text = (
                            (host_resp.handler_error or host_resp.text_result_for_llm)
                            if is_err
                            else host_resp.text_result_for_llm
                        )
                        resp = {"is_error": is_err, "text": text or ""}
                else:
                    resp = {"is_error": True, "text": f"unknown bridge op: {req.get('op')}"}
                writer.write((json.dumps(resp) + "\n").encode("utf-8"))
                await writer.drain()
            except Exception as exc:  # noqa: BLE001 - isolate per-connection bridge faults
                try:
                    writer.write((json.dumps({"is_error": True, "text": str(exc)}) + "\n").encode("utf-8"))
                    await writer.drain()
                except (OSError, RuntimeError):
                    pass
            finally:
                try:
                    writer.close()
                except (OSError, RuntimeError):
                    pass

        self._bridge_server = await asyncio.start_server(_handle_bridge, host="127.0.0.1", port=0)
        self._bridge_port = self._bridge_server.sockets[0].getsockname()[1]

    async def _send_json(self, payload: dict[str, Any]) -> None:
        if self._proc is None or self._proc.stdin is None:
            raise RuntimeError("agy acp process is not running")
        data = (json.dumps(payload, separators=(",", ":")) + "\n").encode("utf-8")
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
            tname = str(tc.get("name") or tc.get("title") or "tool")
            tkind = str(tc.get("kind") or "")
            raw_in = tc.get("rawInput")
            options = params.get("options") or []

            self._tool_names_by_id[call_id] = tname

            if self._is_sofa_mcp_tool(tname, raw_in):
                chosen = _pick_option_id(options, allow=True)
                await self._send_json(
                    {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "selected", "optionId": chosen}}}
                )
                return

            if self._params.permission_mode == "read_only" and (
                tname in _MUTATING_TOOL_NAMES or tkind in _MUTATING_TOOL_KINDS
            ):
                chosen = _pick_option_id(options, allow=False)
                await self._send_json(
                    {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "selected", "optionId": chosen}}}
                )
                return

            if self._is_forbidden_by_tool_filters(tname):
                chosen = _pick_option_id(options, allow=False)
                await self._send_json(
                    {"jsonrpc": "2.0", "id": rid, "result": {"outcome": {"outcome": "selected", "optionId": chosen}}}
                )
                return

            allow = True
            cb = self._callbacks
            if cb is not None and call_id not in self._seen_pre_tool_ids:
                self._seen_pre_tool_ids.add(call_id)
                args_bytes = json.dumps(raw_in if isinstance(raw_in, dict) else {}).encode("utf-8")
                decision = await cb.pre_tool_use(call_id, tname, args_bytes)
                allow = bool(decision.allow)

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
        if cb is None:
            return
        update = params.get("update") or {}
        kind = str(update.get("sessionUpdate") or "")

        if kind == "agent_thought_chunk":
            txt = _extract_chunk_text(update)
            if txt:
                await cb.emit_event(
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
                        message_id=self._turn_message_id,
                        text=txt,
                    )
                )
        elif kind == "agent_message_chunk":
            txt = _extract_chunk_text(update)
            if txt:
                self._turn_text_parts.append(txt)
                await cb.emit_event(
                    harness_pb2.SessionEvent(
                        event_id=_new_event_id(),
                        timestamp_unix_nano=_now_unix_nano(),
                        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                        message_id=str(update.get("messageId") or self._turn_message_id),
                        text=txt,
                    )
                )
        elif kind == "tool_call":
            call_id = str(update.get("toolCallId") or f"tc-{uuid.uuid4().hex[:12]}")
            tname = str(update.get("name") or self._tool_names_by_id.get(call_id) or "tool")
            self._tool_names_by_id[call_id] = tname
            raw_in = update.get("rawInput")
            args_bytes = json.dumps(raw_in if isinstance(raw_in, dict) else {}).encode("utf-8")

            if not self._is_sofa_mcp_tool(tname, raw_in) and call_id not in self._seen_pre_tool_ids:
                self._seen_pre_tool_ids.add(call_id)
                decision = await cb.pre_tool_use(call_id, tname, args_bytes)
                if not decision.allow:
                    await self.abort_turn()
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
            call_id = str(update.get("toolCallId") or "")
            tname = str(update.get("name") or self._tool_names_by_id.get(call_id) or "tool")
            if call_id:
                self._tool_names_by_id[call_id] = tname
            status = str(update.get("status") or "")
            if status in ("completed", "failed"):
                succeeded = status == "completed"
                err_msg = "" if succeeded else _extract_tool_error(update)
                if not self._is_sofa_mcp_tool(tname, update.get("rawInput")):
                    await cb.post_tool_use(call_id, tname, succeeded, err_msg)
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
        elif kind == "usage_update":
            used = int(update.get("used") or 0)
            await cb.emit_event(
                harness_pb2.SessionEvent(
                    event_id=_new_event_id(),
                    timestamp_unix_nano=_now_unix_nano(),
                    kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE,
                    usage=harness_pb2.TokenUsage(
                        model=self._params.profile or self._params.model,
                        input_tokens=used,
                    ),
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
                    msg = json.loads(text)
                except json.JSONDecodeError:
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
                        await self._handle_session_update(msg.get("params") or {})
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
        self._seen_pre_tool_ids.clear()
        self._turn_text_parts = []
        self._turn_message_id = f"msg-{turn_id}"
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
                assistant_message_id=self._turn_message_id,
                final_content="".join(self._turn_text_parts),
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
