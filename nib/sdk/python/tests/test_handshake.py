from __future__ import annotations

import asyncio
import base64
import contextlib
import datetime
import io
import os
import ssl
import sys
import tempfile
import unittest
from functools import lru_cache
from pathlib import Path

try:
    import grpc
    import pytest
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import ec, rsa
    from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID
    from grpc_health.v1 import health_pb2, health_pb2_grpc
except ModuleNotFoundError as exc:
    raise unittest.SkipTest(f"optional test dependencies unavailable: {exc}") from exc

from nib_harness_sdk import (
    APP_PROTOCOL_VERSION,
    CORE_PROTOCOL_VERSION,
    MAGIC_COOKIE_KEY,
    MAGIC_COOKIE_VALUE,
    BaseHarnessServicer,
    HandshakeError,
    prepare_handshake,
    start_grpc_server,
)


@pytest.fixture
def restore_stdout():
    original = sys.stdout
    yield
    sys.stdout = original


def _cert_subject_name(common_name: str) -> x509.Name:
    return x509.Name(
        [
            x509.NameAttribute(NameOID.COMMON_NAME, common_name),
            x509.NameAttribute(NameOID.ORGANIZATION_NAME, "nib-test-client"),
        ]
    )


def _build_self_signed(key, *, common_name: str, hash_algorithm) -> tuple[bytes, bytes, x509.Certificate]:
    now = datetime.datetime.now(datetime.timezone.utc)
    subject = _cert_subject_name(common_name)
    cert = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - datetime.timedelta(seconds=30))
        .not_valid_after(now + datetime.timedelta(hours=1))
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .add_extension(
            x509.ExtendedKeyUsage([ExtendedKeyUsageOID.CLIENT_AUTH]),
            critical=False,
        )
        .sign(key, hash_algorithm)
    )
    cert_pem = cert.public_bytes(serialization.Encoding.PEM)
    key_pem = key.private_bytes(
        serialization.Encoding.PEM,
        serialization.PrivateFormat.PKCS8,
        serialization.NoEncryption(),
    )
    return cert_pem, key_pem, cert


@lru_cache(maxsize=1)
def _rsa_client_cert() -> tuple[bytes, bytes, x509.Certificate]:
    key = rsa.generate_private_key(public_exponent=65537, key_size=4096)
    return _build_self_signed(key, common_name="rsa-client", hash_algorithm=hashes.SHA256())


@lru_cache(maxsize=1)
def _imposter_client_cert() -> tuple[bytes, bytes, x509.Certificate]:
    key = rsa.generate_private_key(public_exponent=65537, key_size=4096)
    return _build_self_signed(key, common_name="imposter", hash_algorithm=hashes.SHA256())


@lru_cache(maxsize=1)
def _p521_client_cert() -> tuple[bytes, bytes, x509.Certificate]:
    key = ec.generate_private_key(ec.SECP521R1())
    return _build_self_signed(key, common_name="p521-client", hash_algorithm=hashes.SHA512())


def _install_handshake_env(monkeypatch: pytest.MonkeyPatch, client_cert_pem: bytes, **extra: str) -> None:
    monkeypatch.setenv(MAGIC_COOKIE_KEY, MAGIC_COOKIE_VALUE)
    monkeypatch.setenv("PLUGIN_CLIENT_CERT", client_cert_pem.decode("utf-8"))
    for key, value in extra.items():
        if value is None:
            monkeypatch.delenv(key, raising=False)
        else:
            monkeypatch.setenv(key, value)


@contextlib.contextmanager
def _write_temp_pem(cert_pem: bytes, key_pem: bytes):
    with tempfile.TemporaryDirectory(prefix="nib-tls-client-") as tmp:
        cert_path = Path(tmp) / "cert.pem"
        key_path = Path(tmp) / "key.pem"
        cert_path.write_bytes(cert_pem)
        key_path.write_bytes(key_pem)
        yield str(cert_path), str(key_path)


