"""ClaudeAgentBackend option construction and read-only/host-tool gating."""

from __future__ import annotations

import json
import os
import subprocess
import uuid

import pytest
from conftest import RecordingCallbacks, open_params, provider_config
from nib_harness_sdk import HostToolNamespace, harness_pb2

from sofa_harness_claude.auth import resolve_auth
from sofa_harness_claude.backend import AuthenticationError, SessionNotFoundError
from sofa_harness_claude.sdk_backend import (
    BUILTIN_TOOL_NAMES,
    READ_TOOL_NAMES,
    ClaudeAgentBackend,
    ClaudeAgentSession,
    _schema_from_spec,
    build_claude_runtime,
    classify_claude_tool,
    extract_single_step_context_tokens,
    resolve_claude_compact_limits,
    restore_host_tool_name,
    select_disallowed_tools,
    select_tools,
)

ALWAYS_CONTAINER = lambda _store: True


def _runtime(**overrides):
    params = open_params(provider=provider_config(bearer="sk-ant-secret"), **overrides)
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    return params, build_claude_runtime(params, resolution, "http://127.0.0.1:1/s/cap")


def _host_tool(name: str = "sofa_complete_work") -> harness_pb2.HostToolSpec:
    return harness_pb2.HostToolSpec(
        name=name,
        description="finish the node",
        parameters_json_schema=json.dumps(
            {
                "type": "object",
                "properties": {"summary": {"type": "string"}, "count": {"type": "integer"}},
            }
        ).encode(),
    )


def test_runtime_pins_container_root_safe_defaults():
    _, runtime = _runtime()
    options = runtime.options
    assert options.permission_mode == "default"
    assert options.setting_sources == []
    assert options.strict_mcp_config is True
    assert options.include_partial_messages is True
    # No allow-list was requested, so `tools` stays unset (None), not [].
    assert options.tools is None


def test_runtime_env_only_carries_loopback_credentials():
    _, runtime = _runtime()
    assert runtime.env["ANTHROPIC_BASE_URL"] == "http://127.0.0.1:1/s/cap"
    assert runtime.env["ANTHROPIC_API_KEY"] == "sofa-loopback"
    assert "sk-ant-secret" not in json.dumps(runtime.env)


def test_model_priority_prefers_provider_wire_model():
    _, runtime = _runtime(profile="profile-model")
    assert runtime.options.model == "model-from-request"

    params = open_params(
        provider=provider_config(bearer="sk-ant-secret", wire_model="provider-model"),
        model="request-model",
        profile="profile-model",
    )
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    assert build_claude_runtime(params, resolution, "http://127.0.0.1:1/s/cap").options.model == "provider-model"


def test_host_tools_are_exposed_as_a_json_serializable_mcp_server():
    params, runtime = _runtime(host_tools=[_host_tool()])
    namespace = HostToolNamespace(params.host_tool_namespace)
    servers = runtime.options.mcp_servers
    assert namespace.namespace in servers
    # The CLI transport JSON-serializes every mcp_servers entry after stripping
    # the `instance` key, so the config must be the raw McpSdkServerConfig dict
    # and never a wrapper object around it.
    config = servers[namespace.namespace]
    assert config["type"] == "sdk"
    assert config["name"] == namespace.namespace
    # The SDK strips the live server object before writing --mcp-config.
    assert json.dumps({k: v for k, v in config.items() if k != "instance"})
    assert "instance" in config
    assert runtime.host_tool_names == {
        namespace.qualify("sofa_complete_work"): "sofa_complete_work"
    }
    assert runtime.bridge is not None
    assert runtime.options.allowed_tools == [namespace.qualify("sofa_complete_work")]


def test_host_tool_namespace_is_dynamic_and_does_not_swallow_user_sofamcp():
    user_sofa = harness_pb2.MCPServerConfig(
        name="sofa",
        http=harness_pb2.MCPHTTPTransport(url="https://example.invalid/mcp"),
    )
    params, runtime = _runtime(
        host_tools=[_host_tool()],
        host_tool_namespace="acme_ops",
        mcp_servers=[user_sofa],
    )
    namespace = HostToolNamespace("acme_ops")
    servers = runtime.options.mcp_servers
    assert "acme_ops" in servers
    assert "sofa" in servers
    assert servers["sofa"]["url"] == "https://example.invalid/mcp"
    assert runtime.host_tool_names == {
        "mcp__acme_ops__sofa_complete_work": "sofa_complete_work"
    }
    assert "mcp__nib_host__sofa_complete_work" not in runtime.host_tool_names
    assert namespace.qualify("sofa_complete_work") == "mcp__acme_ops__sofa_complete_work"
    assert remember_default_namespace() == "nib_host"


def remember_default_namespace() -> str:
    return HostToolNamespace("").namespace


def test_host_tool_schema_keeps_optional_fields_and_metadata():
    """The host advertises full JSON Schema; the MCP tool must not flatten it.

    Collapsing properties to Python types makes every parameter required and
    drops enums, descriptions and item schemas, so a valid sofa_checkpoint call
    (completed and next_steps only) would be rejected by the CLI before it ever
    reached the host.
    """
    host_schema = {
        "type": "object",
        "properties": {
            "completed": {"type": "array", "items": {"type": "string"}},
            "decisions": {"type": "array", "items": {"type": "string"}},
            "next_steps": {"type": "array", "items": {"type": "string"}},
        },
        "required": ["completed", "next_steps"],
        "additionalProperties": False,
    }
    spec = harness_pb2.HostToolSpec(
        name="sofa_checkpoint",
        description="checkpoint",
        parameters_json_schema=json.dumps(host_schema).encode(),
    )
    assert _schema_from_spec(spec) == host_schema


def test_host_tool_schema_without_schema_stays_empty():
    spec = harness_pb2.HostToolSpec(name="sofa_ping", description="ping")
    assert _schema_from_spec(spec) == {"type": "object", "properties": {}}


def test_read_only_mode_adds_no_local_tool_denylist():
    denied = select_disallowed_tools(open_params(permission_mode="read_only"))
    for tool in ("Write", "Edit", "MultiEdit", "NotebookEdit", "Bash", "Agent", "Task"):
        assert tool not in denied, f"{tool} must be gated by the host, not blocked locally"
    assert denied == ["ToolSearch"]
    assert select_disallowed_tools(open_params(permission_mode="default")) == ["ToolSearch"]


def test_tool_search_is_denied_in_every_mode():
    for mode in ("default", "read_only", "plan"):
        assert "ToolSearch" in select_disallowed_tools(open_params(permission_mode=mode))


def test_explicit_empty_allow_list_stays_empty():
    assert select_tools(open_params(available_tools_configured=True, available_tools=[])) == []
    assert select_tools(open_params()) is None
    selected = select_tools(
        open_params(available_tools_configured=True, available_tools=["Read", "Write", "Unknown"])
    )
    assert selected == ["Read", "Write"]

    _, runtime = _runtime(available_tools_configured=True, available_tools=[])
    assert runtime.options.tools == []


def test_claude_code_2_1_builtin_inventory_and_static_read_tools():
    required_builtins = {
        "EnterWorktree",
        "ExitWorktree",
        "Workflow",
        "CronCreate",
        "CronDelete",
        "CronList",
        "ScheduleWakeup",
        "Monitor",
        "PowerShell",
        "NotebookWrite",
        "TaskCreate",
        "TaskUpdate",
        "TaskList",
        "TaskGet",
        "TaskStop",
        "TaskOutput",
        "ListAgents",
        "Skill",
        "AskUserQuestion",
        "EnterPlanMode",
    }
    assert required_builtins <= set(BUILTIN_TOOL_NAMES)
    selected = select_tools(
        open_params(
            available_tools_configured=True,
            available_tools=sorted(required_builtins),
        )
    )
    assert set(selected) == required_builtins

    for tool_name in ("WebFetch", "WebSearch"):
        assert tool_name in READ_TOOL_NAMES
        assert classify_claude_tool(tool_name, {}) == (harness_pb2.TOOL_CATEGORY_READ, "")
    for polling_tool in ("BashOutput", "TaskOutput", "CronList", "ListAgents"):
        assert polling_tool not in READ_TOOL_NAMES
        assert classify_claude_tool(polling_tool, {}) == (
            harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
            "",
        )


def test_powershell_classifies_as_exec_with_bounded_command_preview():
    assert classify_claude_tool("PowerShell", {"command": "Get-ChildItem"}) == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "Get-ChildItem",
    )
    category, preview = classify_claude_tool("PowerShell", {"command": "x" * 5000})
    assert category == harness_pb2.TOOL_CATEGORY_EXEC
    assert len(preview) == 4096
    assert classify_claude_tool("PowerShell", None) == (harness_pb2.TOOL_CATEGORY_EXEC, "")


