"""Adversarial stateless-forwarder matrix for sofa-harness-agy (Slice 250).

Covers dynamic host-tool namespaces, dual-channel forwarding without caches,
fail-closed callback failures, host-mode isolation, capability manifest,
leading/idle flushes, and standalone/packaging imports.
"""

from __future__ import annotations

import asyncio
import importlib
import json
import os
import socket
import sys
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import pytest
from nib_harness_sdk import AsyncTurnForwarder, harness_pb2

from sofa_harness_agy import acp_backend, hook_bridge
from sofa_harness_agy.acp_backend import AgyACPBackend, AgyACPSession
from sofa_harness_agy.backend import SessionOpenParams, TurnOutcome
from sofa_harness_agy.servicer import AgentHarnessServicer, _ForwarderTurnCallbacks

_PACKAGE_ROOT = Path(__file__).resolve().parents[1]
_SRC_ROOT = _PACKAGE_ROOT / "src"
_SDK_ROOT = Path(importlib.import_module("nib_harness_sdk").__file__).resolve().parent.parent


def _make_params(**overrides: Any) -> SessionOpenParams:
    base: dict[str, Any] = {
        "session_id": "sess-adv-1",
        "resume_session_id": "",
        "model": "gemini-2.5-pro",
        "profile": "",
        "reasoning_effort": "",
        "system_prompt": "",
        "working_directory": "",
        "session_store_directory": "",
        "permission_mode": "read_only",
        "harness_env": {},
        "harness_options": {},
        "host_tools": [],
        "available_tools_configured": False,
        "available_tools": [],
        "excluded_tools_configured": False,
        "excluded_tools": [],
        "skill_directories": [],
        "skills": [],
        "disabled_skills": [],
        "mcp_servers": [],
    }
    base.update(overrides)
    return SessionOpenParams(**base)


class _MinimalSession:
    async def run_turn(
        self, turn_id: str, prompt: str, callbacks: Any
    ) -> TurnOutcome:
        await callbacks.emit_event(
            harness_pb2.SessionEvent(
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                message_id="msg-min",
                text=f"echo:{prompt}",
            )
        )
        return TurnOutcome(assistant_message_id="msg-min", final_content=f"echo:{prompt}")

    async def resume(self) -> None:
        return None

    async def read_mcp_resource(
        self, server_name: str, uri: str
    ) -> list[harness_pb2.MCPResourceContent]:
        return []

    async def close(self) -> None:
        return None


class _MinimalBackend:
    async def open_session(
        self, params: SessionOpenParams
    ) -> tuple[str, bool, _MinimalSession]:
        return params.session_id, False, _MinimalSession()


async def _forwarding_callbacks() -> tuple[
    AsyncTurnForwarder,
    _ForwarderTurnCallbacks,
    dict[str, Any],
    asyncio.Task[None],
]:
    state: dict[str, Any] = {
        "pre_calls": [],
        "post_calls": [],
        "events": [],
        "raise_pre": False,
        "raise_post": False,
    }

    async def _noop_writer(_frame: harness_pb2.PluginTurnFrame) -> None:
        return None

    forwarder = AsyncTurnForwarder(write_frame=_noop_writer, host_tool_namespace="custom_ns")

    async def _fake_pre(tool_name: str, **kwargs: Any) -> harness_pb2.PreToolUseDecision:
        state["pre_calls"].append({"tool_name": tool_name, **kwargs})
        if state["raise_pre"]:
            raise RuntimeError("pre gate unavailable")
        return harness_pb2.PreToolUseDecision(allow=True, additional_context="pre-ctx")

    async def _fake_post(tool_name: str, **kwargs: Any) -> SimpleNamespace:
        state["post_calls"].append({"tool_name": tool_name, **kwargs})
        if state["raise_post"]:
            raise RuntimeError("post gate unavailable")
        return SimpleNamespace(additional_context="")

    async def _fake_emit(event: harness_pb2.SessionEvent) -> None:
        state["events"].append(event)

    forwarder.observe_pre_tool = _fake_pre  # type: ignore[method-assign]
    forwarder.observe_post_tool = _fake_post  # type: ignore[method-assign]
    forwarder.emit_event = _fake_emit  # type: ignore[method-assign]
    callbacks = _ForwarderTurnCallbacks(forwarder)
    worker = callbacks.stream_queue.start()
    return forwarder, callbacks, state, worker


async def _close_forwarding_callbacks(
    forwarder: AsyncTurnForwarder, worker: asyncio.Task[None]
) -> None:
    worker.cancel()
    await asyncio.gather(worker, return_exceptions=True)
    await forwarder.close()


def _closed_port() -> int:
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])
    finally:
        sock.close()


def _base_bridge_env() -> dict[str, str]:
    env = dict(os.environ)
    for key in list(env):
        if key.startswith("NIB_") or key == "SOFA_ISOLATED_HOME":
            env.pop(key, None)
    env["PYTHONPATH"] = str(_SRC_ROOT)
    return env


async def _run_process(
    args: list[str], stdin_text: str, env: dict[str, str]
) -> tuple[int, str, str]:
    proc = await asyncio.create_subprocess_exec(
        *args,
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        env=env,
    )
    out, err = await asyncio.wait_for(
        proc.communicate(stdin_text.encode("utf-8")), timeout=15.0
    )
    assert proc.returncode is not None
    return proc.returncode, out.decode("utf-8"), err.decode("utf-8")


def _pre_payload(tool_name: str, tool_id: str = "tc-pre-1") -> str:
    return json.dumps(
        {
            "hookEventName": "PreToolUse",
            "conversationId": "conv-adv",
            "toolCall": {
                "id": tool_id,
                "name": tool_name,
                "args": {"Path": "README.md"},
            },
        }
    )