def _client_ssl_context(
    server_cert_der: bytes,
    client_cert_pem: bytes,
    client_key_pem: bytes,
) -> ssl.SSLContext:
    server_cert_pem = x509.load_der_x509_certificate(server_cert_der).public_bytes(
        serialization.Encoding.PEM
    )
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.check_hostname = True
    ctx.verify_mode = ssl.CERT_REQUIRED
    ctx.set_alpn_protocols(["h2"])
    ctx.load_verify_locations(cadata=server_cert_pem.decode("utf-8"))
    with _write_temp_pem(client_cert_pem, client_key_pem) as (cert_path, key_path):
        ctx.load_cert_chain(certfile=cert_path, keyfile=key_path)
    return ctx


def _decode_handshake_cert(field: str) -> x509.Certificate:
    padded = field + "=" * (-len(field) % 4)
    return x509.load_der_x509_certificate(base64.b64decode(padded))


def _server_cert_der(prepared) -> bytes:
    padded = prepared.server_cert_der_b64 + "=" * (-len(prepared.server_cert_der_b64) % 4)
    return base64.b64decode(padded)


async def _wait_until(condition, timeout: float = 3.0) -> None:
    loop = asyncio.get_running_loop()
    deadline = loop.time() + timeout
    while loop.time() < deadline:
        if condition():
            return
        await asyncio.sleep(0.01)
    raise AssertionError("condition not met before timeout")


async def test_generated_pair_is_rsa4096_and_handshake_line_unpadded(monkeypatch, tmp_path, restore_stdout):
    cert_pem, _key_pem, _ = _rsa_client_cert()
    _install_handshake_env(
        monkeypatch,
        cert_pem,
        PLUGIN_UNIX_SOCKET_DIR=str(tmp_path),
        PLUGIN_PROTOCOL_VERSIONS="1,2",
    )
    prepared = prepare_handshake()
    assert prepared.protocol_version == APP_PROTOCOL_VERSION == 2

    decoded = _decode_handshake_cert(prepared.server_cert_der_b64)
    assert isinstance(decoded.public_key(), rsa.RSAPublicKey)
    assert decoded.public_key().key_size == 4096
    assert decoded.signature_hash_algorithm is not None
    assert decoded.signature_algorithm_oid.dotted_string == "1.2.840.113549.1.1.11"
    orgs = decoded.subject.get_attributes_for_oid(NameOID.ORGANIZATION_NAME)
    assert [attr.value for attr in orgs] == ["nib"]

    out = io.StringIO()
    server, network, address = await start_grpc_server(BaseHarnessServicer(), prepared, stdout=out)
    try:
        body = out.getvalue().strip()
        fields = body.split("|")
        assert len(fields) == 6
        assert fields[0] == str(CORE_PROTOCOL_VERSION) == "1"
        assert fields[1] == "2"
        assert fields[2] == "unix"
        assert fields[3] == address
        assert fields[4] == "grpc"
        assert "=" not in fields[5]
        assert fields[5] == prepared.server_cert_der_b64
        assert network == "unix"
    finally:
        await server.stop()


async def test_health_check_reports_plugin_service_serving_and_shutdown_stops(
    monkeypatch,
    tmp_path,
    restore_stdout,
):
    cert_pem, key_pem, _ = _rsa_client_cert()
    _install_handshake_env(monkeypatch, cert_pem, PLUGIN_UNIX_SOCKET_DIR=str(tmp_path))
    prepared = prepare_handshake()
    out = io.StringIO()
    server, _network, address = await start_grpc_server(BaseHarnessServicer(), prepared, stdout=out)

    server_cert_pem = x509.load_der_x509_certificate(_server_cert_der(prepared)).public_bytes(
        serialization.Encoding.PEM
    )
    credentials = grpc.ssl_channel_credentials(
        root_certificates=server_cert_pem,
        private_key=key_pem,
        certificate_chain=cert_pem,
    )
    channel = grpc.aio.secure_channel(
        f"unix://{address}",
        credentials,
        options=[("grpc.ssl_target_name_override", "localhost")],
    )
    try:
        health_stub = health_pb2_grpc.HealthStub(channel)
        for service_name in ("plugin", ""):
            response = await health_stub.Check(
                health_pb2.HealthCheckRequest(service=service_name),
                timeout=5,
            )
            assert response.status == health_pb2.HealthCheckResponse.SERVING

        try:
            unknown = await health_stub.Check(
                health_pb2.HealthCheckRequest(service="agent_harness"),
                timeout=5,
            )
            assert unknown.status != health_pb2.HealthCheckResponse.SERVING
        except grpc.aio.AioRpcError as exc:
            assert exc.code() == grpc.StatusCode.NOT_FOUND

        shutdown = channel.unary_unary(
            "/plugin.GRPCController/Shutdown",
            request_serializer=lambda b: b,
            response_deserializer=lambda b: b,
        )
        assert await shutdown(b"", timeout=5) == b""
        await asyncio.wait_for(server.wait_for_termination(), timeout=5)
    finally:
        await channel.close()
        await server.stop()