@pytest.mark.parametrize(
    "tool_name",
    [
        "PowerShell",
        "NotebookWrite",
        "EnterWorktree",
        "ExitWorktree",
        "Workflow",
        "CronCreate",
        "CronDelete",
        "ScheduleWakeup",
        "Monitor",
    ],
)
@pytest.mark.asyncio
async def test_read_only_qc_forwards_mutating_tools_to_host_decision(tool_name):
    params, runtime = _runtime(permission_mode="read_only")
    session = ClaudeAgentSession("sess-qc-21", params, runtime)
    callbacks = RecordingCallbacks(allow=False)
    session._callbacks = callbacks

    hook = await session._on_pre_tool_use(
        {"tool_name": tool_name, "tool_input": {"command": "mutate"}}, f"qc-{tool_name}", None
    )
    assert hook["hookSpecificOutput"]["permissionDecision"] == "deny"
    assert callbacks.pre_calls == [(tool_name, {"command": "mutate"})]
    assert callbacks.pre_observations[0]["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK
    assert callbacks.pre_observations[0]["tool_call_id"] == f"qc-{tool_name}"


@pytest.mark.asyncio
async def test_read_only_session_forwards_permission_channel_to_host():
    params, runtime = _runtime(permission_mode="read_only")
    session = ClaudeAgentSession("sess-1", params, runtime)
    callbacks = RecordingCallbacks(allow=False)
    session._callbacks = callbacks

    hook = await session._on_pre_tool_use({"tool_name": "Write", "tool_input": {}}, "call-1", None)
    assert hook["hookSpecificOutput"]["permissionDecision"] == "deny"
    assert callbacks.pre_observations[0]["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK

    permission = await session._allow_after_pre_hook("Write", {"file_path": "/x"}, None)
    assert permission.behavior == "deny"
    assert len(callbacks.pre_calls) == 2
    assert callbacks.pre_observations[-1]["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION


@pytest.mark.asyncio
async def test_stateless_pre_hook_does_not_deduplicate_repeated_observations():
    params, runtime = _runtime(permission_mode="read_only")
    session = ClaudeAgentSession("sess-read-only", params, runtime)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    for _ in range(2):
        await session._on_pre_tool_use(
            {"tool_name": "Bash", "tool_input": {"command": "ls"}}, "call-same", None
        )

    assert callbacks.pre_calls == [("Bash", {"command": "ls"}), ("Bash", {"command": "ls"})]
    assert len(callbacks.pre_observations) == 2
    assert callbacks.post_calls == []


@pytest.mark.asyncio
async def test_subagent_mutating_tool_is_forwarded_with_subagent_id():
    params, runtime = _runtime(permission_mode="read_only")
    session = ClaudeAgentSession("sess-subagent-qc", params, runtime)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks

    await session._on_pre_tool_use(
        {"tool_name": "Write", "tool_input": {"file_path": "/x"}, "agent_id": "sub-1"},
        "sub-write",
        None,
    )

    assert callbacks.pre_calls == [("Write", {"file_path": "/x"})]
    assert callbacks.pre_observations[0]["subagent_id"] == "sub-1"
    assert callbacks.pre_observations[0]["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK


@pytest.mark.asyncio
@pytest.mark.parametrize("permission_mode", ["default", "read_only"])
async def test_subagent_read_tools_are_forwarded_to_host_with_subagent_id(permission_mode):
    session = _tool_session(permission_mode=permission_mode)
    callbacks = RecordingCallbacks(post_context="host context must not leak")
    session._callbacks = callbacks

    pre_hook = await session._on_pre_tool_use(
        {"tool_name": "Read", "tool_input": {"file_path": "/x"}, "agent_id": "sub-1"},
        "sub-read",
        None,
    )
    post_hook = await session._on_post_tool_use(
        {"tool_name": "Read", "agent_id": "sub-1", "tool_response": "contents"},
        "sub-read",
        None,
    )
    failure_hook = await session._on_post_tool_use_failure(
        {"tool_name": "Read", "agent_id": "sub-1", "error": "failed"},
        "sub-read-failed",
        None,
    )

    assert pre_hook["hookSpecificOutput"]["permissionDecision"] == "allow"
    assert post_hook["hookSpecificOutput"]["additionalContext"] == "host context must not leak"
    assert failure_hook["hookSpecificOutput"]["additionalContext"] == "host context must not leak"
    assert callbacks.pre_calls == [("Read", {"file_path": "/x"})]
    assert callbacks.post_observations[0]["subagent_id"] == "sub-1"
    assert callbacks.post_observations[0]["tool_call_id"] == "sub-read"
    assert callbacks.post_observations[1]["subagent_id"] == "sub-1"
    assert callbacks.post_observations[1]["succeeded"] is False
    assert callbacks.events == []


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("tool_name", "tool_input"),
    [
        ("Write", {"file_path": "/x"}),
        ("Bash", {"command": "ls"}),
        ("mcp__external__tool", {"value": 1}),
    ],
)
async def test_subagent_non_read_tools_still_route_through_host_gates(tool_name, tool_input):
    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    input_data = {
        "tool_name": tool_name,
        "tool_input": tool_input,
        "agent_id": "sub-1",
    }

    pre_hook = await session._on_pre_tool_use(input_data, "sub-call", None)
    assert pre_hook["hookSpecificOutput"]["permissionDecision"] == "allow"
    assert callbacks.pre_calls == [(tool_name, tool_input)]

    await session._on_post_tool_use(
        {"tool_name": tool_name, "tool_input": tool_input, "agent_id": "sub-1", "tool_response": "ok"},
        "sub-call",
        None,
    )
    assert callbacks.post_calls == [(tool_name, True, "")]


@pytest.mark.asyncio
async def test_subagent_read_completion_is_not_emitted_in_event_stream():
    import claude_agent_sdk as sdk

    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    parent_read = _assistant(_tool_use("toolu_parent_read", "Read", {"file_path": "/parent"}))
    subagent_read = sdk.AssistantMessage(
        content=[_tool_use("toolu_sub_read", "Read", {"file_path": "/sub"})],
        model="claude-test",
        parent_tool_use_id="toolu_parent_agent",
    )
    subagent_write = sdk.AssistantMessage(
        content=[_tool_use("toolu_sub_write", "Write", {"file_path": "/sub"})],
        model="claude-test",
        parent_tool_use_id="toolu_parent_agent",
    )
    parent_result = sdk.UserMessage(
        content=[_tool_result("toolu_parent_read", "parent contents")]
    )
    subagent_read_result = sdk.UserMessage(
        content=[_tool_result("toolu_sub_read", "sub contents")],
        parent_tool_use_id="toolu_parent_agent",
    )
    subagent_write_result = sdk.UserMessage(
        content=[_tool_result("toolu_sub_write", "written")],
        parent_tool_use_id="toolu_parent_agent",
    )

    await session._consume(
        _StreamClient(
            parent_read,
            subagent_read,
            subagent_write,
            parent_result,
            subagent_read_result,
            subagent_write_result,
        ),
        callbacks,
    )

    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert {event.tool_call_id for event in completes} == {
        "toolu_parent_read",
        "toolu_sub_read",
        "toolu_sub_write",
    }
    starts = _events(callbacks, KIND_TOOL_START)
    assert {event.tool_call_id for event in starts} == {
        "toolu_parent_read",
        "toolu_sub_read",
        "toolu_sub_write",
    }
    model_steps = _events(callbacks, KIND_MODEL_STEP_STARTED)
    assert len(model_steps) == 1


@pytest.mark.asyncio
async def test_can_use_tool_permission_channel_honors_host_denial_without_local_release():
    params, runtime = _runtime()
    session = ClaudeAgentSession("sess-release", params, runtime)
    callbacks = RecordingCallbacks(allow=True)
    session._callbacks = callbacks
    hook = await session._on_pre_tool_use(
        {"tool_name": "Bash", "tool_input": {"command": "ls"}}, "tool-1", None
    )
    assert hook["hookSpecificOutput"]["permissionDecision"] == "allow"
    assert callbacks.pre_calls == [("Bash", {"command": "ls"})]

    callbacks._allow = False
    context = type("Ctx", (), {"tool_use_id": "tool-1"})()
    permission = await session._allow_after_pre_hook("Bash", {"command": "ls"}, context)
    assert permission.behavior == "deny"
    assert callbacks.post_calls == []
    assert callbacks.pre_observations[-1]["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION
    assert callbacks.pre_observations[-1]["tool_call_id"] == "tool-1"


@pytest.mark.asyncio
async def test_pre_tool_use_forwards_host_decision_with_deny_reason():
    _, runtime = _runtime()
    params = open_params(provider=provider_config(bearer="sk-ant-secret"))
    session = ClaudeAgentSession("sess-2", params, runtime)
    from conftest import RecordingCallbacks

    callbacks = RecordingCallbacks(allow=False)
    session._callbacks = callbacks
    hook = await session._on_pre_tool_use({"tool_name": "Bash", "tool_input": {"command": "ls"}}, "c1", None)
    assert hook["hookSpecificOutput"]["permissionDecision"] == "deny"
    assert "denied by host" in hook["hookSpecificOutput"]["permissionDecisionReason"]
    assert callbacks.pre_calls == [("Bash", {"command": "ls"})]


@pytest.mark.asyncio
async def test_host_tool_names_skip_hooks_to_avoid_double_interception():
    host = _host_tool()
    _, runtime = _runtime(host_tools=[host], host_tool_namespace="acme_ops")
    params = open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        host_tools=[host],
        host_tool_namespace="acme_ops",
    )
    session = ClaudeAgentSession("sess-3", params, runtime)
    from conftest import RecordingCallbacks

    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    qualified = HostToolNamespace("acme_ops").qualify("sofa_complete_work")
    assert session._should_skip_hook(qualified) is True
    assert session._should_skip_hook("mcp__nib_host__sofa_complete_work") is False
    await session._on_pre_tool_use({"tool_name": qualified, "tool_input": {}}, "c", None)
    await session._on_post_tool_use({"tool_name": qualified}, "c", None)
    assert callbacks.pre_calls == []
    assert callbacks.post_calls == []
    assert callbacks.events == []


@pytest.mark.asyncio
async def test_host_tool_bridge_routes_to_active_turn_callbacks():
    _, runtime = _runtime(host_tools=[_host_tool("sofa_checkpoint")])
    params = open_params(provider=provider_config(bearer="sk-ant-secret"), host_tools=[_host_tool("sofa_checkpoint")])
    session = ClaudeAgentSession("sess-4", params, runtime)
    from conftest import RecordingCallbacks

    callbacks = RecordingCallbacks(host_result='{"ok":true,"step":"a"}')
    session._bridge.bind(callbacks)
    handler = session._bridge.make_handler("sofa_checkpoint")
    result = await handler({"completed": ["a"]})
    assert result["is_error"] is False
    assert "step" in result["content"][0]["text"]
    assert callbacks.host_calls == [("sofa_checkpoint", {"completed": ["a"]})]
    assert callbacks.host_call_ids == [""]
    assert callbacks.pre_calls == []
    assert callbacks.post_calls == []
    assert callbacks.events == []

    session._bridge.bind(None)
    unbound = await handler({})
    assert unbound["is_error"] is True


@pytest.mark.asyncio
async def test_post_tool_use_failure_reports_error_to_host_without_emitting_events():
    params = open_params(provider=provider_config(bearer="sk-ant-secret"))
    _, runtime = _runtime()
    session = ClaudeAgentSession("sess-5", params, runtime)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    await session._on_post_tool_use_failure(
        {"tool_name": "Bash", "tool_input": {"command": "x"}, "error": "boom sk-ant-api03-REALSECRETVALUE00"},
        "c9",
        None,
    )
    assert callbacks.post_calls == [("Bash", False, "boom [REDACTED]")]
    assert callbacks.post_observations[0]["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK
    assert callbacks.post_observations[0]["arguments_json"]
    assert callbacks.events == []


def test_restore_host_tool_name_uses_the_dynamic_namespace():
    assert restore_host_tool_name("mcp__nib_host__sofa_request_decision") == "sofa_request_decision"
    assert restore_host_tool_name("mcp__acme__sofa_request_decision", "acme") == "sofa_request_decision"
    assert restore_host_tool_name("mcp__legacy__sofa_request_decision", "acme") == "mcp__legacy__sofa_request_decision"
    assert restore_host_tool_name("Bash") == "Bash"


# --------------------------------------------------------------- tool observability
def _assistant(*blocks) -> object:
    import claude_agent_sdk as sdk

    return sdk.AssistantMessage(content=list(blocks), model="claude-test")


def _tool_use(tool_use_id: str, name: str, tool_input: dict) -> object:
    import claude_agent_sdk as sdk

    return sdk.ToolUseBlock(id=tool_use_id, name=name, input=tool_input)


def _tool_result(tool_use_id: str, content, *, is_error: bool = False) -> object:
    import claude_agent_sdk as sdk

    return sdk.ToolResultBlock(tool_use_id=tool_use_id, content=content, is_error=is_error)


class _StreamClient:
    """Minimal receive_response iterator over pre-built SDK messages."""

    def __init__(self, *messages: object) -> None:
        self.messages = list(messages)

    async def receive_response(self):
        for message in self.messages:
            yield message


class _ContextProbeClient:
    """Fake connected client with a controllable get_context_usage() probe."""

    def __init__(self, probe_results=None, messages=None) -> None:
        self._probe_results = list(probe_results or [])
        self._messages = list(messages or [])
        self.probe_calls = 0
        self.queries: list[str] = []

    async def get_context_usage(self):
        self.probe_calls += 1
        if not self._probe_results:
            return None
        result = self._probe_results.pop(0)
        if isinstance(result, BaseException):
            raise result
        return result

    async def query(self, prompt: str) -> None:
        self.queries.append(prompt)

    async def receive_response(self):
        for message in self._messages:
            yield message


def _tool_session(
    *, host_tools=(), harness_options=None, scrubber=None, **param_overrides
):
    params = open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        host_tools=list(host_tools),
        harness_options=harness_options or {},
        **param_overrides,
    )
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    runtime = build_claude_runtime(params, resolution, "http://127.0.0.1:1/s/cap", scrubber=scrubber)
    from sofa_harness_claude.scrub import Scrubber

    session = ClaudeAgentSession("sess-tool", params, runtime, scrubber=scrubber or Scrubber())
    return session


def _events(callbacks, kind: int):
    return [event for event in callbacks.events if event.kind == kind]


KIND_TOOL_START = harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START
KIND_TOOL_COMPLETE = harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
KIND_SHELL_OUTPUT = harness_pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT
KIND_CONTEXT_PRESSURE = harness_pb2.SESSION_EVENT_KIND_CONTEXT_PRESSURE
KIND_COMPACTION_COMPLETED = harness_pb2.SESSION_EVENT_KIND_COMPACTION_COMPLETED
KIND_MODEL_STEP_STARTED = harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED


def _assistant_with_usage(*, usage, parent_tool_use_id=None):
    import claude_agent_sdk as sdk

    return sdk.AssistantMessage(
        content=[],
        model="claude-test",
        parent_tool_use_id=parent_tool_use_id,
        usage=usage,
    )


def _result_message(*, usage):
    import claude_agent_sdk as sdk

    return sdk.ResultMessage(
        subtype="success",
        duration_ms=1,
        duration_api_ms=1,
        is_error=False,
        num_turns=3,
        session_id="sess-tool",
        usage=usage,
    )


@pytest.mark.asyncio
async def test_single_step_context_pressure_ignores_result_message_cumulative_sum():
    params, runtime = _runtime(
        context_window_tokens=1000000,
        auto_compact_token_limit=800000,
    )
    session = ClaudeAgentSession("sess-pressure", params, runtime)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks

    step_usage = {"input_tokens": 5000, "cache_read_input_tokens": 90000}
    cumulative_usage = {"input_tokens": 15000, "cache_read_input_tokens": 270000}
    await session._consume(
        _StreamClient(
            _assistant_with_usage(usage=step_usage),
            _assistant_with_usage(usage=step_usage),
            _assistant_with_usage(usage=step_usage),
            _result_message(usage=cumulative_usage),
        ),
        callbacks,
    )

    pressures = _events(callbacks, KIND_CONTEXT_PRESSURE)
    assert [event.context_pressure.current_context_tokens for event in pressures] == [
        95000,
        95000,
        95000,
    ]
    assert max(event.context_pressure.current_context_tokens for event in pressures) == 95000
    assert all(event.context_pressure.current_context_tokens != 275000 for event in pressures)
    assert pressures[0].context_pressure.known is True
    assert pressures[0].context_pressure.reported_window_tokens == 1000000
    assert pressures[0].context_pressure.effective_auto_compact_limit == 800000
    assert pressures[0].context_pressure.fill_ratio == pytest.approx(95000 / 800000)

    usage_events = _events(callbacks, harness_pb2.SESSION_EVENT_KIND_ASSISTANT_USAGE)
    assert len(usage_events) == 1
    assert usage_events[0].usage.cache_read_tokens == 270000


@pytest.mark.asyncio
async def test_subagent_parent_tool_use_id_filtered_from_context_pressure():
    params, runtime = _runtime(
        context_window_tokens=1000000,
        auto_compact_token_limit=800000,
    )
    session = ClaudeAgentSession("sess-subagent", params, runtime)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks

    await session._consume(
        _StreamClient(
            _assistant_with_usage(
                usage={"input_tokens": 80000, "cache_read_input_tokens": 100000}
            ),
            _assistant_with_usage(
                parent_tool_use_id="toolu_sub1",
                usage={"input_tokens": 2000, "cache_read_input_tokens": 10000},
            ),
        ),
        callbacks,
    )

    pressures = _events(callbacks, KIND_CONTEXT_PRESSURE)
    assert [event.context_pressure.current_context_tokens for event in pressures] == [180000]


def test_auto_compact_window_env_injected():
    params, runtime = _runtime(
        context_window_tokens=1000000,
        auto_compact_token_limit=800000,
    )
    assert runtime.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == "800000"
    assert runtime.options.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == "800000"
    assert runtime.reported_window_tokens == 1000000
    assert runtime.effective_auto_compact_limit == 800000

    _, window_only = _runtime(context_window_tokens=1000000)
    assert window_only.options.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == "1000000"
    assert window_only.effective_auto_compact_limit == 950000

    _, options_fallback = _runtime(
        harness_options={"context_window": 500000, "auto_compact_token_limit": 400000}
    )
    assert options_fallback.options.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == "400000"
    assert options_fallback.effective_auto_compact_limit == 400000

    _, env_fallback = _runtime(harness_env={"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "300000"})
    assert env_fallback.effective_auto_compact_limit == 300000
    assert env_fallback.reported_window_tokens == 300000

    _, unknown = _runtime()
    assert unknown.effective_auto_compact_limit == 0
    assert "CLAUDE_CODE_AUTO_COMPACT_WINDOW" not in unknown.options.env


def test_resolve_claude_compact_limits_precedence():
    params = open_params(
        context_window_tokens=1000000,
        auto_compact_token_limit=800000,
        harness_options={"context_window": 500000, "auto_compact_token_limit": 400000},
        harness_env={"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "300000"},
    )
    window, effective, env = resolve_claude_compact_limits(params)
    assert window == 1000000
    assert effective == 800000
    assert env == {"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "800000"}


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("usage", "expected_window", "expected_limit"),
    [
        (
            {"rawMaxTokens": 1000000, "maxTokens": 960000, "autoCompactThreshold": 780000},
            1000000,
            780000,
        ),
        (
            {"maxTokens": 960000, "autoCompactThreshold": 720000},
            960000,
            720000,
        ),
    ],
    ids=["raw-max-tokens", "max-tokens-fallback"],
)
async def test_context_usage_probe_populates_unconfigured_limits_on_first_turn(
    usage, expected_window, expected_limit
):
    session = _tool_session()
    client = _ContextProbeClient(
        [usage],
        messages=[_assistant_with_usage(usage={"input_tokens": 1000})],
    )
    session._client = client
    callbacks = RecordingCallbacks()

    await session.run_turn("turn-1", "go", callbacks)
    await session.run_turn("turn-2", "go", RecordingCallbacks())

    assert client.probe_calls == 1
    assert session.runtime.reported_window_tokens == expected_window
    assert session.runtime.effective_auto_compact_limit == expected_limit
    pressures = _events(callbacks, KIND_CONTEXT_PRESSURE)
    assert len(pressures) == 1
    assert pressures[0].context_pressure.known is True
    assert pressures[0].context_pressure.reported_window_tokens == expected_window
    assert pressures[0].context_pressure.effective_auto_compact_limit == expected_limit
    assert pressures[0].context_pressure.fill_ratio == pytest.approx(1000 / expected_limit)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("configured_limit", "cli_threshold", "expected_limit"),
    [
        (850000, 780000, 780000),
        (650000, 780000, 650000),
    ],
    ids=["cli-lower-wins", "configured-lower-wins"],
)
async def test_context_usage_probe_minimizes_configured_compact_limit(
    configured_limit, cli_threshold, expected_limit
):
    session = _tool_session(
        context_window_tokens=1000000,
        auto_compact_token_limit=configured_limit,
    )
    client = _ContextProbeClient(
        [{"rawMaxTokens": 1000000, "maxTokens": 960000, "autoCompactThreshold": cli_threshold}],
        messages=[_assistant_with_usage(usage={"input_tokens": 1000})],
    )
    session._client = client
    callbacks = RecordingCallbacks()

    await session.run_turn("turn-1", "go", callbacks)

    assert client.probe_calls == 1
    assert session.runtime.reported_window_tokens == 1000000
    assert session.runtime.effective_auto_compact_limit == expected_limit
    assert session.runtime.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == str(configured_limit)
    pressures = _events(callbacks, KIND_CONTEXT_PRESSURE)
    assert pressures[0].context_pressure.effective_auto_compact_limit == expected_limit


@pytest.mark.asyncio
async def test_context_usage_probe_timeout_is_silent_and_cached(monkeypatch):
    import asyncio

    import sofa_harness_claude.sdk_backend as sdk_backend

    real_wait_for = asyncio.wait_for
    observed_timeouts: list[float] = []

    async def fake_wait_for(awaitable, timeout):
        code = getattr(awaitable, "cr_code", None)
        if getattr(code, "co_name", "") == "get_context_usage":
            observed_timeouts.append(timeout)
            awaitable.close()
            raise asyncio.TimeoutError()
        return await real_wait_for(awaitable, timeout)

    monkeypatch.setattr(sdk_backend.asyncio, "wait_for", fake_wait_for)
    session = _tool_session()
    client = _ContextProbeClient(
        [],
        messages=[_assistant_with_usage(usage={"input_tokens": 1000})],
    )
    session._client = client
    callbacks = RecordingCallbacks()

    await session.run_turn("turn-1", "go", callbacks)
    await session.run_turn("turn-2", "go", RecordingCallbacks())

    assert observed_timeouts == [5.0]
    assert session.runtime.reported_window_tokens == 0
    assert session.runtime.effective_auto_compact_limit == 0
    pressures = _events(callbacks, KIND_CONTEXT_PRESSURE)
    assert pressures[0].context_pressure.known is False


@pytest.mark.asyncio
async def test_context_usage_probe_ignores_exceptions_and_non_positive_values():
    session = _tool_session()
    client = _ContextProbeClient(
        [RuntimeError("probe unavailable")],
        messages=[_assistant_with_usage(usage={"input_tokens": 1000})],
    )
    session._client = client
    callbacks = RecordingCallbacks()

    await session.run_turn("turn-1", "go", callbacks)

    assert session.runtime.reported_window_tokens == 0
    assert session.runtime.effective_auto_compact_limit == 0
    assert _events(callbacks, KIND_CONTEXT_PRESSURE)[0].context_pressure.known is False

    non_positive_session = _tool_session()
    non_positive_client = _ContextProbeClient(
        [{"rawMaxTokens": 0, "maxTokens": -5, "autoCompactThreshold": "not-a-number"}],
        messages=[_assistant_with_usage(usage={"input_tokens": 1000})],
    )
    non_positive_session._client = non_positive_client
    non_positive_callbacks = RecordingCallbacks()

    await non_positive_session.run_turn("turn-1", "go", non_positive_callbacks)

    assert non_positive_client.probe_calls == 1
    assert non_positive_session.runtime.reported_window_tokens == 0
    assert non_positive_session.runtime.effective_auto_compact_limit == 0
    assert (
        _events(non_positive_callbacks, KIND_CONTEXT_PRESSURE)[0].context_pressure.known
        is False
    )


def test_extract_single_step_context_tokens_supports_dict_and_objects():
    assert extract_single_step_context_tokens(None) == 0
    assert (
        extract_single_step_context_tokens(
            {
                "input_tokens": 1,
                "cache_creation_input_tokens": 2,
                "cache_read_input_tokens": 3,
            }
        )
        == 6
    )

    class Usage:
        input_tokens = 4
        cache_creation_input_tokens = 5
        cache_read_input_tokens = 6

    assert extract_single_step_context_tokens(Usage()) == 15


@pytest.mark.asyncio
async def test_post_compact_emits_compaction_completed_once():
    import claude_agent_sdk as sdk

    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    compact_boundary = sdk.SystemMessage(subtype="compact_boundary", data={})

    await session._consume(_StreamClient(compact_boundary), callbacks)
    await session._on_post_compact({}, None, None)

    events = _events(callbacks, KIND_COMPACTION_COMPLETED)
    assert len(events) == 1
    assert events[0].text == "claude context compaction completed"

    session_hook_first = _tool_session()
    callbacks_hook_first = RecordingCallbacks()
    session_hook_first._callbacks = callbacks_hook_first
    await session_hook_first._on_post_compact({}, None, None)
    await session_hook_first._consume(_StreamClient(compact_boundary), callbacks_hook_first)
    assert len(_events(callbacks_hook_first, KIND_COMPACTION_COMPLETED)) == 1

    client = session_hook_first._client_options()
    assert "PostCompact" in client.options.hooks


def test_tool_category_classification_and_command_preview():
    for tool_name in ("Read", "NotebookRead", "Glob", "Grep", "LS"):
        assert classify_claude_tool(tool_name, {}) == (harness_pb2.TOOL_CATEGORY_READ, "")
    for tool_name in ("Write", "Edit", "MultiEdit", "NotebookEdit", "NotebookWrite"):
        assert classify_claude_tool(tool_name, {}) == (harness_pb2.TOOL_CATEGORY_WRITE, "")
    assert classify_claude_tool("Bash", {"command": "ls -la"}) == (
        harness_pb2.TOOL_CATEGORY_EXEC,
        "ls -la",
    )
    category, preview = classify_claude_tool("Bash", {"command": "x" * 5000})
    assert category == harness_pb2.TOOL_CATEGORY_EXEC
    assert len(preview) == 4096
    assert classify_claude_tool("Bash", None) == (harness_pb2.TOOL_CATEGORY_EXEC, "")
    assert classify_claude_tool("mcp__external__tool", {}) == (
        harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        "",
    )


@pytest.mark.asyncio
async def test_tool_category_and_post_tool_additional_context():
    session = _tool_session()
    callbacks = RecordingCallbacks(post_context="respect the read quota")
    session._callbacks = callbacks

    bash_hook = await session._on_pre_tool_use(
        {"tool_name": "Bash", "tool_input": {"command": "ls -la"}}, "toolu_bash", None
    )
    edit_hook = await session._on_pre_tool_use(
        {"tool_name": "Edit", "tool_input": {"file_path": "/tmp/a.py"}}, "toolu_edit", None
    )
    read_hook = await session._on_pre_tool_use(
        {"tool_name": "Read", "tool_input": {"file_path": "/tmp/a.py"}}, "toolu_read", None
    )
    assert bash_hook["hookSpecificOutput"]["permissionDecision"] == "allow"
    assert edit_hook["hookSpecificOutput"]["permissionDecision"] == "allow"
    assert read_hook["hookSpecificOutput"]["permissionDecision"] == "allow"
    assert callbacks.pre_meta_calls == [
        (harness_pb2.TOOL_CATEGORY_EXEC, "ls -la"),
        (harness_pb2.TOOL_CATEGORY_WRITE, ""),
        (harness_pb2.TOOL_CATEGORY_READ, ""),
    ]

    post_hook = await session._on_post_tool_use(
        {
            "tool_name": "Bash",
            "tool_input": {"command": "ls -la"},
            "tool_response": {"stdout": "ok"},
        },
        "toolu_bash",
        None,
    )
    assert post_hook == {
        "hookSpecificOutput": {
            "hookEventName": "PostToolUse",
            "additionalContext": "respect the read quota",
        }
    }

    callbacks._post_context = ""
    assert await session._on_post_tool_use(
        {"tool_name": "Read", "tool_response": "ok"}, "toolu_read", None
    ) == {}

    callbacks._post_context = "read quota low"
    assert await session._on_post_tool_use_failure(
        {"tool_name": "Bash", "error": "exit status 1"}, "toolu_bash_fail", None
    ) == {
        "hookSpecificOutput": {
            "hookEventName": "PostToolUseFailure",
            "additionalContext": "read quota low",
        }
    }

    callbacks._post_context = ""
    assert await session._on_post_tool_use_failure(
        {"tool_name": "Read", "error": "boom"}, "toolu_read_fail", None
    ) == {}


class _HostReconcileCallbacks(RecordingCallbacks):
    """Mimics the host turn loop's post-tool hook reconciliation.

    The host runs its post-tool hook from a TOOL_EXECUTION_COMPLETE event only
    when no explicit PostToolUseRequest has completed that call yet, and it
    discards the context returned by that fallback. An explicit request marks
    the call completed before delivering its acknowledgement.
    """

    def __init__(self, advisories: dict[str, str] | None = None) -> None:
        super().__init__()
        self.order: list[tuple[str, str]] = []
        self._completed: set[str] = set()
        self._advisories = dict(advisories or {})

    async def post_tool_use(
        self, tool_call_id, tool_name, succeeded, error_message, **kwargs
    ):
        self.order.append(("post_ack", tool_call_id))
        self.post_calls.append((tool_name, succeeded, error_message))
        self.post_observations.append(
            {
                "tool_call_id": tool_call_id,
                "tool_name": tool_name,
                "succeeded": succeeded,
                "error_message": error_message,
                **kwargs,
            }
        )
        self._completed.add(tool_call_id)
        return self._advisories.pop(tool_call_id, "")

    async def emit_event(self, event):
        await super().emit_event(event)
        if event.kind != KIND_TOOL_COMPLETE:
            return
        self.order.append(("complete", event.tool_call_id))
        if event.tool_call_id in self._completed:
            return
        self._completed.add(event.tool_call_id)
        self._advisories.pop(event.tool_call_id, "")


@pytest.mark.asyncio
async def test_post_tool_ack_precedes_complete_event_and_preserves_one_time_advisory():
    session = _tool_session()
    callbacks = _HostReconcileCallbacks({"toolu_read": "budget tail"})
    session._callbacks = callbacks

    hook = await session._on_post_tool_use(
        {"tool_name": "Read", "tool_response": "contents"}, "toolu_read", None
    )

    assert hook == {
        "hookSpecificOutput": {
            "hookEventName": "PostToolUse",
            "additionalContext": "budget tail",
        }
    }
    assert callbacks.order == [("post_ack", "toolu_read")]
    assert callbacks.post_calls == [("Read", True, "")]
    assert callbacks.post_observations[0]["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK
    await session._consume(
        _StreamClient(_user_message(_tool_result("toolu_read", "contents"))), callbacks
    )
    assert callbacks.order == [
        ("post_ack", "toolu_read"),
        ("post_ack", "toolu_read"),
        ("complete", "toolu_read"),
    ]
    assert callbacks.post_observations[-1]["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM


@pytest.mark.asyncio
async def test_failed_post_tool_ack_precedes_complete_event_and_returns_context():
    session = _tool_session()
    callbacks = _HostReconcileCallbacks(
        {"toolu_fail": "read quota low sk-ant-api03-REALSECRETVALUE00"}
    )
    session._callbacks = callbacks

    hook = await session._on_post_tool_use_failure(
        {"tool_name": "Bash", "error": "exit status 1"}, "toolu_fail", None
    )

    assert hook == {
        "hookSpecificOutput": {
            "hookEventName": "PostToolUseFailure",
            "additionalContext": "read quota low [REDACTED]",
        }
    }
    assert callbacks.order == [("post_ack", "toolu_fail")]
    assert callbacks.post_calls == [("Bash", False, "exit status 1")]
    assert callbacks.post_observations[0]["channel"] == harness_pb2.OBSERVATION_CHANNEL_HOOK
    await session._consume(
        _StreamClient(
            _user_message(_tool_result("toolu_fail", "exit status 1", is_error=True))
        ),
        callbacks,
    )
    assert callbacks.order == [
        ("post_ack", "toolu_fail"),
        ("post_ack", "toolu_fail"),
        ("complete", "toolu_fail"),
    ]


@pytest.mark.asyncio
async def test_bash_tool_emits_start_complete_and_shell_output():
    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    message = _assistant(_tool_use("toolu_bash", "Bash", {"command": "ls -la"}))
    await session._consume(
        _StreamClient(
            message,
            _user_message(_tool_result("toolu_bash", "total 0\nfile.txt\n")),
        ),
        callbacks,
    )

    starts = _events(callbacks, KIND_TOOL_START)
    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert len(starts) == 1
    assert starts[0].tool_call_id == "toolu_bash"
    assert starts[0].tool_name == "Bash"
    assert starts[0].text == "ls -la"
    assert json.loads(starts[0].arguments_json) == {"command": "ls -la"}
    assert len(completes) == 1
    assert completes[0].tool_call_id == "toolu_bash"
    assert completes[0].tool_name == ""
    assert "file.txt" in completes[0].text
    assert completes[0].error_message == ""
    assert _events(callbacks, KIND_SHELL_OUTPUT) == []
    await session._on_post_tool_use(
        {
            "tool_name": "Bash",
            "tool_input": {"command": "ls -la"},
            "tool_response": {"stdout": "total 0\nfile.txt\n"},
        },
        "toolu_bash",
        None,
    )
    shells = _events(callbacks, KIND_SHELL_OUTPUT)
    assert len(shells) == 1
    assert shells[0].tool_call_id == "toolu_bash"
    assert shells[0].tool_name == "Bash"
    assert "file.txt" in shells[0].text


def _user_message(*blocks) -> object:
    import claude_agent_sdk as sdk

    return sdk.UserMessage(content=list(blocks))


@pytest.mark.asyncio
async def test_read_tool_start_summarizes_the_file_path_and_truncates_results():
    from sofa_harness_claude.sdk_backend import TOOL_RESULT_SUMMARY_MAX_CHARS

    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    big = "x" * (TOOL_RESULT_SUMMARY_MAX_CHARS * 4)
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_read", "Read", {"file_path": "/tmp/a.txt"})),
            _user_message(_tool_result("toolu_read", big)),
        ),
        callbacks,
    )

    starts = _events(callbacks, KIND_TOOL_START)
    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert starts[0].text == "/tmp/a.txt"
    assert len(starts) == 1 and len(completes) == 1
    assert completes[0].text.startswith("xxx")
    assert len(completes[0].text) <= TOOL_RESULT_SUMMARY_MAX_CHARS
    assert _events(callbacks, KIND_SHELL_OUTPUT) == []


@pytest.mark.asyncio
async def test_stateless_hooks_and_stream_forward_observations_without_local_dedupe():
    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    await session._consume(
        _StreamClient(_assistant(_tool_use("toolu_hook", "Bash", {"command": "echo hi"}))),
        callbacks,
    )
    # Hook and stream channels both forward their observations to the host;
    # local dedupe is deliberately absent (TurnGate owns reconciliation).
    await session._on_pre_tool_use(
        {"tool_name": "Bash", "tool_input": {"command": "echo hi"}}, "toolu_hook", None
    )
    await session._on_post_tool_use(
        {
            "tool_name": "Bash",
            "tool_input": {"command": "echo hi"},
            "tool_response": {"stdout": "hi\n"},
        },
        "toolu_hook",
        None,
    )
    await session._consume(_StreamClient(_user_message(_tool_result("toolu_hook", "hi\n"))), callbacks)

    assert len(_events(callbacks, KIND_TOOL_START)) == 1
    assert len(_events(callbacks, KIND_TOOL_COMPLETE)) == 1
    assert len(_events(callbacks, KIND_SHELL_OUTPUT)) == 1
    assert [obs["channel"] for obs in callbacks.pre_observations] == [
        harness_pb2.OBSERVATION_CHANNEL_STREAM,
        harness_pb2.OBSERVATION_CHANNEL_HOOK,
    ]
    assert [obs["channel"] for obs in callbacks.post_observations] == [
        harness_pb2.OBSERVATION_CHANNEL_HOOK,
        harness_pb2.OBSERVATION_CHANNEL_STREAM,
    ]


@pytest.mark.asyncio
async def test_stream_tool_result_error_emits_complete_with_error_message():
    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_fail", "Read", {"file_path": "/tmp/x"})),
            _user_message(
                _tool_result("toolu_fail", "cannot read sk-ant-api03-REALSECRETVALUE00", is_error=True)
            ),
        ),
        callbacks,
    )

    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert len(completes) == 1
    assert completes[0].tool_call_id == "toolu_fail"
    assert completes[0].tool_name == ""
    assert completes[0].error_message == "cannot read [REDACTED]"
    assert completes[0].text == ""
    assert callbacks.post_observations[-1]["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM
    assert callbacks.post_observations[-1]["succeeded"] is False
    assert _events(callbacks, KIND_SHELL_OUTPUT) == []


@pytest.mark.asyncio
async def test_host_mcp_tool_emits_restored_start_and_complete_once():
    host = _host_tool("sofa_checkpoint")
    session = _tool_session(host_tools=[host])
    callbacks = RecordingCallbacks(host_result='{"ok":true}')
    session._callbacks = callbacks
    session._bridge.bind(callbacks)
    # The CLI first streams the assistant ToolUseBlock, then invokes the
    # in-process MCP handler (which has no tool_use_id of its own), and the
    # tool result block arrives in the same response stream.
    handler = session._bridge.make_handler("sofa_checkpoint")
    result = await handler({"completed": ["a"]})
    assert result["is_error"] is False
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_host", "mcp__nib_host__sofa_checkpoint", {"completed": ["a"]})),
            _user_message(_tool_result("toolu_host", '{"ok":true}')),
        ),
        callbacks,
    )

    starts = _events(callbacks, KIND_TOOL_START)
    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert len(starts) == 1
    assert starts[0].tool_call_id == "toolu_host"
    assert starts[0].tool_name == "sofa_checkpoint"
    assert "completed" in starts[0].text
    assert len(completes) == 1
    assert completes[0].tool_call_id == "toolu_host"
    assert completes[0].tool_name == ""
    assert completes[0].error_message == ""
    # v2 forbids PreToolUse/PostToolUse RPCs for registered host tools.
    assert [
        obs
        for obs in callbacks.post_observations
        if obs["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM
    ] == []
    assert _events(callbacks, KIND_SHELL_OUTPUT) == []


@pytest.mark.asyncio
async def test_host_mcp_tool_failure_carries_handler_error():
    host = _host_tool()
    session = _tool_session(host_tools=[host])
    callbacks = RecordingCallbacks()
    callbacks._host_result = ""

    async def failing_host_tool(tool_call_id, tool_name, arguments_json):
        import json as _json

        callbacks.host_calls.append((tool_name, _json.loads(arguments_json or b"{}")))
        return harness_pb2.InvokeHostToolResponse(handler_error="handler exploded")

    callbacks.invoke_host_tool = failing_host_tool  # type: ignore[method-assign]
    session._callbacks = callbacks
    session._bridge.bind(callbacks)
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_host_fail", "mcp__nib_host__sofa_complete_work", {"summary": "s"})),
            _user_message(_tool_result("toolu_host_fail", "handler exploded", is_error=True)),
        ),
        callbacks,
    )
    handler = session._bridge.make_handler("sofa_complete_work")
    result = await handler({"summary": "s"})
    assert result["is_error"] is True

    starts = _events(callbacks, KIND_TOOL_START)
    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert len(starts) == 1 and len(completes) == 1
    assert completes[0].tool_call_id == "toolu_host_fail"
    assert completes[0].error_message == "handler exploded"
    assert _events(callbacks, KIND_SHELL_OUTPUT) == []


@pytest.mark.asyncio
async def test_tool_events_scrub_commands_arguments_and_output():
    from sofa_harness_claude.scrub import Scrubber

    scrubber = Scrubber()
    scrubber.register("sup3rsecretvalue")
    session = _tool_session(scrubber=scrubber)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_secret", "Bash", {"command": "echo sup3rsecretvalue"})),
            _user_message(_tool_result("toolu_secret", "sup3rsecretvalue\n")),
        ),
        callbacks,
    )

    start = _events(callbacks, KIND_TOOL_START)[0]
    complete = _events(callbacks, KIND_TOOL_COMPLETE)[0]
    assert "sup3rsecretvalue" not in start.text
    assert "[REDACTED]" in start.text
    assert "sup3rsecretvalue" not in start.arguments_json.decode()
    assert "sup3rsecretvalue" not in complete.text
    await session._on_post_tool_use(
        {
            "tool_name": "Bash",
            "tool_input": {"command": "echo sup3rsecretvalue"},
            "tool_response": {"stdout": "sup3rsecretvalue\n"},
        },
        "toolu_secret",
        None,
    )
    shell = _events(callbacks, KIND_SHELL_OUTPUT)[0]
    assert "sup3rsecretvalue" not in shell.text
    assert "[REDACTED]" in shell.text