async def _case_dynamic_namespace_and_no_dedup() -> None:
    # Dynamic namespace is used for ACP MCP config and hook-bridge bypass filtering.
    host_tool = harness_pb2.HostToolSpec(
        name="sofa_checkpoint",
        description="checkpoint",
        parameters_json_schema=b'{"type":"object"}',
    )
    params = _make_params(
        host_tool_namespace="custom_ns",
        host_tools=[host_tool],
    )
    session = AgyACPSession(AgyACPBackend(), "sess-custom-ns", params)
    session._bridge_port = 4242
    servers = session._build_acp_mcp_servers()
    assert len(servers) == 1
    assert servers[0]["name"] == "custom_ns"
    env_map = {item["name"]: item["value"] for item in servers[0]["env"]}
    assert env_map["NIB_HOST_TOOL_NAMESPACE"] == "custom_ns"
    assert str(_SRC_ROOT) in env_map["PYTHONPATH"].split(os.pathsep)
    assert str(_SDK_ROOT) in env_map["PYTHONPATH"].split(os.pathsep)

    # A user MCP server named "sofa" must never be swallowed as the host gate.
    assert session._is_host_tool("mcp__custom_ns__sofa_checkpoint", {}) is True
    assert session._is_host_tool("mcp_custom_ns_sofa_checkpoint", {}) is True
    assert session._is_host_tool("custom_ns_sofa_checkpoint", {}) is False
    assert session._is_host_tool("custom_ns", {}) is False
    assert session._is_host_tool("mcp__sofa__sofa_checkpoint", {}) is False
    assert session._is_host_tool("sofa", {}) is False
    assert session._is_host_tool("call_mcp_tool", {"server": "sofa"}) is False
    assert session._is_host_tool("call_mcp_tool", {"server": "custom_ns"}) is True

    forwarder, callbacks, state, worker = await _forwarding_callbacks()
    session._callbacks = callbacks
    sent: list[dict[str, Any]] = []

    async def _capture(obj: dict[str, Any]) -> None:
        sent.append(obj)

    session._send_json = _capture  # type: ignore[method-assign]
    try:
        # HOOK pre/post repeated identical calls are both forwarded (zero cache/dedup).
        hook_req = {
            "tool_call_id": "tc-hook-1",
            "tool_name": "read_file",
            "tool_kind": "read",
            "arguments": {"Path": "a.go"},
        }
        assert (await session._handle_bridge_pre_tool_use(hook_req))["allow"] is True
        assert (await session._handle_bridge_pre_tool_use(hook_req))["allow"] is True
        assert len(state["pre_calls"]) == 2
        assert all(
            call["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK
            and call["tool_call_id"] == "tc-hook-1"
            for call in state["pre_calls"]
        )

        post_req = {
            "tool_call_id": "tc-hook-1",
            "tool_name": "read_file",
            "tool_kind": "read",
            "arguments": {"Path": "a.go"},
            "succeeded": True,
        }
        assert (await session._handle_bridge_post_tool_use(post_req)) == {
            "additional_context": ""
        }
        assert (await session._handle_bridge_post_tool_use(post_req)) == {
            "additional_context": ""
        }
        assert len(state["post_calls"]) == 2
        assert all(
            call["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK
            for call in state["post_calls"]
        )

        # Host tool bypasses pre/post callbacks even with the dynamic namespace.
        before_pre = len(state["pre_calls"])
        assert (
            await session._handle_bridge_pre_tool_use(
                {
                    "tool_call_id": "tc-host-1",
                    "tool_name": "mcp__custom_ns__sofa_checkpoint",
                    "arguments": {},
                }
            )
        )["allow"] is True
        assert len(state["pre_calls"]) == before_pre
        # User MCP server named sofa is NOT host gate: it routes to forwarder.
        assert (
            await session._handle_bridge_pre_tool_use(
                {
                    "tool_call_id": "tc-user-mcp-1",
                    "tool_name": "mcp__sofa__sofa_checkpoint",
                    "arguments": {},
                }
            )
        )["allow"] is True
        assert len(state["pre_calls"]) == before_pre + 1
        assert state["pre_calls"][-1]["tool_name"] == "mcp__sofa__sofa_checkpoint"

        # Empty call id is forwarded as "" (never a fabricated tc-* id).
        await session._handle_bridge_pre_tool_use(
            {"tool_call_id": "", "tool_name": "read_file", "arguments": {}}
        )
        assert state["pre_calls"][-1]["tool_call_id"] == ""

        # PERMISSION channel repeated identical requests both reach forwarder.
        perm_params = {
            "toolCall": {
                "toolCallId": "tc-perm-1",
                "name": "bash",
                "kind": "execute",
                "rawInput": {"CommandLine": "ls"},
            },
            "options": [
                {"kind": "allow_once", "optionId": "allow-1"},
                {"kind": "reject_once", "optionId": "reject-1"},
            ],
        }
        perm_before = len(state["pre_calls"])
        await session._handle_permission_request(101, perm_params)
        await session._handle_permission_request(102, perm_params)
        assert len(state["pre_calls"]) == perm_before + 2
        assert all(
            call["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION
            for call in state["pre_calls"][perm_before:]
        )
        assert [item["result"]["outcome"]["optionId"] for item in sent] == [
            "allow-1",
            "allow-1",
        ]

        # STREAM channel pre+post repeated identical tool events both reach forwarder.
        stream_call = {
            "update": {
                "sessionUpdate": "tool_call",
                "toolCallId": "tc-stream-1",
                "name": "read_file",
                "kind": "read",
                "status": "in_progress",
                "rawInput": {"Path": "a.go"},
            }
        }
        stream_done = {
            "update": {
                "sessionUpdate": "tool_call_update",
                "toolCallId": "tc-stream-1",
                "name": "read_file",
                "kind": "read",
                "rawInput": {"Path": "a.go"},
                "status": "completed",
            }
        }
        stream_pre_before = len(state["pre_calls"])
        stream_post_before = len(state["post_calls"])
        for _ in range(2):
            await session._handle_session_update(stream_call)
            await session._handle_session_update(stream_done)
        assert len(state["pre_calls"]) == stream_pre_before + 2
        assert len(state["post_calls"]) == stream_post_before + 2
        assert all(
            call["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM
            for call in state["pre_calls"][stream_pre_before:]
        )
        assert all(
            call["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM
            for call in state["post_calls"][stream_post_before:]
        )
        assert any(
            event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
            for event in state["events"]
        )

        # QC-003: a namespace like "write" must not swallow builtin write_file.
        collision_params = _make_params(
            host_tool_namespace="write", host_tools=[host_tool]
        )
        collision = AgyACPSession(
            AgyACPBackend(), "sess-write-ns", collision_params
        )
        collision._callbacks = callbacks
        collision._send_json = _capture  # type: ignore[method-assign]
        assert collision._is_host_tool("write_file", {"Path": "x.go"}) is False
        assert collision._is_host_tool("write_sofa_checkpoint", {}) is False
        assert collision._is_host_tool("mcp__write__sofa_checkpoint", {}) is True
        original_pre = forwarder.observe_pre_tool

        async def _deny_write(
            tool_name: str, **kwargs: Any
        ) -> harness_pb2.PreToolUseDecision:
            state["pre_calls"].append({"tool_name": tool_name, **kwargs})
            return harness_pb2.PreToolUseDecision(
                allow=False, deny_reason="write_file denied by host"
            )

        forwarder.observe_pre_tool = _deny_write  # type: ignore[method-assign]
        try:
            await collision._handle_permission_request(
                301,
                {
                    "toolCall": {
                        "toolCallId": "tc-write-collision-1",
                        "name": "write_file",
                        "kind": "edit",
                        "rawInput": {"Path": "x.go"},
                    },
                    "options": [
                        {"kind": "allow_once", "optionId": "allow-1"},
                        {"kind": "reject_once", "optionId": "reject-1"},
                    ],
                },
            )
        finally:
            forwarder.observe_pre_tool = original_pre  # type: ignore[method-assign]
        assert sent[-1]["result"]["outcome"]["optionId"] == "reject-1"
        assert any(
            call["tool_name"] == "write_file"
            and call["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION
            for call in state["pre_calls"]
        )

        # QC-001: sparse permission request resolves announced tool_call metadata.
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": "tc-sparse-perm",
                    "name": "read_file",
                    "kind": "read",
                    "status": "pending",
                    "rawInput": {"Path": "README.md"},
                }
            }
        )
        sparse_before = len(state["pre_calls"])
        await session._handle_permission_request(
            103,
            {
                "toolCall": {"toolCallId": "tc-sparse-perm"},
                "options": [
                    {"kind": "allow_once", "optionId": "allow-1"},
                    {"kind": "reject_once", "optionId": "reject-1"},
                ],
            },
        )
        assert len(state["pre_calls"]) == sparse_before + 1
        sparse_call = state["pre_calls"][-1]
        assert sparse_call["tool_call_id"] == "tc-sparse-perm"
        assert sparse_call["tool_name"] == "read_file"
        assert sparse_call["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION

        # QC-002: external MCP server audit_docs is not host-owned namespace audit.
        audit_session = AgyACPSession(
            AgyACPBackend(),
            "sess-audit-ns",
            _make_params(
                host_tool_namespace="audit",
                host_tools=[
                    harness_pb2.HostToolSpec(
                        name="report",
                        description="report",
                        parameters_json_schema=b'{"type":"object"}',
                    )
                ],
                mcp_servers=[SimpleNamespace(name="audit_docs")],
            ),
        )
        audit_session._callbacks = callbacks
        audit_session._send_json = _capture  # type: ignore[method-assign]
        assert audit_session._is_host_tool("mcp_audit_docs_list_entries", {}) is False
        assert audit_session._is_host_tool("mcp_audit_report", {}) is True
        audit_before = len(state["pre_calls"])
        await audit_session._handle_permission_request(
            304,
            {
                "toolCall": {
                    "toolCallId": "tc-external-mcp-1",
                    "name": "mcp_audit_docs_list_entries",
                    "kind": "read",
                    "rawInput": {"Path": "README.md"},
                },
                "options": [
                    {"kind": "allow_once", "optionId": "allow-1"},
                    {"kind": "reject_once", "optionId": "reject-1"},
                ],
            },
        )
        assert len(state["pre_calls"]) == audit_before + 1
        assert state["pre_calls"][-1]["tool_name"] == "mcp_audit_docs_list_entries"
        assert state["pre_calls"][-1]["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION
        host_before = len(state["pre_calls"])
        await audit_session._handle_permission_request(
            305,
            {
                "toolCall": {
                    "toolCallId": "tc-host-mcp-1",
                    "name": "mcp_audit_report",
                    "kind": "read",
                    "rawInput": {},
                },
                "options": [
                    {"kind": "allow_once", "optionId": "allow-1"},
                    {"kind": "reject_once", "optionId": "reject-1"},
                ],
            },
        )
        assert len(state["pre_calls"]) == host_before
    finally:
        await _close_forwarding_callbacks(forwarder, worker)


async def _case_fail_closed_and_host_tool_isolation() -> None:
    forwarder, callbacks, state, worker = await _forwarding_callbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-fail-closed",
        _make_params(host_tool_namespace="custom_ns"),
    )
    session._callbacks = callbacks
    sent: list[dict[str, Any]] = []

    async def _capture(obj: dict[str, Any]) -> None:
        sent.append(obj)

    session._send_json = _capture  # type: ignore[method-assign]
    try:
        # HOOK failure -> deny with explicit reason.
        state["raise_pre"] = True
        decision = await session._resolve_pre_tool_use(
            "tc-fail-hook",
            "read_file",
            {"Path": "a.go"},
            "read",
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
        )
        assert decision["allow"] is False
        assert "pre_tool_use failed" in decision["reason"]

        # PERMISSION failure -> reject option.
        await session._handle_permission_request(
            201,
            {
                "toolCall": {
                    "toolCallId": "tc-fail-perm",
                    "name": "bash",
                    "kind": "execute",
                    "rawInput": {"CommandLine": "ls"},
                },
                "options": [
                    {"kind": "allow_once", "optionId": "allow-1"},
                    {"kind": "reject_once", "optionId": "reject-1"},
                ],
            },
        )
        assert sent[-1]["result"]["outcome"]["optionId"] == "reject-1"

        # Post failure is advisory: returns "" and must not poison the next pre call.
        state["raise_pre"] = False
        state["raise_post"] = True
        context = await session._resolve_post_tool_use(
            "tc-post-fail",
            "read_file",
            {"Path": "a.go"},
            True,
            "",
            "",
            None,
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
            tool_kind="read",
        )
        assert context == ""
        state["raise_post"] = False
        recovered = await session._resolve_pre_tool_use(
            "tc-after-post-fail",
            "read_file",
            {"Path": "a.go"},
            "read",
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
        )
        assert recovered["allow"] is True

        # Malformed/wrong-token bridge requests fail closed without invoking callbacks.
        before = len(state["pre_calls"])
        unauthorized = await session._dispatch_bridge_request(
            {"token": "wrong", "op": "pre_tool_use", "tool_name": "read_file"}
        )
        assert unauthorized["is_error"] is True
        assert unauthorized["allow"] is False
        assert len(state["pre_calls"]) == before

        # Missing callbacks (no active turn): pre denies, post is advisory empty.
        session._callbacks = None
        no_turn = await session._resolve_pre_tool_use(
            "tc-no-turn",
            "read_file",
            {"Path": "a.go"},
            "read",
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
        )
        assert no_turn["allow"] is False
        assert no_turn["reason"] == "no active turn"
        assert (
            await session._handle_bridge_post_tool_use(
                {"tool_call_id": "tc-no-turn", "tool_name": "read_file", "arguments": {}}
            )
        ) == {"additional_context": ""}
        # Malformed hook payload shape does not crash the session.
        session._callbacks = callbacks
        assert (
            await session._handle_bridge_pre_tool_use({"arguments": "not-a-dict"})
        )["allow"] is True
    finally:
        await _close_forwarding_callbacks(forwarder, worker)

    # STREAM failure uses its own queue: fail closed before any lifecycle event.
    stream_forwarder, stream_callbacks, stream_state, stream_worker = (
        await _forwarding_callbacks()
    )
    stream_session = AgyACPSession(
        AgyACPBackend(), "sess-stream-fail", _make_params(host_tool_namespace="custom_ns")
    )
    stream_session._callbacks = stream_callbacks
    try:
        stream_state["raise_pre"] = True
        stream_decision = await stream_session._resolve_pre_tool_use(
            "tc-stream-fail",
            "read_file",
            {"Path": "a.go"},
            "read",
            channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
        )
        assert stream_decision["allow"] is False
        assert "pre_tool_use failed" in stream_decision["reason"]
    finally:
        await _close_forwarding_callbacks(stream_forwarder, stream_worker)

    # QC-004: STREAM observations forward lifecycle independently of advisory deny.
    lifecycle_forwarder, lifecycle_callbacks, lifecycle_state, lifecycle_worker = (
        await _forwarding_callbacks()
    )
    lifecycle_session = AgyACPSession(
        AgyACPBackend(),
        "sess-stream-lifecycle",
        _make_params(host_tool_namespace="custom_ns"),
    )
    lifecycle_session._callbacks = lifecycle_callbacks

    async def _deny_stream(
        tool_name: str, **kwargs: Any
    ) -> harness_pb2.PreToolUseDecision:
        lifecycle_state["pre_calls"].append({"tool_name": tool_name, **kwargs})
        return harness_pb2.PreToolUseDecision(
            allow=False, deny_reason="advisory stream deny"
        )

    lifecycle_forwarder.observe_pre_tool = _deny_stream  # type: ignore[method-assign]
    try:
        # QC-010: pending means not started; no advisory pre-tool or START until in_progress.
        await lifecycle_session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": "tc-stream-lifecycle",
                    "name": "read_file",
                    "kind": "read",
                    "status": "pending",
                    "rawInput": {"Path": "a.go"},
                }
            }
        )
        assert not lifecycle_state["pre_calls"]
        pending_kinds = {
            event.kind
            for event in lifecycle_state["events"]
            if event.tool_call_id == "tc-stream-lifecycle"
        }
        assert harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START not in pending_kinds

        # QC-012: sparse status-only update transitions preserve ACP delta metadata.
        await lifecycle_session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": "tc-stream-lifecycle",
                    "status": "in_progress",
                }
            }
        )
        await lifecycle_session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": "tc-stream-lifecycle",
                    "status": "completed",
                }
            }
        )
        assert lifecycle_state["pre_calls"], "STREAM advisory still routed to host gate"
        assert lifecycle_state["pre_calls"][0]["tool_name"] == "read_file"
        pre_args = json.loads(
            lifecycle_state["pre_calls"][0]["arguments_json"].decode("utf-8")
        )
        assert pre_args.get("Path") == "a.go"
        correlated = []
        for _ in range(200):
            correlated = [
                event
                for event in lifecycle_state["events"]
                if event.tool_call_id == "tc-stream-lifecycle"
            ]
            kinds = {event.kind for event in correlated}
            if {
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
            } <= kinds:
                break
            await asyncio.sleep(0)
        kinds = {event.kind for event in correlated}
        assert harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START in kinds
        assert harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE in kinds
        start_events = [
            event
            for event in correlated
            if event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START
        ]
        assert start_events[0].tool_name == "read_file"
        start_args = json.loads(start_events[0].arguments_json.decode("utf-8"))
        assert start_args.get("Path") == "a.go"
        complete_events = [
            event
            for event in correlated
            if event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
        ]
        assert complete_events[0].tool_name == "read_file"
        assert "tc-stream-lifecycle" not in lifecycle_session._acp_tool_call_metadata
    finally:
        await _close_forwarding_callbacks(lifecycle_forwarder, lifecycle_worker)

    # QC-010: pending call rejected at permission must not report a START.
    rejected_forwarder, rejected_callbacks, rejected_state, rejected_worker = (
        await _forwarding_callbacks()
    )
    rejected_session = AgyACPSession(
        AgyACPBackend(),
        "sess-stream-rejected",
        _make_params(host_tool_namespace="custom_ns"),
    )
    rejected_session._callbacks = rejected_callbacks
    try:
        await rejected_session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": "tc-pending-rejected",
                    "name": "read_file",
                    "kind": "read",
                    "status": "pending",
                    "rawInput": {"Path": "a.go"},
                }
            }
        )
        await rejected_session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": "tc-pending-rejected",
                    "status": "failed",
                    "error": "permission rejected",
                }
            }
        )
        assert "tc-pending-rejected" not in rejected_session._acp_tool_call_metadata
        rejected_events = [
            event
            for event in rejected_state["events"]
            if event.tool_call_id == "tc-pending-rejected"
            and event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START
        ]
        assert rejected_events == []
        assert not rejected_state["pre_calls"]
    finally:
        await _close_forwarding_callbacks(rejected_forwarder, rejected_worker)

