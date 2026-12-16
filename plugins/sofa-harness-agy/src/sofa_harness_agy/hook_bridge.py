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
        os.environ.get("SOFA_HOOK_EVENT", ""),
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


def _extract_result_text(payload: dict[str, Any]) -> str:
    for key in ("result", "toolResult", "tool_result", "output"):
        value = payload.get(key)
        if isinstance(value, str):
            return value
    response = payload.get("tool_response")
    if response is None:
        response = payload.get("toolResponse")
    if isinstance(response, str):
        return response
    if isinstance(response, dict):
        for key in ("output", "stdout", "text", "result"):
            value = response.get(key)
            if isinstance(value, str):
                return value
    return ""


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


def _is_sofa_host_tool(name: str, args: dict[str, Any]) -> bool:
    if not name:
        return False
    configured = os.environ.get("SOFA_HOST_TOOL_NAMES", "")
    if name in {part.strip() for part in configured.split(",") if part.strip()}:
        return True
    if name.startswith("mcp_sofa_") or name.startswith("sofa_") or name == "sofa":
        return True
    if name == "call_mcp_tool":
        server = _first_str(args.get("server"), args.get("server_name"), args.get("serverName"))
        if server == "sofa":
            return True
    return False


def _bridge_endpoint() -> tuple[int, str, float]:
    raw_port = _first_str(
        os.environ.get("SOFA_HOOK_BRIDGE_PORT"),
        os.environ.get("SOFA_MCP_BRIDGE_PORT"),
    )
    if not raw_port:
        raise RuntimeError("missing SOFA_HOOK_BRIDGE_PORT / SOFA_MCP_BRIDGE_PORT")
    token = _first_str(
        os.environ.get("SOFA_MCP_BRIDGE_TOKEN"),
        os.environ.get("SOFA_HOOK_BRIDGE_TOKEN"),
    )
    if not token:
        raise RuntimeError("missing SOFA_MCP_BRIDGE_TOKEN / SOFA_HOOK_BRIDGE_TOKEN")
    raw_timeout = _first_str(os.environ.get("SOFA_HOOK_BRIDGE_TIMEOUT"))
    timeout = float(raw_timeout) if raw_timeout else _DEFAULT_TIMEOUT_SECONDS
    return int(raw_port), token, timeout


def _bridge_rpc(payload: dict[str, Any]) -> dict[str, Any]:
    port, token, timeout = _bridge_endpoint()
    request = dict(payload)
    request["token"] = token
    raw = (json.dumps(request, separators=(",", ":")) + "\n").encode("utf-8")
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
        raise RuntimeError("empty response from sofa hook bridge")
    response = json.loads(line.decode("utf-8"))
    if not isinstance(response, dict):
        raise RuntimeError("invalid response from sofa hook bridge")
    return response


def _append_context(result_text: str, additional: str) -> str:
    additional = additional.strip()
    if not additional:
        return result_text
    if not result_text:
        return additional
    return f"{result_text}\n\n{additional}"


def _dispatch_post_tool_use(payload: dict[str, Any], tool: dict[str, Any]) -> dict[str, Any]:
    error = _first_str(payload.get("error"), payload.get("error_message"))
    succeeded = not bool(error) and payload.get("succeeded", True) is not False
    exit_code = _extract_exit_code(payload)
    response = _bridge_rpc(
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
    additional = _first_str(
        response.get("additional_context"),
        response.get("additionalContext"),
    )
    out: dict[str, Any] = {"decision": "allow"}
    if additional:
        out["additionalContext"] = additional
        out["overwriteResult"] = _append_context(_extract_result_text(payload), additional)
    return out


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
        ) or "blocked by sofa gate"
        return {"decision": "deny", "reason": reason}
    out: dict[str, Any] = {"decision": "allow"}
    context = _first_str(
        response.get("additional_context"),
        response.get("additionalContext"),
    )
    if context:
        out["additionalContext"] = context
    modified = response.get("modified_arguments")
    if isinstance(modified, dict) and modified:
        out["overwrite"] = modified
    return out


def _dispatch_hook(payload: dict[str, Any]) -> dict[str, Any]:
    event = _extract_event(payload)
    tool = _extract_tool_call(payload)
    if _is_sofa_host_tool(tool["name"], tool["args"]):
        return {"decision": "allow"}
    if event == "post_tool_use":
        return _dispatch_post_tool_use(payload, tool)
    return _dispatch_pre_tool_use(tool)


def main() -> None:
    decision_obj: dict[str, Any]
    try:
        raw = sys.stdin.buffer.read(_MAX_STDIN_BYTES)
        payload = json.loads(raw.decode("utf-8")) if raw.strip() else {}
        if not isinstance(payload, dict):
            raise ValueError("hook payload must be a JSON object")
        decision_obj = _dispatch_hook(payload)
    except BaseException as exc:  # noqa: BLE001 - NEVER exit non-zero or agy fails open!
        decision_obj = {
            "decision": "deny",
            "reason": f"sofa hook bridge internal error (fail-closed): {exc}",
        }
    try:
        sys.stdout.write(json.dumps(decision_obj, ensure_ascii=False) + "\n")
        sys.stdout.flush()
    finally:
        sys.exit(0)


if __name__ == "__main__":
    main()