@pytest.mark.asyncio
async def test_bash_shell_output_is_truncated():
    from sofa_harness_claude.sdk_backend import TOOL_SHELL_OUTPUT_MAX_CHARS

    session = _tool_session()
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    output = "y" * (TOOL_SHELL_OUTPUT_MAX_CHARS * 3)
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_long", "Bash", {"command": "cat big"})),
            _user_message(_tool_result("toolu_long", output)),
        ),
        callbacks,
    )
    assert _events(callbacks, KIND_SHELL_OUTPUT) == []
    await session._on_post_tool_use(
        {
            "tool_name": "Bash",
            "tool_input": {"command": "cat big"},
            "tool_response": {"stdout": output},
        },
        "toolu_long",
        None,
    )
    shell = _events(callbacks, KIND_SHELL_OUTPUT)[0]
    assert len(shell.text) <= TOOL_SHELL_OUTPUT_MAX_CHARS


@pytest.mark.asyncio
async def test_host_mcp_retry_never_forges_tool_ids_or_local_events():
    host = _host_tool("sofa_checkpoint")
    session = _tool_session(host_tools=[host])
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    session._bridge.bind(callbacks)
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_retry", "mcp__nib_host__sofa_checkpoint", {"completed": ["a"]})),
            _user_message(_tool_result("toolu_retry", '{"ok":true}')),
        ),
        callbacks,
    )
    handler = session._bridge.make_handler("sofa_checkpoint")
    await handler({"completed": ["a"]})
    await handler({"completed": ["a"]})  # CLI-level retry of the same tool call

    starts = _events(callbacks, KIND_TOOL_START)
    completes = _events(callbacks, KIND_TOOL_COMPLETE)
    assert len(starts) == 1 and len(completes) == 1
    assert starts[0].tool_call_id == "toolu_retry"
    assert completes[0].tool_call_id == "toolu_retry"
    assert callbacks.host_call_ids == ["", ""]