async def test_handshake_scrubs_env_and_redirects_stdout_to_stderr(
    monkeypatch,
    tmp_path,
    capsys,
    restore_stdout,
):
    cert_pem, _key_pem, _ = _rsa_client_cert()
    _install_handshake_env(
        monkeypatch,
        cert_pem,
        PLUGIN_UNIX_SOCKET_DIR=str(tmp_path),
        PLUGIN_MIN_PORT="0",
        PLUGIN_PROTOCOL_VERSIONS="2",
        PLUGIN_EXTRA_SECRET="value",
    )
    prepared = prepare_handshake()
    server, _network, _address = await start_grpc_server(
        BaseHarnessServicer(),
        prepared,
        stdout=io.StringIO(),
    )
    try:
        for key in (
            MAGIC_COOKIE_KEY,
            "PLUGIN_CLIENT_CERT",
            "PLUGIN_UNIX_SOCKET_DIR",
            "PLUGIN_MIN_PORT",
            "PLUGIN_PROTOCOL_VERSIONS",
            "PLUGIN_EXTRA_SECRET",
        ):
            assert key not in os.environ
        print("noise")
        captured = capsys.readouterr()
        assert "noise" not in captured.out
        assert "noise" in captured.err
    finally:
        await server.stop()


async def test_p521_client_cert_accepted(monkeypatch, tmp_path, restore_stdout):
    cert_pem, key_pem, _ = _p521_client_cert()
    _install_handshake_env(monkeypatch, cert_pem, PLUGIN_UNIX_SOCKET_DIR=str(tmp_path))
    prepared = prepare_handshake()
    server, _network, address = await start_grpc_server(
        BaseHarnessServicer(),
        prepared,
        stdout=io.StringIO(),
    )
    try:
        ctx = _client_ssl_context(_server_cert_der(prepared), cert_pem, key_pem)
        reader, writer = await asyncio.wait_for(
            asyncio.open_unix_connection(address, ssl=ctx, server_hostname="localhost"),
            timeout=5,
        )
        writer.close()
        await writer.wait_closed()
        assert reader is not None
        ssl_obj = writer.get_extra_info("ssl_object")
        assert ssl_obj is not None
    finally:
        await server.stop()


async def test_imposter_client_cert_rejected(monkeypatch, tmp_path, restore_stdout):
    trusted_pem, _trusted_key, _ = _rsa_client_cert()
    imposter_pem, imposter_key, _ = _imposter_client_cert()
    _install_handshake_env(monkeypatch, trusted_pem, PLUGIN_UNIX_SOCKET_DIR=str(tmp_path))
    prepared = prepare_handshake()
    server, _network, address = await start_grpc_server(
        BaseHarnessServicer(),
        prepared,
        stdout=io.StringIO(),
    )
    try:
        ctx = _client_ssl_context(_server_cert_der(prepared), imposter_pem, imposter_key)
        rejected = False
        try:
            reader, writer = await asyncio.wait_for(
                asyncio.open_unix_connection(address, ssl=ctx, server_hostname="localhost"),
                timeout=5,
            )
            writer.write(b"x")
            await writer.drain()
            data = await asyncio.wait_for(reader.read(1), timeout=5)
            writer.close()
            await writer.wait_closed()
            rejected = data == b""
        except (ssl.SSLError, OSError, asyncio.IncompleteReadError, ConnectionError):
            rejected = True
        assert rejected
    finally:
        await server.stop()


