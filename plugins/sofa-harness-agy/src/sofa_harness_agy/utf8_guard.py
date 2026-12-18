"""UTF-8 boundary helpers for lone UTF-16 surrogate hardening."""

from __future__ import annotations

import json
import re
from typing import Any

_LONE_SURROGATE_RE = re.compile(r"[\ud800-\udfff]")


def sanitize_utf8(text: str) -> str:
    """Replace lone UTF-16 surrogates with U+FFFD before UTF-8 boundaries."""
    if not text:
        return text
    return _LONE_SURROGATE_RE.sub("\ufffd", text)


def sanitize_json_value(value: Any) -> Any:
    if isinstance(value, str):
        return sanitize_utf8(value)
    if isinstance(value, list):
        return [sanitize_json_value(item) for item in value]
    if isinstance(value, tuple):
        return tuple(sanitize_json_value(item) for item in value)
    if isinstance(value, dict):
        return {
            sanitize_json_value(key): sanitize_json_value(item)
            for key, item in value.items()
        }
    return value


def sanitize_proto_strings(message: Any) -> Any:
    """Recursively sanitize all populated protobuf string fields in place."""
    for field, value in message.ListFields():
        repeated_attr = getattr(field, "is_repeated", None)
        is_repeated = (
            bool(repeated_attr)
            if repeated_attr is not None
            else field.label == field.LABEL_REPEATED
        )
        if field.type == field.TYPE_STRING:
            if is_repeated:
                value[:] = [sanitize_utf8(item) for item in value]
            else:
                cleaned = sanitize_utf8(value)
                if cleaned != value:
                    setattr(message, field.name, cleaned)
        elif field.type == field.TYPE_MESSAGE:
            if is_repeated:
                if field.message_type is not None and field.message_type.GetOptions().map_entry:
                    continue
                for item in value:
                    sanitize_proto_strings(item)
            else:
                sanitize_proto_strings(value)
    return message


def dumps_utf8_bytes(value: Any, **json_kwargs: Any) -> bytes:
    """Serialize JSON after recursively scrubbing lone surrogates."""
    json_kwargs.setdefault("ensure_ascii", False)
    clean = sanitize_json_value(value)
    return json.dumps(clean, **json_kwargs).encode("utf-8")