# ------------------------------------------------------------------------- bundler
def _bundler_module():
    import importlib.util
    import pathlib

    path = pathlib.Path(__file__).resolve().parent.parent / "scripts" / "build_linux_bundle.py"
    spec = importlib.util.spec_from_file_location("build_linux_bundle", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_bundler_zip_preserves_the_execute_bit_for_every_runtime_entry(tmp_path):
    import stat
    import zipfile

    bundler = _bundler_module()
    root = tmp_path / "bundle"
    for relative in (
        "sofa-harness-claude",
        "run_plugin.py",
        "python/bin/python3.12",
        "lib/site-packages/claude_agent_sdk/_bundled/claude",
        "lib/site-packages/claude_agent_sdk/__init__.py",
    ):
        target = root / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text("x", encoding="utf-8")

    archive_path = bundler.write_executable_zip(root, tmp_path / "release.zip", "linux")

    with zipfile.ZipFile(archive_path) as archive:
        modes = {info.filename: (info.create_system, info.external_attr >> 16) for info in archive.infolist()}

    executable = {
        "sofa-harness-claude",
        "python/bin/python3.12",
        "lib/site-packages/claude_agent_sdk/_bundled/claude",
    }
    for name, (create_system, mode) in modes.items():
        # create_system=3 is what makes unzip honour the mode bits on NTFS.
        assert create_system == 3, name
        expected = 0o100755 if name in executable else 0o100644
        assert mode == expected, name
        assert stat.S_IMODE(mode) == (0o755 if name in executable else 0o644)


def test_bundler_refuses_a_symlinked_bundle(tmp_path):
    root = tmp_path / "bundle"
    (root / "lib").mkdir(parents=True)
    (root / "real.py").write_text("x", encoding="utf-8")
    (root / "lib" / "link.py").symlink_to(root / "real.py")

    bundler = _bundler_module()
    with pytest.raises(bundler.BundleError, match="symlink"):
        bundler.write_executable_zip(root, tmp_path / "release.zip", "linux")


def test_bundler_platform_triples_target_the_manylinux_2_28_baseline():
    bundler = _bundler_module()
    assert bundler.python_platform("linux", "amd64") == "x86_64-manylinux_2_28"
    assert bundler.python_platform("linux", "arm64") == "aarch64-manylinux_2_28"
    assert bundler.launcher_name("windows") == "sofa-harness-claude.cmd"
    assert bundler.bundled_claude_name("windows") == "claude.exe"
    with pytest.raises(bundler.BundleError):
        bundler.python_platform("plan9", "amd64")


def test_bundler_requires_the_vendored_claude_binary_when_shipping_the_sdk(tmp_path):
    bundler = _bundler_module()
    site_packages = tmp_path / "site-packages"
    (site_packages / "claude_agent_sdk" / "_bundled").mkdir(parents=True)

    # Missing binary is fatal when the SDK is bundled: the bundle must never
    # silently depend on a host-installed Claude Code CLI.
    with pytest.raises(bundler.BundleError, match="_bundled"):
        bundler.enforce_bundled_claude(site_packages, "linux", require=True)
    assert bundler.enforce_bundled_claude(site_packages, "linux", require=False) is None


def test_bundler_uv_commands_survive_a_slow_mirror(monkeypatch):
    """uv's 30s default HTTP timeout aborts the 178MB claude-agent-sdk wheel.

    Every uv invocation must therefore carry a generous timeout and retry budget,
    while an operator-provided UV_HTTP_TIMEOUT still wins.
    """
    bundler = _bundler_module()
    captured = []

    def fake_run(cmd, **kwargs):
        captured.append((cmd, kwargs))
        return subprocess.CompletedProcess(cmd, 0)

    monkeypatch.setattr(bundler.subprocess, "run", fake_run)
    monkeypatch.delenv("UV_HTTP_TIMEOUT", raising=False)
    monkeypatch.delenv("UV_HTTP_RETRIES", raising=False)

    bundler._run(["uv", "pip", "install", "sofa-harness-claude"])

    assert len(captured) == 1
    _, kwargs = captured[0]
    assert kwargs["check"] is True
    env = kwargs["env"]
    assert int(env["UV_HTTP_TIMEOUT"]) >= 60
    assert int(env["UV_HTTP_RETRIES"]) >= 2

    monkeypatch.setenv("UV_HTTP_TIMEOUT", "42")
    bundler._run(["uv", "pip", "install", "sofa-harness-claude"])
    assert captured[1][1]["env"]["UV_HTTP_TIMEOUT"] == "42"


# ---- native session fork (slice 169) -------------------------------------

SRC_SESSION_ID = "2f1c9a3e-1111-4111-8111-aaaaaaaaaaaa"


class _FakeProxy:
    """Stand-in for AuthProxy that never opens a listener."""

    def __init__(self, config) -> None:
        self.config = config
        self.started = 0
        self.closed = False

    async def start(self) -> str:
        self.started += 1
        return "http://127.0.0.1:9/s/cap"

    async def aclose(self) -> None:
        self.closed = True


class _FakeClient:
    def __init__(self, options, *, fail_connect: bool = False) -> None:
        self.options = options
        self.connected = False
        self.disconnected = False
        self._fail_connect = fail_connect

    async def connect(self) -> None:
        if self._fail_connect:
            raise RuntimeError("fork handshake failed")
        self.connected = True

    async def disconnect(self) -> None:
        self.disconnected = True


class _ClientRecorder:
    def __init__(self, *, fail_connect: bool = False) -> None:
        self.options: list = []
        self.clients: list[_FakeClient] = []
        self._fail_connect = fail_connect

    def __call__(self, options):
        self.options.append(options)
        client = _FakeClient(options, fail_connect=self._fail_connect)
        self.clients.append(client)
        return client


def _session_store(tmp_path, *, cwd="/tmp/sofa-claude-work", transcript: str | None = None):
    store = tmp_path / "store"
    projects = store / "claude-config" / "projects" / "-tmp-sofa-claude-work"
    projects.mkdir(parents=True, exist_ok=True)
    if transcript is not None:
        (projects / f"{SRC_SESSION_ID}.jsonl").write_text(transcript, encoding="utf-8")
    return store


def _fork_backend(recorder, proxies):
    from sofa_harness_claude.sdk_backend import ClaudeAgentBackend

    def proxy_factory(config):
        proxy = _FakeProxy(config)
        proxies.append(proxy)
        return proxy

    return ClaudeAgentBackend(
        is_container_fn=ALWAYS_CONTAINER,
        client_factory=recorder,
        proxy_factory=proxy_factory,
    )


def _fork_params(store, **overrides):
    return open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        session_store_directory=str(store),
        fork_from_session_id=SRC_SESSION_ID,
        **overrides,
    )


