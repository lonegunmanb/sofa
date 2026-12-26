"""Fail-closed, always-exit-0 hook bridge for Antigravity hooks.json.

Antigravity treats any non-zero exit code, uncaught exception, or invalid JSON
from a user hook as an execution failure and fails open (allows the tool). This
module therefore wraps the whole dispatch in ``except BaseException`` and always
exits with code 0, emitting an explicit deny JSON on any internal failure.
"""

from __future__ import annotations

import json
import os
import socket
import sys
from typing import Any

try:
    from .utf8_guard import sanitize_json_value
except ImportError:
    try:
        from sofa_harness_agy.utf8_guard import sanitize_json_value
    except ImportError:
        from utf8_guard import sanitize_json_value

_MAX_STDIN_BYTES = 4 * 1024 * 1024
_MAX_RESPONSE_BYTES = 4 * 1024 * 1024
_DEFAULT_TIMEOUT_SECONDS = 10.0


def _first_str(*values: Any) -> str:
    for value in values:
        if isinstance(value, str) and value.strip():
            return value.strip()
    return ""


def _extract_event(payload: dict[str, Any]) -> str:
    raw = _first_str(
        payload.get("hookEventName"),
        payload.get("hook_event_name"),
        payload.get("event"),
        payload.get("event_name"),
        os.environ.get("NIB_HOOK_EVENT", ""),
    ).lower()
    if raw in ("pretooluse", "pre_tool_use", "beforetool", "before_tool"):
        return "pre_tool_use"
    if raw in (
        "posttooluse",
        "post_tool_use",
        "aftertool",
        "after_tool",
        "posttoolusefailure",
    ):
        return "post_tool_use"
    if payload.get("result") is not None or payload.get("error"):
        return "post_tool_use"
    return "pre_tool_use"


def _extract_tool_call(payload: dict[str, Any]) -> dict[str, Any]:
    tool_call = payload.get("toolCall")
    if not isinstance(tool_call, dict):
        nested = payload.get("tool_call")
        tool_call = nested if isinstance(nested, dict) else {}

    call_id = _first_str(
        tool_call.get("id"),
        tool_call.get("toolCallId"),
        tool_call.get("tool_call_id"),
        payload.get("toolCallId"),
        payload.get("tool_call_id"),
        payload.get("tool_use_id"),
        payload.get("call_id"),
    )
    name = _first_str(
        tool_call.get("name"),
        payload.get("tool_name"),
        payload.get("toolName"),
        payload.get("name"),
    )
    args = tool_call.get("args")
    if args is None:
        args = tool_call.get("arguments")
    if args is None:
        args = payload.get("tool_input")
    if args is None:
        args = payload.get("toolInput")
    if args is None:
        args = payload.get("arguments")
    kind = _first_str(
        tool_call.get("kind"),
        payload.get("tool_kind"),
        payload.get("toolKind"),
        payload.get("kind"),
    )
    return {
        "id": call_id,
        "name": name,
        "args": args if isinstance(args, dict) else {},
        "kind": kind,
    }


def _extract_exit_code(payload: dict[str, Any]) -> int | None:
    for source in (
        payload,
        payload.get("toolResponse"),
        payload.get("tool_response"),
        payload.get("result"),
    ):
        if not isinstance(source, dict):
            continue
        for key in ("exitCode", "exit_code"):
            value = source.get(key)
            if isinstance(value, int) and not isinstance(value, bool):
                return value
    return None


def _host_tool_namespace() -> str:
    raw = _first_str(os.environ.get("NIB_HOST_TOOL_NAMESPACE"), "nib_host")
    return raw or "nib_host"


def _csv_env(name: str) -> set[str]:
    raw = os.environ.get(name, "")
    return {part.strip() for part in raw.split(",") if part.strip()}


def _is_external_mcp_tool(name: str, external_servers: set[str]) -> bool:
    for server in external_servers:
        if name.startswith((f"mcp_{server}_", f"mcp__{server}__")):
            return True
    return False


def _is_host_tool(name: str, args: dict[str, Any]) -> bool:
    name = name.strip()
    while name.lower().startswith("default_api:"):
        name = name[len("default_api:") :].strip()
    if not name:
        return False
    configured = _csv_env("NIB_HOST_TOOL_NAMES")
    if name in configured:
        return True
    namespace = _host_tool_namespace()
    external = _csv_env("NIB_EXTERNAL_MCP_SERVERS")
    if _is_external_mcp_tool(name, external):
        return False
    if name == "call_mcp_tool":
        server = _first_str(args.get("server"), args.get("server_name"), args.get("serverName"), args.get("ServerName"))
        return server == namespace and server not in external
    for prefix in (f"mcp__{namespace}__", f"mcp_{namespace}_"):
        if name.startswith(prefix):
            return name[len(prefix) :] in configured
    return False


def _bridge_endpoint() -> tuple[int, str, float]:
    raw_port = _first_str(
        os.environ.get("NIB_AGY_BRIDGE_PORT"),
        os.environ.get("NIB_AGY_HOOK_BRIDGE_PORT"),
    )
    if not raw_port:
        raise RuntimeError("missing NIB_AGY_BRIDGE_PORT")
    token = _first_str(
        os.environ.get("NIB_AGY_BRIDGE_TOKEN"),
        os.environ.get("NIB_AGY_HOOK_BRIDGE_TOKEN"),
    )
    if not token:
        raise RuntimeError("missing NIB_AGY_BRIDGE_TOKEN")
    raw_timeout = _first_str(os.environ.get("NIB_AGY_BRIDGE_TIMEOUT"))
    timeout = float(raw_timeout) if raw_timeout else _DEFAULT_TIMEOUT_SECONDS
    return int(raw_port), token, timeout