async def _case_title_delta_preserves_programmatic_name() -> None:
    # QC-013: title-only deltas must not replace the ACP programmatic tool name.
    forwarder, callbacks, state, worker = await _forwarding_callbacks()
    session = AgyACPSession(
        AgyACPBackend(),
        "sess-title-delta",
        _make_params(host_tool_namespace="custom_ns"),
    )
    session._callbacks = callbacks
    call_id = "tc-title-delta"
    raw_input = {"Path": "src/main.go", "Range": {"start": 1, "end": 15}}
    try:
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": call_id,
                    "name": "read_file",
                    "title": "Read main.go",
                    "kind": "read",
                    "status": "pending",
                    "rawInput": raw_input,
                }
            }
        )
        # Delta changes only the display title: programmatic name and input persist.
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": call_id,
                    "title": "Reading main.go",
                    "status": "in_progress",
                }
            }
        )
        # Completion changes the title again and explicitly nulls name.
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": call_id,
                    "name": None,
                    "title": "Read main.go done",
                    "status": "completed",
                }
            }
        )

        assert state["pre_calls"], "STREAM advisory still routed to host gate"
        assert state["pre_calls"][-1]["tool_name"] == "read_file"
        pre_args = json.loads(
            state["pre_calls"][-1]["arguments_json"].decode("utf-8")
        )
        assert pre_args == raw_input
        assert state["post_calls"], "post-tool observation still routed to host gate"
        assert state["post_calls"][-1]["tool_name"] == "read_file"
        post_args = json.loads(
            state["post_calls"][-1]["arguments_json"].decode("utf-8")
        )
        assert post_args == raw_input

        correlated = []
        for _ in range(200):
            correlated = [
                event for event in state["events"] if event.tool_call_id == call_id
            ]
            kinds = {event.kind for event in correlated}
            if {
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
                harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
            } <= kinds:
                break
            await asyncio.sleep(0)
        start_events = [
            event
            for event in correlated
            if event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START
        ]
        complete_events = [
            event
            for event in correlated
            if event.kind == harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
        ]
        assert start_events, "title delta in_progress must emit TOOL_EXECUTION_START"
        assert complete_events, "title delta completion must emit TOOL_EXECUTION_COMPLETE"
        assert start_events[0].tool_name == "read_file"
        assert json.loads(start_events[0].arguments_json.decode("utf-8")) == raw_input
        assert complete_events[0].tool_name == "read_file"
        assert call_id not in session._acp_tool_call_metadata

        # Fallback: display title is used only when no programmatic name exists.
        fallback_id = "tc-title-fallback"
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": fallback_id,
                    "title": "Display only",
                    "kind": "other",
                    "status": "pending",
                }
            }
        )
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": fallback_id,
                    "title": "Display updated",
                    "status": "in_progress",
                }
            }
        )
        assert state["pre_calls"][-1]["tool_name"] == "Display updated"
        await session._handle_session_update(
            {
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": fallback_id,
                    "status": "completed",
                }
            }
        )
        assert fallback_id not in session._acp_tool_call_metadata
    finally:
        await _close_forwarding_callbacks(forwarder, worker)