@pytest.mark.parametrize(
    ("env_key", "env_value"),
    [
        (MAGIC_COOKIE_KEY, "wrong-cookie"),
        ("PLUGIN_CLIENT_CERT", ""),
        ("PLUGIN_CLIENT_CERT", "not-a-valid-pem"),
        ("PLUGIN_PROTOCOL_VERSIONS", "1"),
        ("PLUGIN_MIN_PORT", "-1"),
        ("PLUGIN_MIN_PORT", "70000"),
        ("PLUGIN_MIN_PORT", "not-an-int"),
        ("PLUGIN_MAX_PORT", "80"),
    ],
)
def test_prepare_handshake_rejects_invalid_env(monkeypatch, env_key, env_value):
    cert_pem, _key_pem, _ = _rsa_client_cert()
    _install_handshake_env(monkeypatch, cert_pem)
    if env_key == "PLUGIN_MAX_PORT":
        monkeypatch.setenv("PLUGIN_MIN_PORT", "100")
    monkeypatch.setenv(env_key, env_value)
    with pytest.raises(HandshakeError):
        prepare_handshake()


async def test_container_tcp_mode_binds_0_0_0_0(monkeypatch, restore_stdout):
    cert_pem, key_pem, _ = _rsa_client_cert()
    import socket

    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()

    monkeypatch.setenv(MAGIC_COOKIE_KEY, MAGIC_COOKIE_VALUE)
    monkeypatch.setenv("PLUGIN_CLIENT_CERT", cert_pem.decode("utf-8"))
    monkeypatch.delenv("PLUGIN_UNIX_SOCKET_DIR", raising=False)
    monkeypatch.setenv("PLUGIN_MIN_PORT", str(port))
    monkeypatch.setenv("PLUGIN_MAX_PORT", str(port))
    prepared = prepare_handshake()
    assert prepared.container_tcp is True

    out = io.StringIO()
    server, network, address = await start_grpc_server(
        BaseHarnessServicer(),
        prepared,
        stdout=out,
    )
    try:
        assert network == "tcp"
        assert address == f"0.0.0.0:{port}"
        fields = out.getvalue().strip().split("|")
        assert fields[2] == "tcp"
        assert fields[3] == f"0.0.0.0:{port}"
        ctx = _client_ssl_context(_server_cert_der(prepared), cert_pem, key_pem)
        reader, writer = await asyncio.wait_for(
            asyncio.open_connection("127.0.0.1", port, ssl=ctx, server_hostname="localhost"),
            timeout=5,
        )
        assert reader is not None
        writer.close()
        await writer.wait_closed()
    finally:
        await server.stop()


async def test_owned_unix_dir_cleaned_up_and_caller_dir_preserved(monkeypatch, restore_stdout):
    cert_pem, _key_pem, _ = _rsa_client_cert()
    _install_handshake_env(monkeypatch, cert_pem)
    prepared = prepare_handshake()
    assert prepared.container_tcp is False
    assert prepared.unix_socket_dir == ""

    server, network, address = await start_grpc_server(
        BaseHarnessServicer(),
        prepared,
        stdout=io.StringIO(),
    )
    assert network == "unix"
    owned_dir = Path(address).parent
    assert owned_dir.name.startswith("nib-harness-v2-")
    assert Path(address).exists()
    await server.stop()
    assert not Path(address).exists()
    assert not owned_dir.exists()

    with tempfile.TemporaryDirectory(prefix="nib-caller-dir-") as caller_dir:
        monkeypatch.setenv(MAGIC_COOKIE_KEY, MAGIC_COOKIE_VALUE)
        monkeypatch.setenv("PLUGIN_CLIENT_CERT", cert_pem.decode("utf-8"))
        monkeypatch.setenv("PLUGIN_UNIX_SOCKET_DIR", caller_dir)
        prepared2 = prepare_handshake()
        server2, _net2, addr2 = await start_grpc_server(
            BaseHarnessServicer(),
            prepared2,
            stdout=io.StringIO(),
        )
        assert Path(addr2).parent == Path(caller_dir)
        await server2.stop()
        assert Path(caller_dir).exists()
        assert not Path(addr2).exists()


async def test_proto_contract_v2():
    from nib_harness_sdk import harness_pb2

    assert harness_pb2.TOOL_CATEGORY_META == 4
    assert harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED == 18
    assert harness_pb2.OBSERVATION_CHANNEL_HOOK == 1
    assert harness_pb2.OBSERVATION_CHANNEL_STREAM == 2
    assert harness_pb2.OBSERVATION_CHANNEL_PERMISSION == 3
    frame = harness_pb2.PluginTurnFrame(flush_ack=harness_pb2.FlushAck(flush_id="f"))
    assert frame.WhichOneof("payload") == "flush_ack"


