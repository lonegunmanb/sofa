"""Manifest validation and dynamic host-tool namespace helpers."""

from __future__ import annotations

from collections.abc import Iterable
from dataclasses import dataclass
from typing import Any

from nib.harness.v2 import harness_pb2

PROTOCOL_VERSION = 2
DEFAULT_HOST_TOOL_NAMESPACE = "nib_host"

_CATEGORY_BY_NAME = {
    "READ": harness_pb2.TOOL_CATEGORY_READ,
    "TOOL_CATEGORY_READ": harness_pb2.TOOL_CATEGORY_READ,
    "WRITE": harness_pb2.TOOL_CATEGORY_WRITE,
    "TOOL_CATEGORY_WRITE": harness_pb2.TOOL_CATEGORY_WRITE,
    "EXEC": harness_pb2.TOOL_CATEGORY_EXEC,
    "TOOL_CATEGORY_EXEC": harness_pb2.TOOL_CATEGORY_EXEC,
    "META": harness_pb2.TOOL_CATEGORY_META,
    "TOOL_CATEGORY_META": harness_pb2.TOOL_CATEGORY_META,
}


@dataclass(frozen=True, slots=True)
class BuiltinTool:
    """Declarative builtin tool manifest entry for nib.harness.v2."""

    name: str
    category: int | str
    description: str = ""
    path_arg_keys: tuple[str, ...] = ()
    expects_stream_start: bool = False

    def to_proto(self) -> harness_pb2.BuiltinToolSpec:
        name = self.name.strip()
        if not name:
            raise ValueError("BuiltinTool name must be non-empty")
        category = normalize_tool_category(self.category)
        if category == harness_pb2.TOOL_CATEGORY_UNSPECIFIED:
            raise ValueError(f"BuiltinTool {name!r} must declare a concrete category")
        spec = harness_pb2.BuiltinToolSpec(
            name=name,
            category=category,
            expects_stream_start=self.expects_stream_start,
        )
        description = getattr(self, "description", "")
        if description and hasattr(spec, "description"):
            spec.description = description
        path_keys = getattr(self, "path_arg_keys", ()) or ()
        if path_keys and hasattr(spec, "path_arg_keys"):
            try:
                spec.path_arg_keys.extend(list(path_keys))
            except AttributeError:
                pass
        return spec


def normalize_tool_category(category: int | str) -> int:
    if isinstance(category, str):
        key = category.strip().upper()
        if key in _CATEGORY_BY_NAME:
            return _CATEGORY_BY_NAME[key]
        try:
            return int(key)
        except ValueError as exc:
            raise ValueError(f"unknown tool category {category!r}") from exc
    return int(category)


def _coerce_tool(tool: BuiltinTool | harness_pb2.BuiltinToolSpec | Any) -> BuiltinTool:
    if isinstance(tool, BuiltinTool):
        return tool
    if isinstance(tool, harness_pb2.BuiltinToolSpec):
        return BuiltinTool(
            name=tool.name,
            category=int(tool.category),
            description=getattr(tool, "description", ""),
            path_arg_keys=tuple(getattr(tool, "path_arg_keys", ()) or ()),
            expects_stream_start=bool(getattr(tool, "expects_stream_start", False)),
        )
    return BuiltinTool(
        name=str(getattr(tool, "name", "")),
        category=getattr(tool, "category", harness_pb2.TOOL_CATEGORY_UNSPECIFIED),
        description=str(getattr(tool, "description", "")),
        path_arg_keys=tuple(getattr(tool, "path_arg_keys", ()) or ()),
        expects_stream_start=bool(getattr(tool, "expects_stream_start", False)),
    )


def validate_builtin_tools(
    tools: Iterable[BuiltinTool | harness_pb2.BuiltinToolSpec],
) -> list[harness_pb2.BuiltinToolSpec]:
    specs: list[harness_pb2.BuiltinToolSpec] = []
    seen: set[str] = set()
    for raw_tool in tools:
        spec = _coerce_tool(raw_tool).to_proto()
        if spec.name in seen:
            raise ValueError(f"duplicate BuiltinTool name {spec.name!r}")
        seen.add(spec.name)
        specs.append(spec)
    return specs