def _bridge_rpc(payload: dict[str, Any]) -> dict[str, Any]:
    port, token, timeout = _bridge_endpoint()
    request = dict(payload)
    request["token"] = token
    raw = (json.dumps(sanitize_json_value(request), separators=(",", ":")) + "\n").encode(
        "utf-8"
    )
    with socket.create_connection(("127.0.0.1", port), timeout=timeout) as sock:
        sock.settimeout(timeout)
        sock.sendall(raw)
        buf = bytearray()
        while True:
            chunk = sock.recv(65536)
            if not chunk:
                break
            buf.extend(chunk)
            if len(buf) > _MAX_RESPONSE_BYTES:
                raise RuntimeError("hook bridge response exceeds 4 MiB limit")
            if b"\n" in chunk:
                break
    line = bytes(buf).split(b"\n", 1)[0]
    if not line:
        raise RuntimeError("empty response from host hook bridge")
    response = json.loads(line.decode("utf-8", errors="replace"))
    if not isinstance(response, dict):
        raise TypeError("invalid response from host hook bridge")
    return response


def _dispatch_post_tool_use(payload: dict[str, Any], tool: dict[str, Any]) -> dict[str, Any]:
    error = _first_str(payload.get("error"), payload.get("error_message"))
    succeeded = not bool(error) and payload.get("succeeded", True) is not False
    exit_code = _extract_exit_code(payload)
    try:
        _bridge_rpc(
            {
                "op": "post_tool_use",
                "tool_call_id": tool["id"],
                "tool_name": tool["name"],
                "tool_kind": tool["kind"],
                "arguments": tool["args"],
                "succeeded": succeeded,
                "error_message": error,
                "command_preview": _first_str(payload.get("command_preview")),
                "exit_code": exit_code,
                "has_exit_code": exit_code is not None,
            }
        )
    except BaseException:  # noqa: BLE001 - post-tool hooks are advisory; never break protojson
        return {}
    return {}


def _dispatch_pre_tool_use(tool: dict[str, Any]) -> dict[str, Any]:
    response = _bridge_rpc(
        {
            "op": "pre_tool_use",
            "tool_call_id": tool["id"],
            "tool_name": tool["name"],
            "tool_kind": tool["kind"],
            "arguments": tool["args"],
        }
    )
    if response.get("allow") is not True:
        reason = _first_str(
            response.get("reason"),
            response.get("deny_reason"),
        ) or "blocked by host gate"
        return {"decision": "deny", "reason": reason}
    return {"decision": "allow"}


def _dispatch_hook(payload: dict[str, Any], event: str | None = None) -> dict[str, Any]:
    event = event or _extract_event(payload)
    tool = _extract_tool_call(payload)
    if _is_host_tool(tool["name"], tool["args"]):
        if event == "post_tool_use":
            return {}
        return {"decision": "allow"}
    if event == "post_tool_use":
        return _dispatch_post_tool_use(payload, tool)
    return _dispatch_pre_tool_use(tool)


def _cli_hook_phase() -> str:
    for arg in sys.argv[1:]:
        value = str(arg).strip().lower()
        if value in ("pre", "pre_tool_use", "PreToolUse".lower()):
            return "pre_tool_use"
        if value in ("post", "post_tool_use", "PostToolUse".lower()):
            return "post_tool_use"
        if value.startswith("--phase="):
            phase = value.split("=", 1)[1]
            if phase in ("pre", "pre_tool_use"):
                return "pre_tool_use"
            if phase in ("post", "post_tool_use"):
                return "post_tool_use"
    return ""


def main() -> None:
    decision_obj: dict[str, Any] = {}
    explicit_phase = _cli_hook_phase()
    is_post_tool_use = explicit_phase == "post_tool_use"
    try:
        raw = sys.stdin.buffer.read(_MAX_STDIN_BYTES)
        payload = json.loads(raw.decode("utf-8", errors="replace")) if raw.strip() else {}
        if not isinstance(payload, dict):
            raise TypeError("hook payload must be a JSON object")
        if explicit_phase:
            event = explicit_phase
        else:
            event = _extract_event(payload)
        is_post_tool_use = event == "post_tool_use"
        decision_obj = _dispatch_hook(payload, event)
    except BaseException as exc:  # noqa: BLE001 - NEVER exit non-zero or agy fails open!
        if is_post_tool_use:
            decision_obj = {}
        else:
            decision_obj = {
                "decision": "deny",
                "reason": f"hook bridge internal error (fail-closed): {exc}",
            }
    try:
        clean_obj = sanitize_json_value(decision_obj)
        encoded = json.dumps(clean_obj, ensure_ascii=True).encode("ascii") + b"\n"
        sys.stdout.buffer.write(encoded)
        sys.stdout.buffer.flush()
    except BaseException:  # noqa: BLE001 - fail closed even if serialization/stdout fails
        fallback = {} if is_post_tool_use else {
            "decision": "deny",
            "reason": "hook bridge serialization error (fail-closed)",
        }
        sys.stdout.buffer.write((json.dumps(fallback) + "\n").encode("ascii"))
        sys.stdout.buffer.flush()
    finally:
        sys.exit(0)


if __name__ == "__main__":
    main()
