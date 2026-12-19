"""hashicorp/go-plugin AutoMTLS handshake and gRPC server bootstrap.

Python stdlib OpenSSL hosts the mTLS frontend (accepting go-plugin's ECDSA
P-521 client certificates while grpcio's BoringSSL rejects them), forwarding
over an internal RSA-4096 mTLS connection to grpc.aio with zero plaintext ports.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import datetime
import ipaddress
import logging
import os
import shutil
import ssl
import sys
import tempfile
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from typing import Any, TextIO

import grpc
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID
from grpc_health.v1 import health, health_pb2, health_pb2_grpc

from nib.harness.v2 import harness_pb2_grpc

CORE_PROTOCOL_VERSION = 1
APP_PROTOCOL_VERSION = 2
MAGIC_COOKIE_KEY = "NIB_HARNESS_PLUGIN"
MAGIC_COOKIE_VALUE = "nib-harness-v2"
MAX_GRPC_MESSAGE_BYTES = 256 * 1024 * 1024
_CONTAINER_BIND_HOST = "0.0.0.0"
_HEALTH_SERVICES = ("plugin", "")


class HandshakeError(RuntimeError):
    """Raised when go-plugin handshake preconditions are violated."""


@dataclass(slots=True)
class PreparedHandshake:
    """Validated AutoMTLS credentials and listener parameters."""

    protocol_version: int
    unix_socket_dir: str
    min_port: int
    max_port: int
    server_credentials: grpc.ServerCredentials
    ssl_context: ssl.SSLContext
    server_cert_der_b64: str
    container_tcp: bool = False


class ManagedGRPCServer:
    """Lifecycle wrapper coordinating the OpenSSL mTLS frontend and grpc.aio backend."""

    def __init__(
        self,
        grpc_server: grpc.aio.Server,
        tls_server: asyncio.AbstractServer | None,
        internal_port: int,
        *,
        socket_path: str | None = None,
        owned_dir: str | None = None,
    ) -> None:
        self._grpc_server = grpc_server
        self._tls_server = tls_server
        self.internal_port = internal_port
        self._socket_path = socket_path
        self._owned_dir = owned_dir
        self._active_conns: set[asyncio.Task[None]] = set()
        self._stopped = False

    def track_connection(self, task: asyncio.Task[None]) -> None:
        self._active_conns.add(task)
        task.add_done_callback(self._active_conns.discard)

    async def wait_for_termination(self) -> None:
        await self._grpc_server.wait_for_termination()

    async def stop(self, grace: float | None = None) -> None:
        if self._stopped:
            return
        self._stopped = True
        if self._tls_server is not None:
            self._tls_server.close()
        active = list(self._active_conns)
        for task in active:
            task.cancel()
        if active:
            await asyncio.gather(*active, return_exceptions=True)
        if self._tls_server is not None:
            with contextlib.suppress(Exception):
                await asyncio.wait_for(self._tls_server.wait_closed(), timeout=1.0)
        with contextlib.suppress(Exception):
            await self._grpc_server.stop(grace=grace)
        if self._socket_path:
            with contextlib.suppress(OSError):
                os.unlink(self._socket_path)
        if self._owned_dir:
            shutil.rmtree(self._owned_dir, ignore_errors=True)
            self._owned_dir = None


def scrub_plugin_env() -> None:
    """Remove NIB_HARNESS_PLUGIN and all PLUGIN_* variables from os.environ."""
    for key in list(os.environ.keys()):
        if key == MAGIC_COOKIE_KEY or key.startswith("PLUGIN_"):
            os.environ.pop(key, None)


def _negotiate_protocol_version(raw: str, default_version: int = APP_PROTOCOL_VERSION) -> int:
    if not raw.strip():
        return default_version
    for part in raw.split(","):
        token = part.strip()
        if not token:
            continue
        try:
            if int(token) == default_version:
                return default_version
        except ValueError:
            continue
    raise HandshakeError(
        f"unsupported PLUGIN_PROTOCOL_VERSIONS {raw!r}; protocol version {default_version} is required"
    )


def _load_cert_chain_from_pem(ctx: ssl.SSLContext, cert_pem: bytes, key_pem: bytes) -> None:
    cert_path = None
    key_path = None
    try:
        with tempfile.NamedTemporaryFile("wb", delete=False) as cert_file:
            cert_file.write(cert_pem)
            cert_path = cert_file.name
        with tempfile.NamedTemporaryFile("wb", delete=False) as key_file:
            key_file.write(key_pem)
            key_path = key_file.name
        ctx.load_cert_chain(certfile=cert_path, keyfile=key_path)
    finally:
        for path in (cert_path, key_path):
            if path is not None:
                with contextlib.suppress(OSError):
                    os.unlink(path)


def _build_openssl_server_context(
    server_cert_pem: bytes,
    server_key_pem: bytes,
    client_cert_pem: bytes,
) -> ssl.SSLContext:
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.verify_mode = ssl.CERT_REQUIRED
    ctx.set_alpn_protocols(["h2"])
    _load_cert_chain_from_pem(ctx, server_cert_pem, server_key_pem)
    try:
        ctx.load_verify_locations(cadata=client_cert_pem.decode("utf-8"))
    except (ssl.SSLError, UnicodeDecodeError, ValueError) as exc:
        raise HandshakeError(f"invalid PLUGIN_CLIENT_CERT PEM: {exc}") from exc
    return ctx


def _build_openssl_client_context(
    ca_cert_pem: bytes,
    client_cert_pem: bytes,
    client_key_pem: bytes,
) -> ssl.SSLContext:
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.check_hostname = True
    ctx.verify_mode = ssl.CERT_REQUIRED
    ctx.set_alpn_protocols(["h2"])
    ctx.load_verify_locations(cadata=ca_cert_pem.decode("utf-8"))
    _load_cert_chain_from_pem(ctx, client_cert_pem, client_key_pem)
    return ctx


def _generate_rsa4096_cert_pair(
    common_name: str = "localhost",
) -> tuple[bytes, bytes, bytes]:
    key = rsa.generate_private_key(public_exponent=65537, key_size=4096)
    now = datetime.datetime.now(datetime.timezone.utc)
    subject = issuer = x509.Name(
        [
            x509.NameAttribute(NameOID.COMMON_NAME, common_name),
            x509.NameAttribute(NameOID.ORGANIZATION_NAME, "nib"),
        ]
    )
    san = x509.SubjectAlternativeName(
        [
            x509.DNSName("localhost"),
            x509.IPAddress(ipaddress.ip_address("127.0.0.1")),
            x509.IPAddress(ipaddress.ip_address("0.0.0.0")),
        ]
    )
    cert = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(issuer)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - datetime.timedelta(seconds=30))
        .not_valid_after(now + datetime.timedelta(hours=24))
        .add_extension(san, critical=False)
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .add_extension(
            x509.KeyUsage(
                digital_signature=True,
                key_encipherment=True,
                key_cert_sign=True,
                content_commitment=False,
                data_encipherment=False,
                key_agreement=False,
                crl_sign=False,
                encipher_only=False,
                decipher_only=False,
            ),
            critical=True,
        )
        .add_extension(
            x509.ExtendedKeyUsage(
                [ExtendedKeyUsageOID.SERVER_AUTH, ExtendedKeyUsageOID.CLIENT_AUTH]
            ),
            critical=False,
        )
        .sign(key, hashes.SHA256())
    )
    cert_pem = cert.public_bytes(serialization.Encoding.PEM)
    key_pem = key.private_bytes(
        serialization.Encoding.PEM,
        serialization.PrivateFormat.PKCS8,
        serialization.NoEncryption(),
    )
    cert_der = cert.public_bytes(serialization.Encoding.DER)
    return cert_pem, key_pem, cert_der


def _generate_server_credentials(
    client_cert_pem: bytes,
) -> tuple[grpc.ServerCredentials, ssl.SSLContext, str]:
    server_cert_pem, server_key_pem, server_cert_der = _generate_rsa4096_cert_pair("localhost")
    cert_b64 = base64.b64encode(server_cert_der).decode("ascii").rstrip("=")
    grpc_creds = grpc.ssl_server_credentials(
        [(server_key_pem, server_cert_pem)],
        root_certificates=client_cert_pem,
        require_client_auth=True,
    )
    ssl_ctx = _build_openssl_server_context(server_cert_pem, server_key_pem, client_cert_pem)
    return grpc_creds, ssl_ctx, cert_b64


def prepare_handshake() -> PreparedHandshake:
    """Validate go-plugin env vars and generate ephemeral AutoMTLS credentials."""
    cookie = os.environ.get(MAGIC_COOKIE_KEY, "")
    client_cert_raw = os.environ.get("PLUGIN_CLIENT_CERT", "")
    unix_socket_dir = os.environ.get("PLUGIN_UNIX_SOCKET_DIR", "").strip()
    min_port_raw = os.environ.get("PLUGIN_MIN_PORT", "").strip()
    max_port_raw = os.environ.get("PLUGIN_MAX_PORT", "").strip()
    proto_versions_raw = os.environ.get("PLUGIN_PROTOCOL_VERSIONS", "").strip()

    if cookie != MAGIC_COOKIE_VALUE:
        raise HandshakeError(
            f"this binary is a nib harness plugin and must be launched by nib ({MAGIC_COOKIE_KEY} mismatch)"
        )
    if not client_cert_raw.strip():
        raise HandshakeError("PLUGIN_CLIENT_CERT is required (AutoMTLS is mandatory)")

    try:
        min_port = int(min_port_raw) if min_port_raw else 0
        max_port = int(max_port_raw) if max_port_raw else min_port
    except ValueError as exc:
        raise HandshakeError(f"invalid PLUGIN_MIN_PORT/PLUGIN_MAX_PORT: {exc}") from exc
    if min_port < 0 or max_port > 65535 or max_port < min_port:
        raise HandshakeError(f"invalid port range {min_port}..{max_port}")

    negotiated = _negotiate_protocol_version(proto_versions_raw, APP_PROTOCOL_VERSION)
    try:
        client_cert_pem = client_cert_raw.strip().encode("utf-8")
    except UnicodeEncodeError as exc:
        raise HandshakeError(f"invalid PLUGIN_CLIENT_CERT encoding: {exc}") from exc
    creds, ssl_ctx, cert_b64 = _generate_server_credentials(client_cert_pem)
    container_tcp = not unix_socket_dir and min_port == max_port and min_port > 0
    return PreparedHandshake(
        protocol_version=negotiated,
        unix_socket_dir=unix_socket_dir,
        min_port=min_port,
        max_port=max_port,
        server_credentials=creds,
        ssl_context=ssl_ctx,
        server_cert_der_b64=cert_b64,
        container_tcp=container_tcp,
    )


def configure_stderr_logging() -> None:
    """Redirect all Python logging strictly to stderr so stdout stays handshake-only."""
    logging.basicConfig(
        level=logging.WARNING,
        stream=sys.stderr,
        format="%(asctime)s %(levelname)s %(name)s: %(message)s",
        force=True,
    )


def write_handshake_line(
    prepared: PreparedHandshake,
    network: str,
    address: str,
    stdout: TextIO | None = None,
) -> str:
    """Emit the go-plugin handshake line, scrub secrets, and protect stdout."""
    out = stdout if stdout is not None else sys.stdout
    line = (
        f"{CORE_PROTOCOL_VERSION}|{prepared.protocol_version}|{network}|"
        f"{address}|grpc|{prepared.server_cert_der_b64}"
    )
    out.write(line + "\n")
    with contextlib.suppress(AttributeError):
        out.flush()
    scrub_plugin_env()
    sys.stdout = sys.stderr
    return line


async def _pipe_stream(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        while True:
            data = await reader.read(65536)
            if not data:
                return
            writer.write(data)
            await writer.drain()
    except (OSError, ssl.SSLError):
        return


async def start_grpc_server(
    servicer: harness_pb2_grpc.AgentHarnessServicer,
    prepared: PreparedHandshake,
    stdout: TextIO | None = None,
) -> tuple[ManagedGRPCServer, str, str]:
    """Bind OpenSSL mTLS frontend -> internal mTLS grpc.aio backend, emit handshake."""
    out = stdout if stdout is not None else sys.stdout
    grpc_server = grpc.aio.server(
        options=[
            ("grpc.max_send_message_length", MAX_GRPC_MESSAGE_BYTES),
            ("grpc.max_receive_message_length", MAX_GRPC_MESSAGE_BYTES),
        ]
    )
    harness_pb2_grpc.add_AgentHarnessServicer_to_server(servicer, grpc_server)
    health_servicer = health.aio.HealthServicer()
    health_pb2_grpc.add_HealthServicer_to_server(health_servicer, grpc_server)
    for service_name in _HEALTH_SERVICES:
        await health_servicer.set(service_name, health_pb2.HealthCheckResponse.SERVING)

    managed_ref: list[ManagedGRPCServer] = []

    async def _shutdown_rpc(_request: bytes, _context: grpc.aio.ServicerContext) -> bytes:
        close_fn = getattr(servicer, "close_all", None)
        if callable(close_fn):
            with contextlib.suppress(Exception):
                result = close_fn()
                if asyncio.iscoroutine(result):
                    await result

        async def _deferred_stop() -> None:
            await asyncio.sleep(0.05)
            if managed_ref:
                await managed_ref[0].stop(grace=0.2)

        asyncio.create_task(_deferred_stop())
        return b""

    grpc_server.add_generic_rpc_handlers(
        [
            grpc.method_handlers_generic_handler(
                "plugin.GRPCController",
                {
                    "Shutdown": grpc.unary_unary_rpc_method_handler(
                        _shutdown_rpc,
                        request_deserializer=lambda b: b,
                        response_serializer=lambda b: b,
                    )
                },
            )
        ]
    )

    in_srv_cert, in_srv_key, _ = _generate_rsa4096_cert_pair("localhost")
    in_cli_cert, in_cli_key, _ = _generate_rsa4096_cert_pair("nib-internal-proxy")
    internal_server_creds = grpc.ssl_server_credentials(
        [(in_srv_key, in_srv_cert)],
        root_certificates=in_cli_cert,
        require_client_auth=True,
    )
    internal_client_ssl_ctx = _build_openssl_client_context(
        ca_cert_pem=in_srv_cert,
        client_cert_pem=in_cli_cert,
        client_key_pem=in_cli_key,
    )

    internal_port = grpc_server.add_secure_port("127.0.0.1:0", internal_server_creds)
    if internal_port <= 0:
        raise HandshakeError("failed to bind internal loopback mTLS gRPC port")
    await grpc_server.start()

    async def _handle_client(
        client_reader: asyncio.StreamReader,
        client_writer: asyncio.StreamWriter,
    ) -> None:
        upstream_writer: asyncio.StreamWriter | None = None
        try:
            upstream_reader, upstream_writer = await asyncio.open_connection(
                "127.0.0.1",
                internal_port,
                ssl=internal_client_ssl_ctx,
                server_hostname="localhost",
            )
            t1 = asyncio.create_task(_pipe_stream(client_reader, upstream_writer))
            t2 = asyncio.create_task(_pipe_stream(upstream_reader, client_writer))
            if managed_ref:
                managed_ref[0].track_connection(t1)
                managed_ref[0].track_connection(t2)
            done, pending = await asyncio.wait({t1, t2}, return_when=asyncio.FIRST_COMPLETED)
            for task in pending:
                task.cancel()
            if pending:
                await asyncio.gather(*pending, return_exceptions=True)
            if done:
                await asyncio.gather(*done, return_exceptions=True)
        except (asyncio.CancelledError, OSError, ssl.SSLError):
            pass
        finally:
            for writer in (upstream_writer, client_writer):
                if writer is None:
                    continue
                transport = getattr(writer, "transport", None)
                abort = getattr(transport, "abort", None)
                with contextlib.suppress(OSError, RuntimeError):
                    if callable(abort):
                        abort()
                    else:
                        writer.close()
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(writer.wait_closed(), timeout=0.5)

    tls_server: asyncio.AbstractServer | None = None
    socket_path: str | None = None
    owned_dir: str | None = None
    if prepared.container_tcp:
        try:
            tls_server = await asyncio.start_server(
                _handle_client,
                host=_CONTAINER_BIND_HOST,
                port=prepared.min_port,
                ssl=prepared.ssl_context,
            )
        except OSError as exc:
            await grpc_server.stop(grace=0)
            raise HandshakeError(
                f"failed to bind container TCP mTLS listener on port {prepared.min_port}: {exc}"
            ) from exc
        network = "tcp"
        address = f"{_CONTAINER_BIND_HOST}:{prepared.min_port}"
    else:
        if prepared.unix_socket_dir:
            socket_dir = prepared.unix_socket_dir
        else:
            owned_dir = tempfile.mkdtemp(prefix="nib-harness-v2-")
            socket_dir = owned_dir
        socket_path = os.path.join(socket_dir, f"nib-harness-{os.getpid()}.sock").replace(
            "\\", "/"
        )
        if os.path.exists(socket_path):
            with contextlib.suppress(OSError):
                os.unlink(socket_path)
        try:
            tls_server = await asyncio.start_unix_server(
                _handle_client,
                path=socket_path,
                ssl=prepared.ssl_context,
            )
        except OSError as exc:
            await grpc_server.stop(grace=0)
            if owned_dir:
                shutil.rmtree(owned_dir, ignore_errors=True)
            raise HandshakeError(f"failed to bind unix mTLS listener {socket_path}: {exc}") from exc
        network = "unix"
        address = socket_path

    managed_ref.append(
        ManagedGRPCServer(
            grpc_server,
            tls_server,
            internal_port,
            socket_path=socket_path,
            owned_dir=owned_dir,
        )
    )
    write_handshake_line(prepared, network, address, out)
    return managed_ref[0], network, address