def build_capabilities(
    *,
    harness_name: str,
    harness_version: str,
    builtin_tools: Iterable[BuiltinTool | harness_pb2.BuiltinToolSpec] = (),
    supported_provider_types: Iterable[str] = (),
    protocol_version: int = PROTOCOL_VERSION,
    supports_session_resume: bool = False,
    supports_mcp_servers: bool = False,
    supports_mcp_resources: bool = False,
    supports_skills: bool = False,
    supports_session_fork: bool = False,
    deny_feedback_mode: int = harness_pb2.DENY_FEEDBACK_MODE_INLINE,
    supports_post_tool_context: bool = False,
    **extra: Any,
) -> harness_pb2.GetCapabilitiesResponse:
    """Build a validated nib.harness.v2 GetCapabilitiesResponse."""
    if int(protocol_version) != PROTOCOL_VERSION:
        raise ValueError(f"protocol_version must be {PROTOCOL_VERSION}, got {protocol_version}")
    if not str(harness_name).strip():
        raise ValueError("harness_name must be non-empty")
    specs = validate_builtin_tools(builtin_tools)
    if isinstance(supported_provider_types, (str, bytes)):
        raise TypeError("supported_provider_types must be an iterable of provider names")
    provider_types = [str(provider) for provider in supported_provider_types]
    response = harness_pb2.GetCapabilitiesResponse(
        harness_name=harness_name,
        harness_version=harness_version,
        protocol_version=PROTOCOL_VERSION,
        supported_provider_types=provider_types,
        builtin_tools=specs,
        supports_session_resume=supports_session_resume,
        supports_mcp_servers=supports_mcp_servers,
        supports_mcp_resources=supports_mcp_resources,
        supports_skills=supports_skills,
        supports_session_fork=supports_session_fork,
        deny_feedback_mode=deny_feedback_mode,
        supports_post_tool_context=supports_post_tool_context,
    )
    for key, value in extra.items():
        if not hasattr(response, key):
            continue
        current = getattr(response, key)
        if hasattr(current, "extend") and not isinstance(value, (str, bytes)):
            current.extend(value)
        else:
            setattr(response, key, value)
    return response


class HostToolNamespace:
    """Dynamic host MCP tool namespace supporting both prefix wire formats."""

    def __init__(self, namespace: str | None = "") -> None:
        normalized = (namespace or "").strip()
        self.namespace = normalized or DEFAULT_HOST_TOOL_NAMESPACE

    @property
    def prefix(self) -> str:
        return f"mcp__{self.namespace}__"

    @property
    def underscore_prefix(self) -> str:
        return f"mcp_{self.namespace}_"

    @property
    def double_underscore_prefix(self) -> str:
        return self.prefix

    def qualify(self, tool_name: str) -> str:
        stripped = self.strip_prefix(tool_name)
        bare = stripped if stripped is not None else tool_name
        return f"{self.prefix}{bare}"

    def qualified_name(self, tool_name: str) -> str:
        return self.qualify(tool_name)

    def host_tool_name(self, tool_name: str) -> str:
        return self.qualify(tool_name)

    def strip_prefix(self, tool_name: str) -> str | None:
        if not tool_name:
            return None
        for prefix in (self.prefix, self.underscore_prefix):
            if tool_name.startswith(prefix):
                return tool_name[len(prefix) :]
        return None

    def parse(self, tool_name: str) -> str | None:
        return self.strip_prefix(tool_name)

    def strip(self, tool_name: str) -> str:
        stripped = self.strip_prefix(tool_name)
        return stripped if stripped is not None else tool_name

    def strip_host_tool_prefix(self, tool_name: str) -> str | None:
        return self.strip_prefix(tool_name)

    def is_host_tool(self, tool_name: str) -> bool:
        return self.strip_prefix(tool_name) is not None

    def is_double_wrapped(self, tool_name: str) -> bool:
        stripped = self.strip_prefix(tool_name)
        return stripped is not None and self.strip_prefix(stripped) is not None

    def __repr__(self) -> str:
        return f"HostToolNamespace({self.namespace!r})"
