"""Plugin-side credential scrubbing for logs, errors and streamed text."""

from __future__ import annotations

import re

from sofa_harness_claude.utf8_guard import sanitize_utf8

REDACTED = "[REDACTED]"

# Provider token shapes: Anthropic keys, generic sk-* keys and bearer headers.
_TOKEN_PATTERNS = (
    re.compile(r"sk-ant-[A-Za-z0-9_\-]{8,}"),
    re.compile(r"sk-[A-Za-z0-9_\-]{16,}"),
    re.compile(r"(?i)\bbearer\s+[A-Za-z0-9._\-]{8,}"),
)


class Scrubber:
    """Removes registered secrets and credential-shaped tokens from text."""

    def __init__(self) -> None:
        self._literals: set[str] = set()

    def register(self, secret: str | None) -> None:
        if secret and len(secret) >= 8:
            self._literals.add(secret)

    def register_all(self, secrets: object) -> None:
        if isinstance(secrets, str):
            self.register(secrets)
            return
        try:
            for secret in secrets:  # type: ignore[union-attr]
                self.register(secret)
        except TypeError:
            return

    @property
    def literal_count(self) -> int:
        return len(self._literals)

    def scrub(self, text: str) -> str:
        if not text:
            return text
        out = text
        # Longest first so a short registered secret can never split a longer one.
        for literal in sorted(self._literals, key=len, reverse=True):
            if literal in out:
                out = out.replace(literal, REDACTED)
        for pattern in _TOKEN_PATTERNS:
            out = pattern.sub(REDACTED, out)
        return sanitize_utf8(out)

    def scrub_bytes(self, payload: bytes) -> bytes:
        if not payload:
            return payload
        text = payload.decode("utf-8", errors="replace")
        return self.scrub(text).encode("utf-8")


default_scrubber = Scrubber()