async def _case_capability_manifest_and_host_mode(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    host_home = tmp_path / "host-home"
    host_home.mkdir()
    persistent_hooks = host_home / ".gemini" / "config" / "hooks.json"
    persistent_hooks.parent.mkdir(parents=True)
    original_hooks = json.dumps({"userHook": {"enabled": True}})
    persistent_hooks.write_text(original_hooks, encoding="utf-8")
    monkeypatch.setenv("HOME", str(host_home))
    monkeypatch.delenv("SOFA_ISOLATED_HOME", raising=False)
    monkeypatch.setattr(acp_backend, "_container_markers_present", lambda: True)

    assert acp_backend.is_isolated_home_env(dict(os.environ)) is False
    written = acp_backend.install_managed_hooks(
        dict(os.environ),
        working_directory=str(tmp_path / "work"),
        python_executable=sys.executable,
    )
    assert written == []
    assert persistent_hooks.read_text(encoding="utf-8") == original_hooks
    assert not (host_home / ".gemini" / "antigravity").exists()

    servicer = AgentHarnessServicer()
    caps = await servicer.GetCapabilities(
        harness_pb2.GetCapabilitiesRequest(), SimpleNamespace()
    )
    assert caps.harness_name == "agy"
    assert caps.protocol_version == 2
    assert caps.supports_session_fork is False
    assert caps.supports_post_tool_context is False
    assert caps.supports_session_resume is True
    assert caps.supports_mcp_servers is True
    assert caps.supports_mcp_resources is False
    assert caps.supports_skills is True
    assert list(caps.supported_provider_types) == []
    assert caps.deny_feedback_mode == harness_pb2.DENY_FEEDBACK_MODE_BLIND

    tools = {tool.name: tool for tool in caps.builtin_tools}
    for required in ("read_file", "write_file", "run_command", "move"):
        assert required in tools
    assert all(tool.expects_stream_start is False for tool in caps.builtin_tools)
    assert all(
        tool.category != harness_pb2.TOOL_CATEGORY_UNSPECIFIED
        for tool in caps.builtin_tools
    )
    assert tools["read_file"].category == harness_pb2.TOOL_CATEGORY_READ
    assert tools["write_file"].category == harness_pb2.TOOL_CATEGORY_WRITE
    assert tools["run_command"].category == harness_pb2.TOOL_CATEGORY_EXEC
    assert tools["move"].category == harness_pb2.TOOL_CATEGORY_WRITE
    assert "AbsolutePath" in tools["read_file"].path_arg_keys
    assert {"Source", "Destination"} <= set(tools["move"].path_arg_keys)

    from google.antigravity.types import BuiltinTools

    provider_builtin_names = {str(member.value).lower() for member in BuiltinTools}
    assert provider_builtin_names <= set(tools), provider_builtin_names - set(tools)

    monkeypatch.setenv("SOFA_ISOLATED_HOME", "1")
    caps_isolated = await servicer.GetCapabilities(
        harness_pb2.GetCapabilitiesRequest(), SimpleNamespace()
    )
    assert caps_isolated.deny_feedback_mode == harness_pb2.DENY_FEEDBACK_MODE_INLINE

    fork_resp = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(
            session_id="sess-fork",
            model="gemini-2.5-pro",
            fork_from_session_id="parent-sess",
        ),
        SimpleNamespace(),
    )
    assert fork_resp.error.category == harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
    assert fork_resp.error.http_status_code == 422