@pytest.mark.asyncio
async def test_main_session_uses_a_canonical_uuid_v4(tmp_path):
    recorder = _ClientRecorder()
    backend = _fork_backend(recorder, [])
    params = open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        session_store_directory=str(tmp_path / "store"),
    )

    session_id, resumed, session = await backend.open_session(params)

    assert resumed is False
    assert uuid.UUID(session_id).version == 4
    assert str(uuid.UUID(session_id)) == session_id
    assert recorder.options == [], "an ordinary session must stay lazy"
    assert session.runtime.options.session_id == session_id
    assert session.runtime.options.resume is None
    assert not session.runtime.options.fork_session
    # session_id/resume/fork_session are first-class SDK fields, never extra_args.
    assert not session.runtime.options.extra_args


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "host_session_id",
    [SRC_SESSION_ID, ""],
    ids=["host-supplied", "absent"],
)
async def test_ordinary_resume_omits_session_id_and_returns_the_resumed_id(
    tmp_path, host_session_id
):
    """`--resume` must never also receive `--session-id` without `--fork-session`.

    The CLI rejects that combination, so an ordinary resume lets the CLI keep
    its own transcript id while the harness still reports that canonical id.
    """
    recorder = _ClientRecorder()
    backend = _fork_backend(recorder, [])
    params = open_params(
        provider=provider_config(bearer="sk-ant-secret"),
        session_store_directory=str(tmp_path / "store"),
        session_id=host_session_id,
        resume_session_id=SRC_SESSION_ID,
    )

    session_id, resumed, session = await backend.open_session(params)

    assert resumed is True
    assert session_id == SRC_SESSION_ID
    assert recorder.options == [], "an ordinary resume must stay lazy"
    options = session.runtime.options
    assert options.resume == SRC_SESSION_ID
    assert options.fork_session is False
    assert options.session_id is None
    assert not options.extra_args


