"""Single choke-point scrubbing for outbound v2 SessionEvents."""

from __future__ import annotations

import json
import re
from collections.abc import Iterable
from typing import Any

from google.protobuf import descriptor as _descriptor
from nib.harness.v2 import harness_pb2

PLAIN_TEXT_FIELDS = frozenset({"text", "error_message"})
JSON_PAYLOAD_FIELDS = frozenset(
    {"arguments_json", "result_json", "raw_sdk_event_json"}
)
SAFE_METADATA_FIELDS = frozenset(
    {"event_id", "message_id", "tool_call_id", "tool_name", "subagent_name"}
)
ALL_CLASSIFIED_FIELDS = (
    PLAIN_TEXT_FIELDS | JSON_PAYLOAD_FIELDS | SAFE_METADATA_FIELDS
)

plain_text_fields = PLAIN_TEXT_FIELDS
json_payload_fields = JSON_PAYLOAD_FIELDS
safe_metadata_fields = SAFE_METADATA_FIELDS

_STRING_OR_BYTES_TYPES = frozenset(
    {
        _descriptor.FieldDescriptor.TYPE_STRING,
        _descriptor.FieldDescriptor.TYPE_BYTES,
    }
)
_STREAMING_DELTA_KINDS = frozenset(
    {
        harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
        harness_pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
        harness_pb2.SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA,
        harness_pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT,
    }
)
_TRUNCATION_SUFFIX = "..."
_LONE_SURROGATE_RE = re.compile(r"[\ud800-\udfff]")


def sanitize_utf8(text: str) -> str:
    """Replace lone UTF-16 surrogates so text is always UTF-8 encodable."""
    return _LONE_SURROGATE_RE.sub("\ufffd", text)


def unclassified_session_event_fields(
    descriptor: Any,
) -> list[str]:
    """Return string/bytes fields missing from all classification sets."""
    missing: list[str] = []
    for field in descriptor.fields:
        if field.type not in _STRING_OR_BYTES_TYPES:
            continue
        if field.name not in ALL_CLASSIFIED_FIELDS:
            missing.append(field.name)
    return missing


def _call_scrubber(scrubber: Any, text: str) -> str:
    if scrubber is None:
        return text
    scrub = getattr(scrubber, "scrub", None)
    if scrub is None:
        scrub = getattr(scrubber, "Scrub", None)
    if scrub is None:
        if callable(scrubber):
            scrub = scrubber
        else:
            raise TypeError("scrubber must be callable or provide scrub()")
    result = scrub(text)
    if isinstance(result, str):
        return result
    if isinstance(result, (bytes, bytearray)):
        return bytes(result).decode("utf-8", errors="replace")
    return str(result)


def truncate_utf8(text: str, max_bytes: int) -> str:
    """UTF-8-safe truncation bounded by max_bytes including any ellipsis."""
    if max_bytes <= 0:
        return ""
    text = sanitize_utf8(text)
    encoded = text.encode("utf-8")
    if len(encoded) <= max_bytes:
        return text
    if max_bytes <= len(_TRUNCATION_SUFFIX):
        return encoded[:max_bytes].decode("utf-8", errors="ignore")
    prefix = encoded[: max_bytes - len(_TRUNCATION_SUFFIX)].decode(
        "utf-8", errors="ignore"
    )
    return prefix + _TRUNCATION_SUFFIX


class _JsonNumberToken:
    __slots__ = ("token",)

    def __init__(self, token: str) -> None:
        self.token = token


class _JsonObject:
    __slots__ = ("pairs",)

    def __init__(self, pairs: list[tuple[str, Any]]) -> None:
        self.pairs = pairs


def scrub_json_value_only(scrubber: Any, raw: str | bytes) -> str:
    """Scrub JSON string values and keys while keeping valid JSON valid."""
    if isinstance(raw, (bytes, bytearray)):
        text = bytes(raw).decode("utf-8", errors="replace")
    else:
        text = str(raw)
    if scrubber is None:
        return text
    if not text.strip():
        return sanitize_utf8(_call_scrubber(scrubber, text))
    try:
        value = json.loads(
            text,
            parse_float=_JsonNumberToken,
            parse_int=_JsonNumberToken,
            parse_constant=_reject_json_constant,
            object_pairs_hook=_JsonObject,
        )
        scrubbed = _scrub_json_value(scrubber, value)
        return _serialize_json_value(scrubbed)
    except (ValueError, TypeError):
        return sanitize_utf8(_call_scrubber(scrubber, text))


def _reject_json_constant(value: str) -> Any:
    raise ValueError(f"non-standard JSON constant: {value}")


def _serialize_json_string(text: str) -> str:
    dumped = json.dumps(text, ensure_ascii=False)
    return dumped.encode("utf-8", errors="backslashreplace").decode("utf-8")