async def _collect_frames(
    servicer: AgentHarnessServicer,
    frames: list[harness_pb2.HostTurnFrame],
) -> list[harness_pb2.PluginTurnFrame]:
    async def _gen() -> Any:
        for frame in frames:
            yield frame

    outputs: list[harness_pb2.PluginTurnFrame] = []
    stream = servicer.RunTurn(_gen(), None)
    try:
        async for frame in stream:
            outputs.append(frame)
    finally:
        await stream.aclose()
    return outputs


async def _collect_until_turn_result(
    servicer: AgentHarnessServicer,
    initial_frames: list[harness_pb2.HostTurnFrame],
) -> list[harness_pb2.PluginTurnFrame]:
    queue: asyncio.Queue[harness_pb2.HostTurnFrame | None] = asyncio.Queue()
    for frame in initial_frames:
        await queue.put(frame)

    async def _gen() -> Any:
        while True:
            item = await queue.get()
            if item is None:
                return
            yield item

    outputs: list[harness_pb2.PluginTurnFrame] = []
    stream = servicer.RunTurn(_gen(), None)

    async def _consume() -> None:
        async for frame in stream:
            outputs.append(frame)
            if frame.WhichOneof("payload") == "turn_result":
                await queue.put(None)
                break

    try:
        await asyncio.wait_for(_consume(), timeout=5.0)
    finally:
        await stream.aclose()
    return outputs


