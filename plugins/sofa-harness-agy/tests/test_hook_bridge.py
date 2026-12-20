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


async def _run_hook(
    stdin_text: str, env_overrides: dict[str, str], *extra_args: str
) -> tuple[int, str, str]:
    env = dict(os.environ)
    for key in (
        "NIB_AGY_BRIDGE_PORT",
        "NIB_AGY_BRIDGE_TOKEN",
        "NIB_AGY_HOOK_BRIDGE_PORT",
        "NIB_AGY_HOOK_BRIDGE_TOKEN",
        "NIB_HOST_TOOL_NAMES",
        "NIB_HOST_TOOL_NAMESPACE",
        "NIB_EXTERNAL_MCP_SERVERS",
        "NIB_AGY_BRIDGE_TIMEOUT",
    ):
        env.pop(key, None)
    env.update(env_overrides)
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        str(_HOOK_BRIDGE_PATH),
        *extra_args,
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
    rc, out, _ = await _run_hook("{not valid json", {"NIB_AGY_BRIDGE_PORT": str(_closed_port())})
    assert rc == 0
    data = json.loads(out)
    assert data["decision"] == "deny"
    assert "fail-closed" in data["reason"]

    # 2. Closed control port -> exit 0 + fail-closed deny JSON.
    rc, out, _ = await _run_hook(
        _pre_payload(),
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TOKEN": "tok",
            "NIB_AGY_BRIDGE_TIMEOUT": "0.5",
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
                "NIB_AGY_BRIDGE_PORT": str(port),
                "NIB_AGY_BRIDGE_TOKEN": "tok",
                "NIB_AGY_BRIDGE_TIMEOUT": "2",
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
                "NIB_AGY_BRIDGE_PORT": str(port),
                "NIB_AGY_BRIDGE_TOKEN": "tok",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data == {"decision": "allow"}

    # 2. Qualified advertised host tools bypass the bridge; a bare prefix does not.
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="mcp_nib_host_sofa_checkpoint"),
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_HOST_TOOL_NAMES": "sofa_checkpoint",
        },
    )
    assert rc == 0
    assert json.loads(out) == {"decision": "allow"}
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="nib_host_sofa_checkpoint"),
        {"NIB_AGY_BRIDGE_PORT": str(_closed_port()), "NIB_AGY_BRIDGE_TIMEOUT": "0.2"},
    )
    assert rc == 0
    assert json.loads(out)["decision"] == "deny"

    # 3. Custom host tool name via NIB_HOST_TOOL_NAMES also bypasses.
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="custom_host_tool"),
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_HOST_TOOL_NAMES": "custom_host_tool,another",
        },
    )
    assert rc == 0
    assert json.loads(out) == {"decision": "allow"}

    # QC-002: an external MCP server whose name begins with the host namespace
    # must not be treated as host-owned from the single-underscore prefix alone.
    audit_collision_env = {
        "NIB_HOST_TOOL_NAMESPACE": "audit",
        "NIB_HOST_TOOL_NAMES": "report",
        "NIB_EXTERNAL_MCP_SERVERS": "audit_docs",
        "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
        "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
    }
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="mcp_audit_docs_list_entries"), audit_collision_env
    )
    assert rc == 0
    assert json.loads(out)["decision"] == "deny"
    audit_without_external_env = {
        "NIB_HOST_TOOL_NAMESPACE": "audit",
        "NIB_HOST_TOOL_NAMES": "report",
        "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
        "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
    }
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="mcp_audit_docs_list_entries"), audit_without_external_env
    )
    assert rc == 0
    assert json.loads(out)["decision"] == "deny"
    # An advertised host tool under the same namespace still bypasses.
    audit_host_env = dict(audit_collision_env)
    rc, out, _ = await _run_hook(_pre_payload(tool_name="mcp_audit_report"), audit_host_env)
    assert rc == 0
    assert json.loads(out) == {"decision": "allow"}
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="mcp__audit__report"), audit_host_env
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
                "NIB_AGY_BRIDGE_PORT": str(port),
                "NIB_AGY_BRIDGE_TOKEN": "tok",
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
                "NIB_AGY_BRIDGE_PORT": str(port),
                "NIB_AGY_BRIDGE_TOKEN": "tok",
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
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TOKEN": "tok",
            "NIB_AGY_BRIDGE_TIMEOUT": "0.5",
        },
    )
    assert rc == 0
    assert json.loads(out) == {}

    # 2. Host-tool short-circuit on PostToolUse -> strict {}.
    host_payload = json.dumps(
        {
            "hookEventName": "PostToolUse",
            "toolCall": {"id": "tc-host-post", "name": "mcp_nib_host_sofa_checkpoint", "args": {}},
            "result": "done",
        }
    )
    rc, out, _ = await _run_hook(
        host_payload,
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_HOST_TOOL_NAMES": "sofa_checkpoint",
        },
    )
    assert rc == 0
    assert json.loads(out) == {}

    # 3. Bridge success with context still returns strict {}.
    server, port, _ = await _one_shot_bridge({"additional_context": "must be ignored"})
    try:
        rc, out, _ = await _run_hook(
            payload,
            {
                "NIB_AGY_BRIDGE_PORT": str(port),
                "NIB_AGY_BRIDGE_TOKEN": "tok",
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
                "NIB_AGY_BRIDGE_PORT": str(port),
                "NIB_AGY_BRIDGE_TOKEN": "tok",
                "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
            },
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0
    data = json.loads(out)
    assert data["decision"] == "deny"
    assert data["reason"]

async def test_hook_bridge_write_namespace_collision_and_oversize_post_phase() -> None:
    # QC-003: host_tool_namespace="write" must not swallow builtin write_file.
    collision_env = {
        "NIB_HOST_TOOL_NAMESPACE": "write",
        "NIB_HOST_TOOL_NAMES": "custom_host",
        "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
        "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
    }
    rc, out, _ = await _run_hook(_pre_payload(tool_name="write_file"), collision_env)
    assert rc == 0
    assert json.loads(out)["decision"] == "deny"
    rc, out, _ = await _run_hook(
        _pre_payload(tool_name="mcp__write__custom_host"), collision_env
    )
    assert rc == 0
    assert json.loads(out) == {"decision": "allow"}

    # QC-007: >4 MiB valid PostToolUse with explicit post phase returns strict {}.
    big_post = json.dumps(
        {
            "hookEventName": "PostToolUse",
            "toolCall": {"id": "tc-big", "name": "read_file", "args": {}},
            "result": "x" * (4 * 1024 * 1024 + 4096),
            "error": "",
        }
    )
    rc, out, err = await _run_hook(
        big_post,
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
        },
        "post",
    )
    assert rc == 0, err
    assert out.strip() == "{}"
    assert json.loads(out) == {}


async def test_hook_bridge_explicit_post_phase_dispatches_without_event_marker() -> None:
    """QC-004: explicit managed post phase dispatches even without hookEventName/result."""
    server, port, received = await _one_shot_bridge({"additional_context": "ok"})
    try:
        payload = json.dumps(
            {
                "toolCall": {"id": "tc-phase", "name": "read_file", "args": {"Path": "a.go"}},
                "toolResponse": {"output": "done"},
            }
        )
        rc, out, err = await _run_hook(
            payload,
            {"NIB_AGY_BRIDGE_PORT": str(port), "NIB_AGY_BRIDGE_TOKEN": "tok"},
            "post",
        )
    finally:
        server.close()
        await server.wait_closed()
    assert rc == 0, err
    assert json.loads(out) == {}
    assert len(received) == 1
    assert received[0]["op"] == "post_tool_use"
    assert received[0]["tool_call_id"] == "tc-phase"