async def test_proxy_disconnect_cancels_backend_rpc(monkeypatch, tmp_path, restore_stdout):
    from nib_harness_sdk import harness_pb2, harness_pb2_grpc

    class BlockingRunTurnServicer(BaseHarnessServicer):
        def __init__(self):
            super().__init__()
            self.started = asyncio.Event()
            self.closed = asyncio.Event()

        async def RunTurn(self, request_iterator, context):
            self.started.set()
            try:
                yield harness_pb2.PluginTurnFrame(
                    event=harness_pb2.SessionEvent(
                        event_id="first",
                        kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                        text="hello",
                    )
                )
                async for _ in request_iterator:
                    pass
            finally:
                self.closed.set()

    cert_pem, key_pem, _ = _rsa_client_cert()
    _install_handshake_env(monkeypatch, cert_pem, PLUGIN_UNIX_SOCKET_DIR=str(tmp_path))
    prepared = prepare_handshake()
    servicer = BlockingRunTurnServicer()
    server, _network, address = await start_grpc_server(
        servicer,
        prepared,
        stdout=io.StringIO(),
    )

    relay_path = str(tmp_path / "relay.sock")
    relay_connections: list[tuple[asyncio.StreamWriter, asyncio.StreamWriter]] = []

    async def relay_pipe(reader, writer):
        try:
            while True:
                data = await reader.read(65536)
                if not data:
                    return
                writer.write(data)
                await writer.drain()
        except (OSError, ssl.SSLError):
            return

    async def relay_handler(client_reader, client_writer):
        upstream_reader, upstream_writer = await asyncio.open_unix_connection(address)
        relay_connections.append((client_writer, upstream_writer))
        t1 = asyncio.create_task(relay_pipe(client_reader, upstream_writer))
        t2 = asyncio.create_task(relay_pipe(upstream_reader, client_writer))
        _done, pending = await asyncio.wait({t1, t2}, return_when=asyncio.FIRST_COMPLETED)
        for task in pending:
            task.cancel()
        await asyncio.gather(*pending, *(_done or ()), return_exceptions=True)
        for writer in (upstream_writer, client_writer):
            with contextlib.suppress(OSError, RuntimeError):
                writer.close()

    relay_server = await asyncio.start_unix_server(relay_handler, path=relay_path)
    server_cert_pem = x509.load_der_x509_certificate(_server_cert_der(prepared)).public_bytes(
        serialization.Encoding.PEM
    )
    credentials = grpc.ssl_channel_credentials(
        root_certificates=server_cert_pem,
        private_key=key_pem,
        certificate_chain=cert_pem,
    )
    channel = grpc.aio.secure_channel(
        f"unix://{relay_path}",
        credentials,
        options=[("grpc.ssl_target_name_override", "localhost")],
    )
    hold_open = asyncio.Event()

    async def request_stream():
        yield harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-disconnect")
        )
        await hold_open.wait()

    call = harness_pb2_grpc.AgentHarnessStub(channel).RunTurn(request_stream())
    try:
        first = await asyncio.wait_for(call.read(), timeout=5)
        assert first.WhichOneof("payload") == "event"
        await asyncio.wait_for(servicer.started.wait(), timeout=5)
        await _wait_until(lambda: bool(relay_connections), timeout=3)

        for client_writer, upstream_writer in relay_connections:
            upstream_writer.transport.abort()
            client_writer.transport.abort()

        with pytest.raises(grpc.aio.AioRpcError) as exc_info:
            await asyncio.wait_for(call.read(), timeout=5)
        assert exc_info.value.code() == grpc.StatusCode.UNAVAILABLE
        await asyncio.wait_for(servicer.closed.wait(), timeout=3)
    finally:
        hold_open.set()
        with contextlib.suppress(Exception):
            await call.cancel()
        await channel.close()
        relay_server.close()
        with contextlib.suppress(Exception):
            await relay_server.wait_closed()
        await server.stop()