async def _case_host_tool_transport_correlation() -> None:
    from sofa_harness_agy.backend import GoogleAntigravitySession
    from sofa_harness_agy.servicer import _ForwarderTurnCallbacks

    invocations: list[harness_pb2.InvokeHostToolRequest] = []
    both_sent = asyncio.Event()

    async def _writer(frame: harness_pb2.PluginTurnFrame) -> None:
        if frame.WhichOneof("payload") != "invoke_host_tool":
            return
        invocations.append(frame.invoke_host_tool)
        if len(invocations) >= 2:
            both_sent.set()

    forwarder = AsyncTurnForwarder(write_frame=_writer)
    callbacks = _ForwarderTurnCallbacks(forwarder)
    session = object.__new__(GoogleAntigravitySession)
    session._callbacks = callbacks
    alpha = session._make_host_tool_callable(
        harness_pb2.HostToolSpec(
            name="lookup_alpha",
            description="alpha",
            parameters_json_schema=b'{"type":"object"}',
        )
    )
    beta = session._make_host_tool_callable(
        harness_pb2.HostToolSpec(
            name="lookup_beta",
            description="beta",
            parameters_json_schema=b'{"type":"object"}',
        )
    )
    tasks: list[asyncio.Task[Any]] = []
    try:
        tasks.append(asyncio.create_task(alpha.fn(Key="a")))
        tasks.append(asyncio.create_task(beta.fn(Key="b")))
        await asyncio.wait_for(both_sent.wait(), timeout=2.0)
        ids = {req.tool_name: req.tool_call_id for req in invocations}
        assert set(ids) == {"lookup_alpha", "lookup_beta"}
        assert all(ids.values())
        assert len(set(ids.values())) == 2
        assert all(tcid.startswith("host-invoke-") for tcid in ids.values())

        # Reply in reverse completion order; echoed transport IDs route each
        # response to its own in-flight host callable.
        await forwarder.handle_host_frame(
            harness_pb2.HostTurnFrame(
                invoke_host_tool_response=harness_pb2.InvokeHostToolResponse(
                    tool_call_id=ids["lookup_beta"],
                    text_result_for_llm="beta-ok",
                )
            )
        )
        await forwarder.handle_host_frame(
            harness_pb2.HostTurnFrame(
                invoke_host_tool_response=harness_pb2.InvokeHostToolResponse(
                    tool_call_id=ids["lookup_alpha"],
                    text_result_for_llm="alpha-ok",
                )
            )
        )
        results = await asyncio.gather(*tasks)
        assert results == ["alpha-ok", "beta-ok"]
    finally:
        for task in tasks:
            if not task.done():
                task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        await forwarder.close()


