from __future__ import annotations

import re
from collections.abc import Iterable

REDACTED = "[REDACTED]"

_MIN_LITERAL_SECRET_LEN = 4

_HEADER_SECRET_PATTERN = re.compile(
    r"(?i)(?<![A-Za-z0-9])(authorization|proxy-authorization|x-api-key|x-goog-api-key|api[-_]?key|access[-_]?token)\b"
    r"([\"']?\s*[:=]\s*)(?:(bearer|basic)\s+)?"
    r"(\"[^\"]*\"|'[^']*'|[^\s,;\"'&]+)"
)
_COOKIE_HEADER_PATTERN = re.compile(
    r"(?i)(?<![A-Za-z0-9])(set-cookie|cookie)"
    r"([\"']?\s*[:=]\s*)"
    r'("(?:\\.|[^"\\])*"|\'(?:\\.|[^\'\\])*\'|[^\r\n]+)'
)
_ASSIGN_SECRET_PATTERN = re.compile(
    r"(?i)(?<![A-Za-z0-9])(token|secret|password|passwd|credential)\b"
    r"([\"']?\s*[:=]\s*)(\"[^\"]*\"|'[^']*'|[^\s,;\"'&]+)"
)
_URL_QUERY_SECRET_PATTERN = re.compile(
    r"(?i)([?&](?:key|api_key|apikey|access_token|token|secret)=)([^&#\s]+)"
)
_BEARER_PATTERN = re.compile(r"(?i)\b(Bearer\s+)(\S+)")
_GOOGLE_KEY_PATTERN = re.compile(r"\bAIza[0-9A-Za-z_-]{20,}\b")
_SK_KEY_PATTERN = re.compile(r"\bsk-[A-Za-z0-9_-]{8,}\b")


def _redacted_value(value: str) -> str:
    if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
        return f"{value[0]}{REDACTED}{value[0]}"
    return REDACTED


def _replace_header(match: re.Match[str]) -> str:
    name, separator, scheme, value = match.groups()
    scheme_prefix = f"{scheme} " if scheme else ""
    return f"{name}{separator}{scheme_prefix}{_redacted_value(value)}"


def _replace_cookie_header(match: re.Match[str]) -> str:
    name, separator, value = match.groups()
    return f"{name}{separator}{_redacted_value(value)}"


def _replace_assignment(match: re.Match[str]) -> str:
    name, separator, value = match.groups()
    return f"{name}{separator}{_redacted_value(value)}"


class Scrubber:
    """Secret scrubber for diagnostic warning text."""

    def __init__(self) -> None:
        self._literals: list[str] = []
        self._literal_pattern: re.Pattern[str] | None = None

    def register(self, secret: object | None) -> None:
        if not isinstance(secret, str):
            return
        value = secret.strip()
        if len(value) < _MIN_LITERAL_SECRET_LEN or value in self._literals:
            return
        self._literals.append(value)
        self._literals.sort(key=len, reverse=True)
        self._literal_pattern = re.compile("|".join(re.escape(item) for item in self._literals))

    def register_many(self, secrets: Iterable[object | None]) -> None:
        for secret in secrets:
            self.register(secret)

    def scrub(self, text: object | None) -> str:
        if text is None:
            return ""
        value = text if isinstance(text, str) else str(text)
        if self._literal_pattern is not None:
            value = self._literal_pattern.sub(REDACTED, value)
        value = _COOKIE_HEADER_PATTERN.sub(_replace_cookie_header, value)
        value = _HEADER_SECRET_PATTERN.sub(_replace_header, value)
        value = _ASSIGN_SECRET_PATTERN.sub(_replace_assignment, value)
        value = _URL_QUERY_SECRET_PATTERN.sub(
            lambda match: f"{match.group(1)}{REDACTED}", value
        )
        value = _BEARER_PATTERN.sub(
            lambda match: f"{match.group(1)}{REDACTED}", value
        )
        value = _GOOGLE_KEY_PATTERN.sub(REDACTED, value)
        value = _SK_KEY_PATTERN.sub(REDACTED, value)
        return value


def default_scrubber() -> Scrubber:
    return Scrubber()
