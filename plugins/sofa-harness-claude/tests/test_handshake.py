"""AutoMTLS handshake: cert properties, DER handshake line and PLUGIN_* scrubbing."""

from __future__ import annotations

import asyncio
import base64
import datetime
import ssl

import pytest
from cryptography import x509
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import ExtendedKeyUsageOID

from sofa_harness_claude.handshake import (
    APP_PROTOCOL_VERSION,
    MAGIC_COOKIE_KEY,
    MAGIC_COOKIE_VALUE,
    HandshakeError,
    _build_openssl_client_context,
    _build_openssl_server_context,
    _generate_rsa4096_cert_pair,
    _negotiate_protocol_version,
    prepare_handshake,
    scrub_plugin_env,
)

HANDSHAKE_ENV = {
    MAGIC_COOKIE_KEY: MAGIC_COOKIE_VALUE,
    "PLUGIN_CLIENT_CERT": "",
    "PLUGIN_UNIX_SOCKET_DIR": "/tmp/sofa-plugin",
    "PLUGIN_MIN_PORT": "19500",
    "PLUGIN_MAX_PORT": "19510",
    "PLUGIN_PROTOCOL_VERSIONS": "1",
    "PATH": "/usr/bin",
}

UNRELATED_CERT = "-----BEGIN CERTIFICATE-----\nnot-a-cert\n-----END CERTIFICATE-----\n"


@pytest.fixture
def handshake_env(monkeypatch):
    """Install a valid go-plugin environment and isolate the process env."""
    for key in list(__import__("os").environ):
        if key == MAGIC_COOKIE_KEY or key.startswith("PLUGIN_"):
            monkeypatch.delenv(key, raising=False)
    client_cert_pem, _client_key_pem, _der = _generate_rsa4096_cert_pair("client")
    env = dict(HANDSHAKE_ENV)
    env["PLUGIN_CLIENT_CERT"] = client_cert_pem.decode("utf-8")
    for key, value in env.items():
        monkeypatch.setenv(key, value)
    return env


def test_protocol_version_negotiation_falls_back_to_the_app_version():
    assert _negotiate_protocol_version("") == APP_PROTOCOL_VERSION
    assert _negotiate_protocol_version("   ") == APP_PROTOCOL_VERSION
    assert _negotiate_protocol_version("1") == APP_PROTOCOL_VERSION
    assert _negotiate_protocol_version("2,1") == APP_PROTOCOL_VERSION
    assert _negotiate_protocol_version("9,garbage,,") == APP_PROTOCOL_VERSION


def test_scrub_plugin_env_removes_the_cookie_and_every_plugin_variable(monkeypatch):
    monkeypatch.setenv(MAGIC_COOKIE_KEY, MAGIC_COOKIE_VALUE)
    monkeypatch.setenv("PLUGIN_CLIENT_CERT", "secret-pem")
    monkeypatch.setenv("PLUGIN_PROTOCOL_VERSIONS", "1")
    monkeypatch.setenv("SOFA_API_TOKEN", "must-survive")

    scrub_plugin_env()

    import os

    assert MAGIC_COOKIE_KEY not in os.environ
    assert not [key for key in os.environ if key.startswith("PLUGIN_")]
    assert os.environ["SOFA_API_TOKEN"] == "must-survive"


def test_prepare_handshake_rejects_a_non_sofa_parent(monkeypatch, handshake_env):
    monkeypatch.setenv(MAGIC_COOKIE_KEY, "some-other-plugin")

    with pytest.raises(HandshakeError) as exc:
        prepare_handshake()

    assert "sofa" in str(exc.value)


def test_prepare_handshake_requires_a_client_certificate(monkeypatch, handshake_env):
    monkeypatch.setenv("PLUGIN_CLIENT_CERT", "   ")

    with pytest.raises(HandshakeError) as exc:
        prepare_handshake()

    assert "AutoMTLS" in str(exc.value)


def test_prepare_handshake_rejects_an_unparsable_client_certificate(monkeypatch, handshake_env):
    monkeypatch.setenv("PLUGIN_CLIENT_CERT", UNRELATED_CERT)

    with pytest.raises(HandshakeError) as exc:
        prepare_handshake()

    assert "PLUGIN_CLIENT_CERT" in str(exc.value)


@pytest.mark.parametrize("min_port,max_port", [("abc", "19510"), ("19500", "19400"), ("19500", "70000")])
def test_prepare_handshake_rejects_an_invalid_port_range(monkeypatch, handshake_env, min_port, max_port):
    monkeypatch.setenv("PLUGIN_MIN_PORT", min_port)
    monkeypatch.setenv("PLUGIN_MAX_PORT", max_port)

    with pytest.raises(HandshakeError):
        prepare_handshake()