async def _case_flush_and_error_paths() -> None:
    servicer = AgentHarnessServicer(backend=_MinimalBackend())

    # Leading FlushRequest then EOF -> single FlushAck and clean stream end.
    only_flush = await _collect_frames(
        servicer,
        [harness_pb2.HostTurnFrame(flush_request=harness_pb2.FlushRequest(flush_id="f-eof"))],
    )
    assert [frame.WhichOneof("payload") for frame in only_flush] == ["flush_ack"]
    assert only_flush[0].flush_ack.flush_id == "f-eof"

    # Multiple leading flushes then EOF -> each acknowledged, no turn_result error.
    two_flushes = await _collect_frames(
        servicer,
        [
            harness_pb2.HostTurnFrame(flush_request=harness_pb2.FlushRequest(flush_id="f-1")),
            harness_pb2.HostTurnFrame(flush_request=harness_pb2.FlushRequest(flush_id="f-2")),
        ],
    )
    assert [frame.flush_ack.flush_id for frame in two_flushes] == ["f-1", "f-2"]

    # Idle EOF before StartTurn -> INTERNAL turn_result.
    idle_eof = await _collect_frames(servicer, [])
    assert len(idle_eof) == 1
    assert idle_eof[0].WhichOneof("payload") == "turn_result"
    assert idle_eof[0].turn_result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert "RunTurn stream closed" in idle_eof[0].turn_result.error.message

    # Invalid first frame -> INTERNAL turn_result.
    invalid_first = await _collect_frames(
        servicer,
        [
            harness_pb2.HostTurnFrame(
                pre_tool_use_decision=harness_pb2.PreToolUseDecision(hook_call_id="h-1")
            )
        ],
    )
    assert len(invalid_first) == 1
    assert invalid_first[0].turn_result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert "first RunTurn frame" in invalid_first[0].turn_result.error.message

    # Missing session -> SESSION_NOT_FOUND (HTTP 404).
    missing = await _collect_frames(
        servicer,
        [
            harness_pb2.HostTurnFrame(
                start_turn=harness_pb2.StartTurnRequest(
                    session_id="missing-sess", turn_id="turn-missing", prompt="x"
                )
            )
        ],
    )
    assert len(missing) == 1
    assert missing[0].turn_result.turn_id == "turn-missing"
    assert missing[0].turn_result.error.category == harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND
    assert missing[0].turn_result.error.http_status_code == 404

    # Leading FlushRequest then StartTurn -> FlushAck followed by normal turn frames.
    open_resp = await servicer.OpenSession(
        harness_pb2.OpenSessionRequest(session_id="sess-flush", model="gemini-2.5-pro"),
        SimpleNamespace(),
    )
    assert open_resp.error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED
    outputs = await _collect_until_turn_result(
        servicer,
        [
            harness_pb2.HostTurnFrame(flush_request=harness_pb2.FlushRequest(flush_id="f-lead")),
            harness_pb2.HostTurnFrame(
                start_turn=harness_pb2.StartTurnRequest(
                    session_id="sess-flush", turn_id="turn-flush", prompt="hello"
                )
            ),
        ],
    )
    assert outputs, "expected at least a FlushAck and turn_result"
    assert outputs[0].WhichOneof("payload") == "flush_ack"
    assert outputs[0].flush_ack.flush_id == "f-lead"
    results = [
        frame.turn_result
        for frame in outputs
        if frame.WhichOneof("payload") == "turn_result"
    ]
    assert len(results) == 1
    assert results[0].turn_id == "turn-flush"
    assert results[0].final_content == "echo:hello"
    assert results[0].error.category == harness_pb2.ERROR_CATEGORY_UNSPECIFIED


