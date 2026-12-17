"""TDD tests for fail-closed, always-exit-zero hook_bridge script."""

from __future__ import annotations

import asyncio
import json
import os
import socket
import sys
from pathlib import Path
from typing import Any

import pytest

_HOOK_BRIDGE_PATH = (
    Path(__file__).resolve().parents[1] / "src" / "sofa_harness_agy" / "hook_bridge.py"
)


async def _run_hook(stdin_text: str, env_overrides: dict[str, str]) -> tuple[int, str, str]:
    env = dict(os.environ)
    for key in (
        "SOFA_MCP_BRIDGE_PORT",
        "SOFA_HOOK_BRIDGE_PORT",
        "SOFA_MCP_BRIDGE_TOKEN",
        "SOFA_HOOK_BRIDGE_TOKEN",
        "SOFA_HOST_TOOL_NAMES",
        "SOFA_HOOK_BRIDGE_TIMEOUT",
    ):
        env.pop(key, None)
    env.update(env_overrides)
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        str(_HOOK_BRIDGE_PATH),
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        env=env,
    )
    out, err = await asyncio.wait_for(
        proc.communicate(stdin_text.encode("utf-8")),
        timeout=10.0,
    )
    assert proc.returncode is not None
    return proc.returncode, out.decode("utf-8"), err.decode("utf-8")


async def _one_shot_bridge(
    response: dict[str, Any],
) -> tuple[asyncio.AbstractServer, int, list[dict[str, Any]]]:
    received: list[dict[str, Any]] = []

    async def _handle(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            line = await reader.readline()
            if line:
                received.append(json.loads(line.decode("utf-8")))
                writer.write((json.dumps(response) + "\n").encode("utf-8"))
                await writer.drain()
        finally:
            writer.close()
            try:
                await writer.wait_closed()
            except OSError:
                pass

    server = await asyncio.start_server(_handle, "127.0.0.1", 0)
    port = server.sockets[0].getsockname()[1]
    return server, port, received


def _closed_port() -> int:
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])
    finally:
        sock.close()


def _pre_payload(tool_name: str = "read_file", tool_id: str = "tc-1") -> str:
    return json.dumps(
        {
            "hookEventName": "PreToolUse",
            "conversationId": "conv-1",
            "toolCall": {
                "id": tool_id,
                "name": tool_name,
                "args": {"Path": "README.md"},
            },
        }
    )


