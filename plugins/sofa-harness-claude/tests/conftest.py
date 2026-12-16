"""Shared builders for the sofa-harness-claude test suite (offline, deterministic)."""

from __future__ import annotations

from sofa.harness.v1 import harness_pb2

from sofa_harness_claude.backend import SessionOpenParams

ANTHROPIC_BASE_URL = "https://anthropic.test.local"


def provider_config(
    *,
    base_url: str = ANTHROPIC_BASE_URL,
    bearer: str = "",
    api_key: str = "",
    headers: dict[str, str] | None = None,
    wire_model: str = "",
) -> harness_pb2.ProviderConfig:
    config = harness_pb2.ProviderConfig(
        type="anthropic",
        base_url=base_url,
        headers=headers or {},
        wire_model=wire_model,
    )
    if bearer:
        config.bearer_token = bearer
    elif api_key:
        config.api_key = api_key
    return config


def open_params(**overrides) -> SessionOpenParams:
    defaults = {
        "session_id": "",
        "resume_session_id": "",
        "model": "model-from-request",
        "profile": "",
        "reasoning_effort": "",
        "system_prompt": "be terse",
        "working_directory": "/tmp/sofa-claude-work",
        "session_store_directory": "/tmp/sofa-claude-store",
        "permission_mode": "default",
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
        "provider": None,
    }
    defaults.update(overrides)
    return SessionOpenParams(**defaults)


class RecordingCallbacks:
    """TurnCallbacks that records every host callback for assertions."""

    def __init__(
        self, *, allow: bool = True, host_result: str = '{"ok":true}', post_context: str = ""
    ) -> None:
        self.events: list[harness_pb2.SessionEvent] = []
        self.host_calls: list[tuple[str, dict]] = []
        self.pre_calls: list[tuple[str, dict]] = []
        self.pre_meta_calls: list[tuple[int, str]] = []
        self.post_calls: list[tuple[str, bool, str]] = []
        self._allow = allow
        self._host_result = host_result
        self._post_context = post_context

    async def emit_event(self, event: harness_pb2.SessionEvent) -> None:
        self.events.append(event)

    async def invoke_host_tool(self, tool_call_id, tool_name, arguments_json):
        import json

        self.host_calls.append((tool_name, json.loads(arguments_json or b"{}")))
        return harness_pb2.InvokeHostToolResponse(text_result_for_llm=self._host_result)

    async def pre_tool_use(
        self, tool_call_id, tool_name, arguments_json, *, tool_category=0, command_preview=""
    ):
        import json

        self.pre_calls.append((tool_name, json.loads(arguments_json or b"{}")))
        self.pre_meta_calls.append((tool_category, command_preview))
        return harness_pb2.PreToolUseDecision(
            allow=self._allow,
            deny_reason="" if self._allow else "denied by host",
        )

    async def post_tool_use(self, tool_call_id, tool_name, succeeded, error_message):
        self.post_calls.append((tool_name, succeeded, error_message))
        return self._post_context