async def _case_standalone_bridge_and_packaging() -> None:
    # All migrated modules import cleanly under nib_harness_sdk v2.
    for module in (
        "sofa_harness_agy.backend",
        "sofa_harness_agy.servicer",
        "sofa_harness_agy.acp_backend",
        "sofa_harness_agy.hook_bridge",
        "sofa_harness_agy.mcp_stdio_bridge",
    ):
        importlib.import_module(module)

    packaging_env = _base_bridge_env()
    packaging_env["PYTHONPATH"] = os.pathsep.join([str(_SRC_ROOT), str(_SDK_ROOT)])
    rc, out, err = await _run_process(
        [
            sys.executable,
            "-c",
            (
                "import sofa_harness_agy.servicer, sofa_harness_agy.acp_backend, "
                "sofa_harness_agy.hook_bridge, sofa_harness_agy.mcp_stdio_bridge; print('ok')"
            ),
        ],
        "",
        packaging_env,
    )
    assert rc == 0, err
    assert out.strip() == "ok"

    # No hardcoded sofa host-tool names or legacy plugin env remain in source.
    for source in (_SRC_ROOT / "sofa_harness_agy").rglob("*.py"):
        text = source.read_text(encoding="utf-8")
        assert "mcp_sofa_" not in text, source
        assert "SOFA_HARNESS_PLUGIN" not in text, source

    # Standalone hook_bridge module runs with PYTHONPATH=src only (no nib_harness_sdk import).
    standalone_env = _base_bridge_env()
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        "",
        standalone_env,
    )
    assert rc == 0, err
    assert "ModuleNotFoundError" not in err
    assert "Traceback" not in err
    data = json.loads(out)
    assert data["decision"] == "deny"
    assert "fail-closed" in data["reason"]

    # Closed port PostToolUse -> always exit 0 and strict {} output.
    post_payload = json.dumps(
        {
            "hookEventName": "PostToolUse",
            "toolCall": {"id": "tc-post", "name": "read_file", "args": {"Path": "a.go"}},
            "error": "",
        }
    )
    post_env = _base_bridge_env()
    post_env.update(
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TOKEN": "tok",
            "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
        }
    )
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"], post_payload, post_env
    )
    assert rc == 0, err
    assert out.strip() == "{}"

    # Dynamic namespace: custom host tool bypasses with no port/token and with closed port.
    no_endpoint_env = _base_bridge_env()
    no_endpoint_env["NIB_HOST_TOOL_NAMESPACE"] = "custom_ns"
    no_endpoint_env["NIB_HOST_TOOL_NAMES"] = "sofa_checkpoint"
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        _pre_payload("mcp__custom_ns__sofa_checkpoint"),
        no_endpoint_env,
    )
    assert rc == 0, err
    assert json.loads(out) == {"decision": "allow"}
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        post_payload,
        no_endpoint_env,
    )
    assert rc == 0, err
    assert out.strip() == "{}"

    custom_env = _base_bridge_env()
    custom_env.update(
        {
            "NIB_HOST_TOOL_NAMESPACE": "custom_ns",
            "NIB_HOST_TOOL_NAMES": "sofa_checkpoint",
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
        }
    )
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        _pre_payload("mcp__custom_ns__sofa_checkpoint"),
        custom_env,
    )
    assert rc == 0, err
    assert json.loads(out) == {"decision": "allow"}

    # User MCP server named "sofa" is NOT swallowed as a host tool.
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        _pre_payload("mcp__sofa__sofa_checkpoint"),
        custom_env,
    )
    assert rc == 0, err
    assert json.loads(out)["decision"] == "deny"

    # Direct helper checks for custom namespace forms.
    old_ns = os.environ.get("NIB_HOST_TOOL_NAMESPACE")
    old_names = os.environ.get("NIB_HOST_TOOL_NAMES")
    try:
        os.environ["NIB_HOST_TOOL_NAMESPACE"] = "custom_ns"
        os.environ["NIB_HOST_TOOL_NAMES"] = "x"
        os.environ.pop("NIB_EXTERNAL_MCP_SERVERS", None)
        assert hook_bridge._is_host_tool("mcp__custom_ns__x", {}) is True
        assert hook_bridge._is_host_tool("mcp_custom_ns_x", {}) is True
        assert hook_bridge._is_host_tool("custom_ns_x", {}) is False
        assert hook_bridge._is_host_tool("custom_ns", {}) is False
        assert hook_bridge._is_host_tool("call_mcp_tool", {"server": "custom_ns"}) is True
        assert hook_bridge._is_host_tool("mcp__sofa__x", {}) is False
        assert hook_bridge._is_host_tool("sofa", {}) is False
        assert hook_bridge._is_host_tool("mcp_sofa_x", {}) is False
        assert hook_bridge._is_host_tool("call_mcp_tool", {"server": "sofa"}) is False
    finally:
        if old_ns is None:
            os.environ.pop("NIB_HOST_TOOL_NAMESPACE", None)
        else:
            os.environ["NIB_HOST_TOOL_NAMESPACE"] = old_ns
        if old_names is None:
            os.environ.pop("NIB_HOST_TOOL_NAMES", None)
        else:
            os.environ["NIB_HOST_TOOL_NAMES"] = old_names


    # QC-003: custom namespace "write" must not swallow builtin write_file.
    collision_env = _base_bridge_env()
    collision_env.update(
        {
            "NIB_HOST_TOOL_NAMESPACE": "write",
            "NIB_HOST_TOOL_NAMES": "custom_host",
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
        }
    )
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        _pre_payload("write_file"),
        collision_env,
    )
    assert rc == 0, err
    assert json.loads(out)["decision"] == "deny"
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge"],
        _pre_payload("mcp__write__custom_host"),
        collision_env,
    )
    assert rc == 0, err
    assert json.loads(out) == {"decision": "allow"}

    # QC-007: oversized PostToolUse with explicit post phase returns strict {}.
    oversized_post = json.dumps(
        {
            "hookEventName": "PostToolUse",
            "toolCall": {"id": "tc-oversized", "name": "read_file", "args": {}},
            "result": "x" * (4 * 1024 * 1024 + 4096),
            "error": "",
        }
    )
    oversize_env = _base_bridge_env()
    oversize_env.update(
        {
            "NIB_AGY_BRIDGE_PORT": str(_closed_port()),
            "NIB_AGY_BRIDGE_TIMEOUT": "0.2",
        }
    )
    rc, out, err = await _run_process(
        [sys.executable, "-m", "sofa_harness_agy.hook_bridge", "post"],
        oversized_post,
        oversize_env,
    )
    assert rc == 0, err
    assert out.strip() == "{}"

    # MCP stdio bridge advertises dynamic namespace in initialize serverInfo.
    mcp_env = _base_bridge_env()
    mcp_env["PYTHONPATH"] = os.pathsep.join([str(_SRC_ROOT), str(_SDK_ROOT)])
    mcp_env["NIB_HOST_TOOL_NAMESPACE"] = "custom_ns"
    initialize = json.dumps(
        {
            "jsonrpc": "2.0",
            "id": 1,
            "method": "initialize",
            "params": {"protocolVersion": "2024-11-05"},
        }
    ) + "\n"
    rc, out, err = await _run_process(
        [
            sys.executable,
            "-m",
            "sofa_harness_agy.mcp_stdio_bridge",
            "--port",
            str(_closed_port()),
        ],
        initialize,
        mcp_env,
    )
    assert rc == 0, err
    response = json.loads(out.strip().splitlines()[-1])
    assert response["result"]["serverInfo"]["name"] == "custom_ns"


class TestAgyStatelessForwarder_Adversarial:
    async def test_dynamic_namespace_and_no_dedup(self) -> None:
        await _case_dynamic_namespace_and_no_dedup()

    async def test_fail_closed_and_host_tool_isolation(self) -> None:
        await _case_fail_closed_and_host_tool_isolation()

    async def test_title_delta_preserves_programmatic_name(self) -> None:
        await _case_title_delta_preserves_programmatic_name()

    async def test_capability_manifest_and_host_mode(
        self, monkeypatch: pytest.MonkeyPatch, tmp_path: Path
    ) -> None:
        await _case_capability_manifest_and_host_mode(monkeypatch, tmp_path)

    async def test_host_tool_transport_correlation(self) -> None:
        await _case_host_tool_transport_correlation()

    async def test_flush_and_error_paths(self) -> None:
        await _case_flush_and_error_paths()

    async def test_standalone_bridge_and_packaging(self) -> None:
        await _case_standalone_bridge_and_packaging()