@pytest.mark.asyncio
async def test_host_supplied_uuid_is_reused_and_a_non_uuid_is_replaced(tmp_path):
    recorder = _ClientRecorder()
    backend = _fork_backend(recorder, [])

    supplied = "11111111-1111-4111-8111-111111111111"
    got, _, session = await backend.open_session(
        open_params(
            provider=provider_config(bearer="sk-ant-secret"),
            session_store_directory=str(tmp_path / "store"),
            session_id=supplied,
        )
    )
    assert got == supplied
    assert session.runtime.options.session_id == supplied

    replaced, _, _ = await backend.open_session(
        open_params(
            provider=provider_config(bearer="sk-ant-secret"),
            session_store_directory=str(tmp_path / "store"),
            session_id="sess-claude-deadbeef",
        )
    )
    assert replaced != "sess-claude-deadbeef"
    assert uuid.UUID(replaced).version == 4


@pytest.mark.asyncio
async def test_fork_allocates_a_new_uuid_and_connects_before_returning(tmp_path):
    record = {"type": "user", "cwd": os.path.realpath("/tmp/sofa-claude-work"), "content": "hi"}
    store = _session_store(tmp_path, transcript=json.dumps(record) + "\n")

    recorder = _ClientRecorder()
    proxies: list[_FakeProxy] = []
    backend = _fork_backend(recorder, proxies)

    new_id, resumed, session = await backend.open_session(
        _fork_params(store, session_id=SRC_SESSION_ID)
    )

    assert resumed is False
    assert new_id != SRC_SESSION_ID
    assert uuid.UUID(new_id).version == 4
    assert len(recorder.options) == 1, "a fork must complete its handshake inside open_session"
    options = recorder.options[0]
    assert options.resume == SRC_SESSION_ID
    assert options.fork_session is True
    assert options.session_id == new_id
    assert session._client is recorder.clients[0]
    assert recorder.clients[0].connected is True
    assert proxies and proxies[0].started == 1


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "transcript",
    [None, "\n\n", "not-json\n"],
    ids=["missing", "blank", "undecodable"],
)
async def test_fork_without_a_usable_transcript_is_session_not_found(tmp_path, transcript):
    store = _session_store(tmp_path, transcript=transcript)
    recorder = _ClientRecorder()
    proxies: list[_FakeProxy] = []
    backend = _fork_backend(recorder, proxies)

    with pytest.raises(SessionNotFoundError):
        await backend.open_session(_fork_params(store))

    assert recorder.options == []
    assert proxies and proxies[0].closed is True