async def test_hook_bridge_always_exits_zero_and_fails_closed_on_socket_error() -> None:
    # 1. Invalid stdin JSON -> exit 0 + fail-closed deny JSON.
    rc, out, _ = await _run_hook("{not valid json", {"SOFA_HOOK_BRIDGE_PORT": str(_closed_port())})
    assert rc == 0
    data = json.loads(out)
    assert data["decision"] == "deny"
    assert "fail-closed" in data["reason"]

    # 2. Closed control port -> exit 0 + fail-closed deny JSON.
    rc, out, _ = await _run_hook(
        _pre_payload(),
        {
            "SOFA_HOOK_BRIDGE_PORT": str(_closed_port()),
            "SOFA_MCP_BRIDGE_TOKEN": "tok",
            "SOFA_HOOK_BRIDGE_TIMEOUT": "0.5",
        },
    )
    assert rc == 0
    data = json.loads(out)
    assert data["decision"] == "deny"
    assert data["reason"]

    # 3. Host returns allow=False -> exit 0 + exact deny reason.
    server, port, received = await _one_shot_bridge({"allow": False, "reason": "blocked by sofa gate"})
    try:
        rc, out, _ = await _run_hook(
            _pre_payload(),
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
                "SOFA_HOOK_BRIDGE_TIMEOUT": "2",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data == {"decision": "deny", "reason": "blocked by sofa gate"}
    assert received
    assert received[0]["op"] == "pre_tool_use"
    assert received[0]["token"] == "tok"
    assert received[0]["tool_call_id"] == "tc-1"


async def test_hook_bridge_allow_deny_host_tool_bypass_and_strict_post_tool_output() -> None:
    # 1. Allowed PreToolUse emits strict allow only (additionalContext is dropped by agy).
    server, port, _ = await _one_shot_bridge(
        {
            "allow": True,
            "reason": "",
            "additional_context": "read-only quota low",
            "modified_arguments": {"Path": "safe.md"},
        }
    )
    try:
        rc, out, _ = await _run_hook(
            _pre_payload(),
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data == {"decision": "allow"}

    # 2. Host tools bypass the bridge entirely even when the port is closed.
    for tool_name in ("mcp_sofa_sofa_checkpoint", "sofa_checkpoint"):
        rc, out, _ = await _run_hook(
            _pre_payload(tool_name=tool_name),
            {"SOFA_HOOK_BRIDGE_PORT": str(_closed_port())},
        )
        assert rc == 0
        assert json.loads(out) == {"decision": "allow"}

    # 3. Custom host tool name via SOFA_HOST_TOOL_NAMES also bypasses.
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="custom_host_tool"),
        {
            "SOFA_HOOK_BRIDGE_PORT": str(_closed_port()),
            "SOFA_HOST_TOOL_NAMES": "custom_host_tool,another",
        },
    )
    assert rc == 0
    assert json.loads(out) == {"decision": "allow"}

    # 4. PostToolUse strictly emits {} and never erases tool output or adds illegal fields.
    server, port, received = await _one_shot_bridge({"additional_context": "Budget 10/35"})
    try:
        payload = json.dumps(
            {
                "hookEventName": "PostToolUse",
                "toolCall": {
                    "id": "tc-post-1",
                    "name": "read_file",
                    "args": {"Path": "a.go"},
                },
                "result": "package main\n",
                "error": "",
            }
        )
        rc, out, _ = await _run_hook(
            payload,
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data == {}
    assert received[0]["op"] == "post_tool_use"
    assert received[0]["tool_call_id"] == "tc-post-1"

    # 5. PostToolUse without additional context still strictly emits {}.
    server, port, _ = await _one_shot_bridge({"additional_context": ""})
    try:
        rc, out, _ = await _run_hook(
            payload,
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data == {}


async def test_hook_bridge_post_tool_use_strict_empty_on_all_paths() -> None:
    payload = json.dumps(
        {
            "hookEventName": "PostToolUse",
            "toolCall": {"id": "tc-post-err", "name": "run_command", "args": {"CommandLine": "ls"}},
            "result": "ok",
        }
    )

    # 1. Bridge error -> exit 0 and strict {} (no illegal decision/additionalContext).
    rc, out, _ = await _run_hook(
        payload,
        {
            "SOFA_HOOK_BRIDGE_PORT": str(_closed_port()),
            "SOFA_MCP_BRIDGE_TOKEN": "tok",
            "SOFA_HOOK_BRIDGE_TIMEOUT": "0.5",
        },
    )
    assert rc == 0
    assert json.loads(out) == {}

    # 2. Host-tool short-circuit on PostToolUse -> strict {}.
    host_payload = json.dumps(
        {
            "hookEventName": "PostToolUse",
            "toolCall": {"id": "tc-host-post", "name": "mcp_sofa_sofa_checkpoint", "args": {}},
            "result": "done",
        }
    )
    rc, out, _ = await _run_hook(
        host_payload,
        {"SOFA_HOOK_BRIDGE_PORT": str(_closed_port())},
    )
    assert rc == 0
    assert json.loads(out) == {}

    # 3. Bridge success with context still returns strict {}.
    server, port, _ = await _one_shot_bridge({"additional_context": "must be ignored"})
    try:
        rc, out, _ = await _run_hook(
            payload,
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    assert json.loads(out) == {}


async def test_hook_bridge_timeout_exits_zero_and_fails_closed() -> None:
    async def _hanging(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            await reader.readline()
            await asyncio.sleep(2.0)
        finally:
            writer.close()

    server = await asyncio.start_server(_hanging, "127.0.0.1", 0)
    port = server.sockets[0].getsockname()[1]
    try:
        rc, out, _ = await _run_hook(
            _pre_payload(),
            {
                "SOFA_HOOK_BRIDGE_PORT": str(port),
                "SOFA_MCP_BRIDGE_TOKEN": "tok",
                "SOFA_HOOK_BRIDGE_TIMEOUT": "0.2",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data["decision"] == "deny"
    assert data["reason"]
