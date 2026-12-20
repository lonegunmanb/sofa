"""127.0.0.1:0 in-memory auth reverse proxy for P1/P2 credential routing.

Three hard constraints:
1. Upstream redirects are never followed, so credentials can never be sent to a
   host chosen by a 3xx response.
2. Response bodies stream chunk-by-chunk with ``drain()`` and an unlimited read
   timeout, so SSE thinking deltas and keepalives reach the host immediately.
3. Every local request must carry the 128-bit capability prefix, otherwise 403.
"""

from __future__ import annotations

import asyncio
import contextlib
import inspect
import secrets
import socket
from collections.abc import Callable
from typing import Any
from urllib.parse import urlsplit

import httpx

from sofa_harness_claude.auth import ProxyConfig
from sofa_harness_claude.scrub import Scrubber

LOOPBACK_HOST = "127.0.0.1"
CAPABILITY_PATH_PREFIX = "/s/"
MAX_HEADER_BYTES = 64 * 1024
MAX_BUFFERED_BODY_BYTES = 32 * 1024 * 1024
MAX_WARNING_CHARS = 2000

HOP_BY_HOP_HEADERS = {
    "connection",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
}
# Client-side placeholder headers are always replaced by the in-memory secret.
STRIPPED_REQUEST_HEADERS = HOP_BY_HOP_HEADERS | {
    "host",
    "authorization",
    "x-api-key",
    "content-length",
    "accept-encoding",
}
STRIPPED_RESPONSE_HEADERS = HOP_BY_HOP_HEADERS | {"content-length"}