def _unique_json_key(key: str, used_keys: set[str]) -> str:
    if key not in used_keys:
        return key
    suffix = 2
    candidate = f"{key}#{suffix}"
    while candidate in used_keys:
        suffix += 1
        candidate = f"{key}#{suffix}"
    return candidate


def _serialize_json_scalar(value: Any) -> str:
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, _JsonNumberToken):
        return value.token
    if isinstance(value, str):
        return _serialize_json_string(value)
    if isinstance(value, (int, float)):
        return json.dumps(value, allow_nan=False)
    raise TypeError(f"unsupported JSON value type: {type(value).__name__}")


def _push_json_list(stack: list[tuple[str, Any]], values: list[Any]) -> None:
    stack.append(("text", "]"))
    for index in range(len(values) - 1, -1, -1):
        stack.append(("value", values[index]))
        if index > 0:
            stack.append(("text", ","))
    stack.append(("text", "["))


def _push_json_object(stack: list[tuple[str, Any]], value: _JsonObject) -> None:
    used_keys: set[str] = set()
    entries: list[tuple[str, Any]] = []
    for key, entry in value.pairs:
        unique_key = _unique_json_key(str(key), used_keys)
        used_keys.add(unique_key)
        entries.append((_serialize_json_string(unique_key), entry))
    stack.append(("text", "}"))
    for index in range(len(entries) - 1, -1, -1):
        key_text, entry = entries[index]
        stack.append(("value", entry))
        stack.append(("text", ":"))
        stack.append(("text", key_text))
        if index > 0:
            stack.append(("text", ","))
    stack.append(("text", "{"))


def _serialize_json_value(value: Any) -> str:
    parts: list[str] = []
    stack: list[tuple[str, Any]] = [("value", value)]
    while stack:
        kind, payload = stack.pop()
        if kind == "text":
            parts.append(payload)
            continue
        if isinstance(payload, _JsonObject):
            _push_json_object(stack, payload)
            continue
        if isinstance(payload, list):
            _push_json_list(stack, payload)
            continue
        if isinstance(payload, dict):
            _push_json_object(
                stack,
                _JsonObject([(str(key), entry) for key, entry in payload.items()]),
            )
            continue
        parts.append(_serialize_json_scalar(payload))
    return "".join(parts)


def _scrub_json_entry(scrubber: Any, value: Any, stack: list[Any]) -> Any:
    if isinstance(value, str):
        return _call_scrubber(scrubber, value)
    if isinstance(value, dict):
        value = _JsonObject([(str(key), entry) for key, entry in value.items()])
    if isinstance(value, (list, _JsonObject)):
        stack.append(value)
    return value


def _scrub_json_value(scrubber: Any, value: Any) -> Any:
    if isinstance(value, str):
        return _call_scrubber(scrubber, value)
    if isinstance(value, dict):
        value = _JsonObject([(str(key), entry) for key, entry in value.items()])
    if not isinstance(value, (list, _JsonObject)):
        return value
    stack: list[Any] = [value]
    while stack:
        current = stack.pop()
        if isinstance(current, list):
            for index, item in enumerate(current):
                current[index] = _scrub_json_entry(scrubber, item, stack)
            continue
        for index, (key, entry) in enumerate(current.pairs):
            current.pairs[index] = (
                _call_scrubber(scrubber, str(key)),
                _scrub_json_entry(scrubber, entry, stack),
            )
    return value


def scrub_session_event(
    scrubber: Any,
    event: harness_pb2.SessionEvent | None,
    max_field_bytes: int = 0,
) -> harness_pb2.SessionEvent | None:
    """Scrub every secret-bearing field of event in place."""
    if scrubber is None or event is None:
        return event
    streaming = event.kind in _STREAMING_DELTA_KINDS
    for name in _sorted_existing_fields(event, PLAIN_TEXT_FIELDS):
        value = getattr(event, name)
        if not value:
            continue
        scrubbed = sanitize_utf8(_call_scrubber(scrubber, value))
        if max_field_bytes > 0 and not (name == "text" and streaming):
            scrubbed = truncate_utf8(scrubbed, max_field_bytes)
        setattr(event, name, scrubbed)
    for name in _sorted_existing_fields(event, JSON_PAYLOAD_FIELDS):
        raw = getattr(event, name)
        if not raw:
            continue
        scrubbed = scrub_json_value_only(scrubber, raw)
        setattr(event, name, scrubbed.encode("utf-8"))
    return event


def _sorted_existing_fields(
    event: harness_pb2.SessionEvent, names: Iterable[str]
) -> list[str]:
    present = harness_pb2.SessionEvent.DESCRIPTOR.fields_by_name
    return sorted(name for name in names if name in present)