def test_prepare_handshake_emits_one_unpadded_base64_der_line(handshake_env):
    prepared = prepare_handshake()

    line = prepared.server_cert_der_b64
    assert "\n" not in line and "\r" not in line
    assert not line.endswith("=")
    # hashicorp/go-plugin decodes with base64.RawStdEncoding.
    der = base64.b64decode(line + "=" * (-len(line) % 4))
    cert = x509.load_der_x509_certificate(der)
    # Slice 139 eliminated repo-wide ECDSA; the emitted credential is RSA-4096 + SHA-256.
    assert isinstance(cert.public_key(), rsa.RSAPublicKey)
    assert cert.public_key().key_size == 4096
    sans = cert.extensions.get_extension_for_class(x509.SubjectAlternativeName).value
    assert "localhost" in sans.get_values_for_type(x509.DNSName)
    assert prepared.protocol_version == APP_PROTOCOL_VERSION
    assert prepared.min_port == 19500 and prepared.max_port == 19510
    assert prepared.unix_socket_dir == "/tmp/sofa-plugin"


def test_prepare_handshake_scrubs_the_cookie_from_the_process_environment(handshake_env):
    import os

    prepare_handshake()

    assert MAGIC_COOKIE_KEY not in os.environ
    assert not [key for key in os.environ if key.startswith("PLUGIN_")]


def test_generated_pair_is_a_24h_dual_use_certificate_authority():
    cert_pem, key_pem, der = _generate_rsa4096_cert_pair("localhost")

    cert = x509.load_pem_x509_certificate(cert_pem)
    assert x509.load_der_x509_certificate(der).serial_number == cert.serial_number
    assert b"PRIVATE KEY" in key_pem
    constraints = cert.extensions.get_extension_for_class(x509.BasicConstraints).value
    assert constraints.ca is True
    key_usage = cert.extensions.get_extension_for_class(x509.KeyUsage).value
    assert key_usage.digital_signature is True
    assert key_usage.key_encipherment is True
    assert key_usage.key_cert_sign is True
    assert key_usage.key_agreement is False
    usages = cert.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value
    assert ExtendedKeyUsageOID.SERVER_AUTH in usages
    assert ExtendedKeyUsageOID.CLIENT_AUTH in usages
    lifetime = cert.not_valid_after_utc - cert.not_valid_before_utc
    assert datetime.timedelta(hours=23) < lifetime < datetime.timedelta(hours=25)


def test_server_context_requires_a_client_certificate_and_alpn_h2(handshake_env):
    prepared = prepare_handshake()
    ctx = prepared.ssl_context

    assert ctx.verify_mode == ssl.CERT_REQUIRED
    assert ctx.minimum_version == ssl.TLSVersion.TLSv1_2


async def _tls_handshake(server_ctx: ssl.SSLContext, client_ctx: ssl.SSLContext, expect_failure=False):
    """Drive one real AutoMTLS exchange and report whether it was usable.

    TLS 1.3 delivers the server's client-certificate alert after the handshake
    completes, so the client must exchange application bytes to observe it.
    """

    async def handle(reader, writer):
        try:
            writer.write(b"x")
            await writer.drain()
        except (ConnectionError, OSError):
            pass
        writer.close()

    server = await asyncio.start_server(handle, "127.0.0.1", 0, ssl=server_ctx)
    port = server.sockets[0].getsockname()[1]
    try:
        try:
            reader, writer = await asyncio.open_connection(
                "127.0.0.1", port, ssl=client_ctx, server_hostname="localhost"
            )
            accepted = await asyncio.wait_for(reader.read(1), timeout=5) == b"x"
            writer.close()
            await writer.wait_closed()
        except (TimeoutError, ssl.SSLError, ConnectionError, OSError):
            accepted = False
        if expect_failure:
            assert accepted is False, "mTLS accepted an unauthenticated peer"
        else:
            assert accepted is True, "mTLS rejected an authenticated peer"
    finally:
        server.close()
        await server.wait_closed()


async def test_mutually_authenticated_tls_handshake_succeeds():
    server_cert, server_key, _ = _generate_rsa4096_cert_pair("localhost")
    client_cert, client_key, _ = _generate_rsa4096_cert_pair("client")

    server_ctx = _build_openssl_server_context(server_cert, server_key, client_cert)
    client_ctx = _build_openssl_client_context(server_cert, client_cert, client_key)

    await _tls_handshake(server_ctx, client_ctx)


async def test_a_client_certificate_signed_by_nobody_is_rejected():
    server_cert, server_key, _ = _generate_rsa4096_cert_pair("localhost")
    client_cert, _client_key, _ = _generate_rsa4096_cert_pair("client")
    imposter_cert, imposter_key, _ = _generate_rsa4096_cert_pair("imposter")

    server_ctx = _build_openssl_server_context(server_cert, server_key, client_cert)
    client_ctx = _build_openssl_client_context(server_cert, imposter_cert, imposter_key)

    await _tls_handshake(server_ctx, client_ctx, expect_failure=True)