@pytest.mark.asyncio
async def test_fork_rejects_a_transcript_from_a_different_working_directory(tmp_path):
    record = {"type": "user", "cwd": "/somewhere/else", "content": "hi"}
    store = _session_store(tmp_path, transcript=json.dumps(record) + "\n")
    recorder = _ClientRecorder()
    proxies: list[_FakeProxy] = []
    backend = _fork_backend(recorder, proxies)

    with pytest.raises(SessionNotFoundError):
        await backend.open_session(_fork_params(store))
    assert proxies and proxies[0].closed is True


@pytest.mark.asyncio
async def test_fork_handshake_failure_is_session_not_found_and_closes_the_proxy(tmp_path):
    record = {"type": "user", "cwd": os.path.realpath("/tmp/sofa-claude-work")}
    store = _session_store(tmp_path, transcript=json.dumps(record) + "\n")
    recorder = _ClientRecorder(fail_connect=True)
    proxies: list[_FakeProxy] = []
    backend = _fork_backend(recorder, proxies)

    with pytest.raises(SessionNotFoundError):
        await backend.open_session(_fork_params(store))

    assert proxy_closed(proxies), "a failed fork must close the temporary proxy"


def proxy_closed(proxies: list[_FakeProxy]) -> bool:
    return bool(proxies) and all(proxy.closed for proxy in proxies)


