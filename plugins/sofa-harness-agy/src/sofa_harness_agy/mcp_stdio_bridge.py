"""Minimal stdlib MCP (2024-11-05) stdio bridge forwarding host tools to AgyACPSession."""

from __future__ import annotations

import argparse
import json
import os
import socket
import sys
from typing import Any, BinaryIO

try:
    from .utf8_guard import sanitize_json_value
except ImportError:
    try:
        from sofa_harness_agy.utf8_guard import sanitize_json_value
    except ImportError:
        from utf8_guard import sanitize_json_value


def _bridge_rpc(port: int, payload: dict[str, Any]) -> dict[str, Any]:
    raw = (json.dumps(sanitize_json_value(payload)) + "\n").encode("utf-8")
    with socket.create_connection(("127.0.0.1", port), timeout=300.0) as sock:
        sock.sendall(raw)
        buf = bytearray()
        while True:
            chunk = sock.recv(65536)
            if not chunk:
                break
            buf.extend(chunk)
            if b"\n" in chunk:
                break
    line = bytes(buf).split(b"\n", 1)[0]
    if not line:
        raise RuntimeError("empty response from host-tool bridge")
    return sanitize_json_value(json.loads(line.decode("utf-8", errors="replace")))


def _read_mcp_message(stdin: BinaryIO) -> tuple[dict[str, Any] | None, str]:
    """Read either newline-delimited JSON-RPC or Content-Length framed JSON-RPC."""
    while True:
        first_line = stdin.readline()
        if not first_line:
            return None, "ndjson"
        stripped = first_line.strip()
        if not stripped:
            continue
        if stripped.lower().startswith(b"content-length:"):
            length = int(stripped.split(b":", 1)[1].strip())
            while True:
                hdr = stdin.readline()
                if not hdr or hdr in (b"\r\n", b"\n"):
                    break
            body = stdin.read(length)
            if not body:
                return None, "lsp"
            return sanitize_json_value(json.loads(body.decode("utf-8", errors="replace"))), "lsp"
        return sanitize_json_value(json.loads(stripped.decode("utf-8", errors="replace"))), "ndjson"


def _write_mcp_message(stdout: BinaryIO, obj: dict[str, Any], framing: str) -> None:
    raw = json.dumps(sanitize_json_value(obj), separators=(",", ":")).encode("utf-8")
    if framing == "lsp":
        header = f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii")
        stdout.write(header + raw)
    else:
        stdout.write(raw + b"\n")
    stdout.flush()


def main() -> int:
    parser = argparse.ArgumentParser(description="MCP stdio host-tool bridge")
    parser.add_argument("--port", type=int, required=True)
    args = parser.parse_args()

    token = os.environ.get("NIB_AGY_BRIDGE_TOKEN", os.environ.get("NIB_AGY_MCP_BRIDGE_TOKEN", ""))
    stdin = sys.stdin.buffer
    stdout = sys.stdout.buffer

    while True:
        try:
            msg, framing = _read_mcp_message(stdin)
        except (json.JSONDecodeError, UnicodeDecodeError, ValueError):
            continue
        if msg is None:
            return 0
        if not isinstance(msg, dict):
            continue

        method = msg.get("method", "")
        msg_id = msg.get("id")
        params = msg.get("params")
        if not isinstance(params, dict):
            params = {}

        # JSON-RPC notifications have no id and expect no response.
        if msg_id is None:
            continue

        try:
            if method == "initialize":
                req_ver = str(params.get("protocolVersion") or "2024-11-05")
                namespace = str(
                    os.environ.get("NIB_HOST_TOOL_NAMESPACE") or "nib_host"
                ).strip() or "nib_host"
                result: dict[str, Any] = {
                    "protocolVersion": req_ver,
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": namespace, "version": "0.1.0"},
                }
            elif method == "ping":
                result = {}
            elif method == "tools/list":
                resp = _bridge_rpc(args.port, {"op": "list", "token": token})
                result = {"tools": resp.get("tools", [])}
            elif method == "tools/call":
                tool_name = str(params.get("name") or "")
                arguments = params.get("arguments")
                if not isinstance(arguments, dict):
                    arguments = {}
                resp = _bridge_rpc(
                    args.port,
                    {
                        "op": "call",
                        "token": token,
                        "name": tool_name,
                        "arguments": arguments,
                    },
                )
                result = {
                    "content": [{"type": "text", "text": str(resp.get("text") or "")}],
                    "isError": bool(resp.get("is_error", False)),
                }
            else:
                _write_mcp_message(
                    stdout,
                    {
                        "jsonrpc": "2.0",
                        "id": msg_id,
                        "error": {"code": -32601, "message": f"method not found: {method}"},
                    },
                    framing,
                )
                continue

            _write_mcp_message(stdout, {"jsonrpc": "2.0", "id": msg_id, "result": result}, framing)
        except Exception as exc:  # noqa: BLE001 - keep the MCP stdio loop alive per request
            _write_mcp_message(
                stdout,
                {
                    "jsonrpc": "2.0",
                    "id": msg_id,
                    "error": {"code": -32000, "message": str(exc)},
                },
                framing,
            )


if __name__ == "__main__":
    raise SystemExit(main())