class AuthProxy:
    """Capability-scoped loopback proxy that injects the real Anthropic credentials."""

    def __init__(
        self,
        config: ProxyConfig,
        capability_token: str | None = None,
        on_upstream_error: Callable[[str], Any] | None = None,
    ) -> None:
        self._config = config
        self._cap = capability_token or secrets.token_hex(16)
        self._server: asyncio.AbstractServer | None = None
        self._client: httpx.AsyncClient | None = None
        self._port = 0
        self.on_upstream_error = on_upstream_error
        self._scrubber = Scrubber()
        self._scrubber.register(config.secret)
        for value in config.extra_headers.values():
            self._scrubber.register(value)

    def set_on_upstream_error(self, callback: Callable[[str], Any] | None) -> None:
        self.on_upstream_error = callback

    async def _notify_upstream_error(self, message: str) -> None:
        callback = self.on_upstream_error
        if callback is None:
            return
        try:
            text = self._scrubber.scrub(str(message or "")).strip()
            if len(text) > MAX_WARNING_CHARS:
                text = text[: MAX_WARNING_CHARS - 3].rstrip() + "..."
            if not text:
                return
            result = callback(text)
            if inspect.isawaitable(result):
                await result
        except Exception:  # noqa: BLE001 - warnings must never break proxying
            return

    @property
    def capability_token(self) -> str:
        return self._cap

    @property
    def port(self) -> int:
        return self._port

    @property
    def base_url(self) -> str:
        if not self._port:
            raise RuntimeError("proxy is not started")
        return f"http://{LOOPBACK_HOST}:{self._port}{CAPABILITY_PATH_PREFIX}{self._cap}"

    async def start(self) -> str:
        self._client = httpx.AsyncClient(
            # Constraint 1: never follow an upstream redirect.
            follow_redirects=False,
            # Constraint 2: no read timeout so long "effort=high" turns survive.
            timeout=httpx.Timeout(connect=30.0, write=30.0, read=None, pool=30.0),
            trust_env=False,
        )
        self._server = await asyncio.start_server(self._handle, LOOPBACK_HOST, 0)
        sockets = self._server.sockets or []
        if not sockets:
            raise RuntimeError("proxy failed to bind a loopback port")
        self._port = sockets[0].getsockname()[1]
        return self.base_url

    async def aclose(self) -> None:
        if self._server is not None:
            self._server.close()
            with contextlib.suppress(OSError, RuntimeError):
                await self._server.wait_closed()
            self._server = None
        if self._client is not None:
            await self._client.aclose()
            self._client = None
        self._port = 0

    async def _handle(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            request = await _read_request(reader)
            if request is None:
                return
            method, target, headers, body = request
            if not target.startswith(f"{CAPABILITY_PATH_PREFIX}{self._cap}/") and target != (
                f"{CAPABILITY_PATH_PREFIX}{self._cap}"
            ):
                await _write_simple(writer, 403, b"forbidden")
                return
            suffix = target[len(f"{CAPABILITY_PATH_PREFIX}{self._cap}") :] or "/"
            await self._forward(writer, method, suffix, headers, body)
        except (asyncio.CancelledError, ConnectionResetError, BrokenPipeError):
            pass
        except Exception:  # noqa: BLE001 - per-request proxy fault isolation
            with contextlib.suppress(Exception):
                await _write_simple(writer, 502, b"proxy error")
        finally:
            with contextlib.suppress(Exception):
                writer.close()

    async def _forward(
        self,
        writer: asyncio.StreamWriter,
        method: str,
        suffix: str,
        headers: list[tuple[str, str]],
        body: bytes,
    ) -> None:
        client = self._client
        if client is None:
            await _write_simple(writer, 503, b"proxy closed")
            return

        outgoing: list[tuple[str, str]] = [(key, value) for key, value in headers if key.lower() not in STRIPPED_REQUEST_HEADERS]
        if self._config.header_name == "authorization":
            outgoing.append(("authorization", f"Bearer {self._config.secret}"))
        else:
            outgoing.append(("x-api-key", self._config.secret))
        for name, value in self._config.extra_headers.items():
            outgoing.append((name, value))

        url = _join_url(self._config.upstream_base_url, suffix)
        request_headers = httpx.Headers(outgoing)
        try:
            async with client.stream(method, url, headers=request_headers, content=body) as upstream:
                status_code = upstream.status_code
                if status_code == 429 or 500 <= status_code < 600:
                    reason = (upstream.reason_phrase or "").strip()
                    detail = f"upstream HTTP {status_code}"
                    if reason:
                        detail = f"{detail} {reason}"
                    await self._notify_upstream_error(detail)
                # Constraint 1: a 3xx is relayed verbatim, never followed.
                status_line = f"HTTP/1.1 {upstream.status_code} {upstream.reason_phrase}\r\n".encode(
                    "latin-1", errors="replace"
                )
                writer.write(status_line)
                for name, value in upstream.headers.multi_items():
                    if name.lower() in STRIPPED_RESPONSE_HEADERS:
                        continue
                    writer.write(f"{name}: {value}\r\n".encode("latin-1", errors="replace"))
                writer.write(b"transfer-encoding: chunked\r\n\r\n")
                await writer.drain()

                # Constraint 2: relay every raw chunk immediately.
                async for chunk in upstream.aiter_raw():
                    if not chunk:
                        continue
                    writer.write(f"{len(chunk):x}\r\n".encode("ascii"))
                    writer.write(chunk)
                    writer.write(b"\r\n")
                    await writer.drain()
                writer.write(b"0\r\n\r\n")
                await writer.drain()
        except httpx.HTTPError as exc:
            await self._notify_upstream_error(
                f"upstream request failed: {type(exc).__name__}: {exc}"
            )
            await _write_simple(writer, 502, f"upstream error: {type(exc).__name__}".encode())


async def _read_request(
    reader: asyncio.StreamReader,
) -> tuple[str, str, list[tuple[str, str]], bytes] | None:
    try:
        request_line = await reader.readline()
    except (ConnectionResetError, asyncio.IncompleteReadError):
        return None
    if not request_line:
        return None
    parts = request_line.decode("latin-1").strip().split(" ")
    if len(parts) < 3:
        return None
    method, target, _version = parts[0], parts[1], parts[2]

    headers: list[tuple[str, str]] = []
    total = 0
    while True:
        line = await reader.readline()
        if not line or line in (b"\r\n", b"\n"):
            break
        total += len(line)
        if total > MAX_HEADER_BYTES:
            return None
        name, _, value = line.decode("latin-1").partition(":")
        headers.append((name.strip(), value.strip()))

    body = b""
    lowered = {name.lower(): value for name, value in headers}
    if "content-length" in lowered:
        try:
            length = int(lowered["content-length"])
        except ValueError:
            return None
        length = min(max(length, 0), MAX_BUFFERED_BODY_BYTES)
        if length:
            body = await reader.readexactly(length)
    elif lowered.get("transfer-encoding", "").lower() == "chunked":
        body = await _read_chunked_body(reader)
    return method, target, headers, body


async def _read_chunked_body(reader: asyncio.StreamReader) -> bytes:
    chunks: list[bytes] = []
    total = 0
    while True:
        size_line = await reader.readline()
        if not size_line:
            break
        try:
            size = int(size_line.split(b";")[0].strip(), 16)
        except ValueError:
            break
        if size == 0:
            await reader.readline()
            break
        total += size
        if total > MAX_BUFFERED_BODY_BYTES:
            break
        chunks.append(await reader.readexactly(size))
        await reader.readline()
    return b"".join(chunks)


def _join_url(base: str, suffix: str) -> str:
    base = base.rstrip("/")
    if not suffix.startswith("/"):
        suffix = "/" + suffix
    parsed = urlsplit(base)
    if not parsed.scheme or not parsed.netloc:
        raise ValueError(f"invalid upstream base URL: {base!r}")
    return base + suffix


async def _write_simple(writer: asyncio.StreamWriter, status: int, body: bytes) -> None:
    reason = {403: "Forbidden", 502: "Bad Gateway", 503: "Service Unavailable"}.get(status, "Error")
    head = (
        f"HTTP/1.1 {status} {reason}\r\n"
        f"content-length: {len(body)}\r\n"
        "content-type: text/plain\r\n"
        "connection: close\r\n\r\n"
    ).encode("latin-1")
    writer.write(head + body)
    await writer.drain()


def free_loopback_port() -> int:
    """Test helper: reserve an ephemeral loopback port number."""
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind((LOOPBACK_HOST, 0))
        return int(sock.getsockname()[1])