@pytest.mark.asyncio
async def test_credentialless_auto_open_defers_401_until_first_turn():
    backend = ClaudeAgentBackend(is_container_fn=ALWAYS_CONTAINER)
    params = open_params()

    session_id, resumed, session = await backend.open_session(params)

    assert session_id
    assert resumed is False
    with pytest.raises(AuthenticationError, match="credentials"):
        await session.run_turn("turn-1", "hello", RecordingCallbacks())


@pytest.mark.asyncio
async def test_explicit_provider_mode_never_defers_missing_credentials():
    backend = ClaudeAgentBackend(is_container_fn=ALWAYS_CONTAINER)
    params = open_params(harness_options={"auth_mode": "provider"})

    with pytest.raises(AuthenticationError, match="credentials"):
        await backend.open_session(params)


@pytest.mark.asyncio
async def test_permission_observation_forwards_sdk_agent_id():
    import claude_agent_sdk as sdk

    session = _tool_session()
    callbacks = RecordingCallbacks(allow=True)
    session._callbacks = callbacks
    context = sdk.ToolPermissionContext(tool_use_id="toolu_perm", agent_id="agent-sub-1")
    await session._allow_after_pre_hook("Bash", {"command": "ls"}, context)
    observation = callbacks.pre_observations[-1]
    assert observation["tool_call_id"] == "toolu_perm"
    assert observation["channel"] == harness_pb2.OBSERVATION_CHANNEL_PERMISSION
    assert observation["subagent_id"] == "agent-sub-1"


@pytest.mark.asyncio
async def test_host_mcp_tool_result_emits_zero_non_host_post_frames():
    session = _tool_session(host_tools=[_host_tool()])
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks
    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_host_2", "mcp__nib_host__sofa_complete_work", {"summary": "done"})),
            _user_message(_tool_result("toolu_host_2", '{"ok":true}')),
        ),
        callbacks,
    )
    stream_posts = [
        obs
        for obs in callbacks.post_observations
        if obs["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM
    ]
    assert stream_posts == []
    assert [obs for obs in callbacks.pre_observations if obs["tool_call_id"] == "toolu_host_2"] == []


@pytest.mark.asyncio
async def test_concurrent_host_tool_invocations_are_serialized_and_paired():
    session = _tool_session(host_tools=[_host_tool("one"), _host_tool("two")])
    active = 0
    max_active = 0

    class _SlowCallbacks(RecordingCallbacks):
        async def invoke_host_tool(self, tool_call_id, tool_name, arguments_json):
            nonlocal active, max_active
            active += 1
            max_active = max(max_active, active)
            try:
                await __import__("asyncio").sleep(0.02)
                return harness_pb2.InvokeHostToolResponse(
                    text_result_for_llm=f"result-for-{tool_name}"
                )
            finally:
                active -= 1

    callbacks = _SlowCallbacks()
    session._callbacks = callbacks
    session._bridge.callbacks = callbacks
    import asyncio
    handler_one = session._bridge.make_handler("one")
    handler_two = session._bridge.make_handler("two")
    result_one, result_two = await asyncio.gather(
        handler_one({"x": 1}),
        handler_two({"x": 2}),
    )
    assert max_active == 1
    assert "result-for-one" in json.dumps(result_one)
    assert "result-for-two" in json.dumps(result_two)


def test_external_mcp_server_cannot_shadow_host_tool_namespace():
    def _mcp(name: str):
        config = harness_pb2.MCPServerConfig()
        config.name = name
        config.http.url = "https://example.test/mcp"
        return config

    with pytest.raises(ValueError, match="nib_host"):
        _runtime(host_tools=[_host_tool()], mcp_servers=[_mcp("nib_host")])

    with pytest.raises(ValueError, match="acme_ops"):
        _runtime(
            host_tools=[_host_tool()],
            host_tool_namespace="acme_ops",
            mcp_servers=[_mcp("acme_ops")],
        )

    params, runtime = _runtime(host_tools=[_host_tool()], mcp_servers=[_mcp("other_server")])
    assert "nib_host" in runtime.options.mcp_servers
    assert "other_server" in runtime.options.mcp_servers


@pytest.mark.asyncio
async def test_observation_argument_redaction_handles_json_escaped_registered_values():
    from sofa_harness_claude.scrub import REDACTED, Scrubber

    secret = 'se"cr\\etvalue'
    scrubber = Scrubber()
    scrubber.register(secret)
    session = _tool_session(scrubber=scrubber)
    callbacks = RecordingCallbacks()
    session._callbacks = callbacks

    import claude_agent_sdk as sdk

    context = sdk.ToolPermissionContext(tool_use_id="toolu_esc", agent_id="")
    await session._allow_after_pre_hook("Bash", {"command": f"echo {secret}"}, context)
    permission_args = callbacks.pre_calls[-1][1]
    assert secret not in json.dumps(permission_args)
    assert REDACTED in permission_args["command"]

    await session._consume(
        _StreamClient(
            _assistant(_tool_use("toolu_esc2", "Bash", {"command": f"echo {secret}"})),
            _user_message(_tool_result("toolu_esc2", "ok")),
        ),
        callbacks,
    )
    assert callbacks.pre_observations[-1]["channel"] == harness_pb2.OBSERVATION_CHANNEL_STREAM
    stream_args = callbacks.pre_calls[-1][1]
    assert secret not in json.dumps(stream_args)
    assert REDACTED in stream_args["command"]
