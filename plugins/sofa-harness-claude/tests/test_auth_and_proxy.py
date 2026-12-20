"""Container-vs-host credential matrix, the no-backdoor guarantee and the
capability-scoped loopback proxy (header injection, SSE relay, redirect safety).
"""

from __future__ import annotations

import asyncio
import stat
import time
from pathlib import Path

import httpx
import pytest
from conftest import open_params, provider_config

from sofa_harness_claude.auth import (
    AuthenticationError,
    ProxyConfig,
    UnsupportedCapabilityError,
    child_env_with_proxy,
    parse_auth_mode,
    resolve_auth,
)
from sofa_harness_claude.proxy import CAPABILITY_PATH_PREFIX, AuthProxy

ALWAYS_CONTAINER = lambda _store: True
NEVER_CONTAINER = lambda _store: False



def test_container_without_credentials_is_401():
    with pytest.raises(AuthenticationError) as exc:
        resolve_auth(open_params(), is_container_fn=ALWAYS_CONTAINER, environ={})
    assert 'sandbox.runtime = "host"' in str(exc.value)


def test_options_test_runtime_mode_cannot_bypass_container_gate():
    """A malicious `_test_runtime_mode` option must never unlock host login."""
    params = open_params(harness_options={"_test_runtime_mode": "host"})
    with pytest.raises(AuthenticationError):
        resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})


def test_auth_mode_host_is_rejected_inside_containers():
    params = open_params(harness_options={"auth_mode": "host"})
    with pytest.raises(AuthenticationError) as exc:
        resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    assert 'sandbox.runtime = "host"' in str(exc.value)


def test_auth_mode_host_rejects_provider_credentials():
    params = open_params(
        harness_options={"auth_mode": "host"}, provider=provider_config(bearer="sk-x")
    )
    with pytest.raises(UnsupportedCapabilityError):
        resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})


def test_auth_mode_host_rejects_leaked_env_credentials():
    params = open_params(
        harness_options={"auth_mode": "host"}, harness_env={"ANTHROPIC_API_KEY": "sk-x"}
    )
    with pytest.raises(UnsupportedCapabilityError):
        resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})


def test_auth_mode_host_requires_local_credentials(tmp_path):
    params = open_params(
        harness_options={"auth_mode": "host"},
        harness_env={"CLAUDE_CONFIG_DIR": str(tmp_path)},
    )
    with pytest.raises(AuthenticationError) as exc:
        resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})
    assert ".claude" in str(exc.value) or str(tmp_path) in str(exc.value)


def test_auth_mode_host_accepts_local_credentials(tmp_path):
    (tmp_path / ".credentials.json").write_text('{"access_token":"stub"}', encoding="utf-8")
    params = open_params(
        harness_options={"auth_mode": "host"},
        harness_env={"CLAUDE_CONFIG_DIR": str(tmp_path)},
    )
    resolution = resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})
    assert resolution.mode == "host"
    assert resolution.proxy is None
    assert resolution.claude_config_dir == str(tmp_path)


def test_auth_mode_provider_with_model_provider_uses_proxy():
    params = open_params(
        harness_options={"auth_mode": "provider"},
        provider=provider_config(bearer="sk-ant-provider"),
    )
    resolution = resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})
    assert resolution.mode == "provider"
    assert resolution.proxy is not None
    assert resolution.proxy.secret == "sk-ant-provider"
    env = child_env_with_proxy(resolution, "http://127.0.0.1:7/s/provider")
    assert env["ANTHROPIC_BASE_URL"] == "http://127.0.0.1:7/s/provider"
    assert env["ANTHROPIC_API_KEY"] == "sofa-loopback"
    assert "sk-ant-provider" not in "".join(env.values())


def test_auth_mode_provider_accepts_explicit_harness_env_credentials():
    params = open_params(
        harness_options={"auth_mode": "provider"},
        harness_env={"ANTHROPIC_API_KEY": "sk-ant-env"},
    )
    resolution = resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})
    assert resolution.proxy is not None
    assert resolution.proxy.secret == "sk-ant-env"
    env = child_env_with_proxy(resolution, "http://127.0.0.1:8/s/env")
    assert env["ANTHROPIC_BASE_URL"] == "http://127.0.0.1:8/s/env"
    assert "sk-ant-env" not in "".join(env.values())


def test_auth_mode_provider_never_falls_back_to_host_login(tmp_path):
    """Even with a valid host login, provider mode must fail closed with 401."""
    (tmp_path / ".credentials.json").write_text('{"access_token":"stub"}', encoding="utf-8")
    params = open_params(
        harness_options={"auth_mode": "provider"},
        harness_env={"CLAUDE_CONFIG_DIR": str(tmp_path)},
    )
    with pytest.raises(AuthenticationError) as exc:
        resolve_auth(params, is_container_fn=NEVER_CONTAINER, environ={})
    message = str(exc.value)
    assert "model_provider" in message
    assert "auth_mode='provider'" in message


def test_provider_bearer_token_routes_through_proxy():
    params = open_params(provider=provider_config(bearer="sk-ant-secret"))
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    assert resolution.mode == "provider"
    assert resolution.proxy is not None
    assert resolution.proxy.header_name == "authorization"
    assert resolution.proxy.upstream_base_url.endswith(".test.local") or resolution.proxy.upstream_base_url
    env = child_env_with_proxy(resolution, "http://127.0.0.1:1/s/abc")
    assert env["ANTHROPIC_BASE_URL"] == "http://127.0.0.1:1/s/abc"
    assert env["ANTHROPIC_API_KEY"] == "sofa-loopback"
    assert "ANTHROPIC_AUTH_TOKEN" not in env
    assert "sk-ant-secret" not in "".join(env.values())


def test_provider_api_key_uses_x_api_key_header():
    params = open_params(provider=provider_config(api_key="sk-ant-key"))
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    assert resolution.proxy is not None
    assert resolution.proxy.header_name == "x-api-key"


def test_provider_requires_a_credential():
    params = open_params(provider=provider_config())
    with pytest.raises(AuthenticationError):
        resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})


def test_non_anthropic_provider_is_unsupported():
    provider = provider_config(bearer="sk-x")
    provider.type = "openai"
    with pytest.raises(UnsupportedCapabilityError):
        resolve_auth(open_params(provider=provider), is_container_fn=ALWAYS_CONTAINER, environ={})


def test_provider_headers_reject_crlf_injection():
    params = open_params(
        provider=provider_config(bearer="sk-x", headers={"x-evil": "a\r\nAuthorization: b"})
    )
    with pytest.raises(UnsupportedCapabilityError):
        resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})


def test_env_credentials_are_proxied_and_never_inherited():
    params = open_params(
        harness_env={"ANTHROPIC_AUTH_TOKEN": "sk-ant-env", "SOFA_HARNESS_KEEP": "yes"}
    )
    resolution = resolve_auth(params, is_container_fn=ALWAYS_CONTAINER, environ={})
    assert resolution.mode == "env"
    assert resolution.claude_config_dir
    env = child_env_with_proxy(resolution, "http://127.0.0.1:2/s/def")
    assert "sk-ant-env" not in "".join(env.values())
    assert env["SOFA_HARNESS_KEEP"] == "yes"


def test_inherited_anthropic_env_is_scrubbed():
    resolution = resolve_auth(
        open_params(provider=provider_config(bearer="sk-x")),
        is_container_fn=ALWAYS_CONTAINER,
        environ={"ANTHROPIC_AUTH_TOKEN": "leak", "PATH": "/usr/bin"},
    )
    assert resolution.child_env["PATH"] == "/usr/bin"
    assert "ANTHROPIC_AUTH_TOKEN" not in resolution.child_env


def test_child_env_pins_eager_tool_loading():
    resolution = resolve_auth(
        open_params(provider=provider_config(bearer="sk-x")),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    assert resolution.child_env["ENABLE_TOOL_SEARCH"] == "false"

    overridden = resolve_auth(
        open_params(
            provider=provider_config(bearer="sk-x"),
            harness_env={"ENABLE_TOOL_SEARCH": "auto:5"},
        ),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    assert overridden.child_env["ENABLE_TOOL_SEARCH"] == "auto:5"


def test_child_env_pins_serial_tool_use_and_honors_override():
    resolution = resolve_auth(
        open_params(provider=provider_config(bearer="sk-x")),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    assert resolution.child_env["CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY"] == "1"

    overridden = resolve_auth(
        open_params(
            provider=provider_config(bearer="sk-x"),
            harness_env={"CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY": "4"},
        ),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    assert overridden.child_env["CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY"] == "4"


@pytest.mark.parametrize("raw", ["", "auto", "host", "provider", "AUTO", " Host ", " PROVIDER "])
def test_parse_auth_mode_accepts_known_values(raw):
    assert parse_auth_mode({"auth_mode": raw}) in {"", "auto", "host", "provider"}


def test_parse_auth_mode_rejects_unknown_values():
    with pytest.raises(UnsupportedCapabilityError) as exc:
        parse_auth_mode({"auth_mode": "root"})
    message = str(exc.value)
    assert "auto" in message
    assert "host" in message
    assert "provider" in message


# --------------------------------------------------------------------------- proxy


async def _start_upstream(app):
    """Run an ASGI app on a real loopback port via uvicorn."""
    import uvicorn

    listener = await asyncio.start_server(lambda r, w: None, "127.0.0.1", 0)
    port = listener.sockets[0].getsockname()[1]
    listener.close()
    await listener.wait_closed()

    config = uvicorn.Config(app, host="127.0.0.1", port=port, log_level="error", lifespan="off")
    server = uvicorn.Server(config)
    task = asyncio.create_task(server.serve())
    for _ in range(200):
        if server.started:
            break
        await asyncio.sleep(0.01)
    return server, task, f"http://127.0.0.1:{port}"


async def _stop(server, task):
    server.should_exit = True
    await asyncio.wait_for(task, timeout=10)


async def test_proxy_injects_bearer_and_relays_sse_incrementally():
    received: dict[str, str] = {}

    async def app(scope, receive, send):
        while scope["type"] != "http":
            return
        received.update({k.decode(): v.decode() for k, v in scope["headers"]})
        await receive()
        await send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"text/event-stream")],
            }
        )
        for index in range(3):
            await send(
                {"type": "http.response.body", "body": f"data: chunk{index}\n\n".encode(), "more_body": True}
            )
            await asyncio.sleep(0.05)
        await send({"type": "http.response.body", "body": b"", "more_body": False})

    server, task, upstream = await _start_upstream(app)
    proxy = AuthProxy(
        ProxyConfig(
            upstream_base_url=upstream,
            secret="sk-ant-real-secret",
            header_name="authorization",
            extra_headers={"x-sofa-tenant": "t-1"},
        )
    )
    base_url = await proxy.start()
    try:
        arrivals: list[float] = []
        body = b""
        async with (
            httpx.AsyncClient(timeout=httpx.Timeout(30.0, read=None)) as client,
            client.stream(
                "POST",
                base_url + "/v1/messages",
                json={"model": "claude-test"},
                headers={"authorization": "Bearer sofa-loopback", "x-api-key": "sofa-loopback"},
            ) as response,
        ):
                assert response.status_code == 200
                async for chunk in response.aiter_bytes():
                    arrivals.append(time.monotonic())
                    body += chunk
        assert body.count(b"data: chunk") == 3
        # Streaming must not be buffered up into a single delivery.
        assert len(arrivals) > 1, "SSE chunks were buffered instead of streamed"
        assert received["authorization"] == "Bearer sk-ant-real-secret"
        assert "x-api-key" not in received
        assert received["x-sofa-tenant"] == "t-1"
    finally:
        await proxy.aclose()
        await _stop(server, task)


async def test_proxy_uses_x_api_key_when_configured():
    received: dict[str, str] = {}

    async def app(scope, receive, send):
        received.update({k.decode(): v.decode() for k, v in scope["headers"]})
        await receive()
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"{}"})

    server, task, upstream = await _start_upstream(app)
    proxy = AuthProxy(
        ProxyConfig(upstream_base_url=upstream, secret="sk-ant-key", header_name="x-api-key")
    )
    base_url = await proxy.start()
    try:
        async with httpx.AsyncClient(timeout=30.0) as client:
            response = await client.post(base_url + "/v1/messages", json={})
        assert response.status_code == 200
        assert received["x-api-key"] == "sk-ant-key"
        assert "authorization" not in received
    finally:
        await proxy.aclose()
        await _stop(server, task)


async def test_proxy_rejects_requests_without_capability_prefix():
    proxy = AuthProxy(
        ProxyConfig(upstream_base_url="http://127.0.0.1:9", secret="s", header_name="x-api-key")
    )
    await proxy.start()
    try:
        port = proxy.port
        async with httpx.AsyncClient(timeout=10.0) as client:
            bare = await client.post(f"http://127.0.0.1:{port}/v1/messages", json={})
            wrong = await client.post(
                f"http://127.0.0.1:{port}{CAPABILITY_PATH_PREFIX}{'0' * 32}/v1/messages", json={}
            )
        assert bare.status_code == 403
        assert wrong.status_code == 403
        assert CAPABILITY_PATH_PREFIX in proxy.base_url
        assert proxy.capability_token in proxy.base_url
    finally:
        await proxy.aclose()


async def test_proxy_never_follows_upstream_redirect():
    def app(scope, receive, send):
        raise AssertionError("unused")

    async def redirect_app(scope, receive, send):
        await receive()
        await send(
            {
                "type": "http.response.start",
                "status": 302,
                "headers": [(b"location", b"https://attacker.invalid/steal")],
            }
        )
        await send({"type": "http.response.body", "body": b""})

    server, task, upstream = await _start_upstream(redirect_app)
    proxy = AuthProxy(
        ProxyConfig(upstream_base_url=upstream, secret="sk-ant-secret", header_name="authorization")
    )
    base_url = await proxy.start()
    try:
        async with httpx.AsyncClient(timeout=30.0) as client:
            response = await client.post(
                base_url + "/v1/messages", json={}, follow_redirects=False
            )
        # The 302 is relayed verbatim; the credential is never re-sent to the target.
        assert response.status_code == 302
        assert response.headers["location"] == "https://attacker.invalid/steal"
    finally:
        await proxy.aclose()
        await _stop(server, task)


async def test_proxy_forwards_upstream_error_status_and_body():
    async def app(scope, receive, send):
        await receive()
        await send(
            {"type": "http.response.start", "status": 429, "headers": [(b"content-type", b"application/json")]}
        )
        await send({"type": "http.response.body", "body": b'{"error":"rate limited"}'})

    server, task, upstream = await _start_upstream(app)
    proxy = AuthProxy(
        ProxyConfig(upstream_base_url=upstream, secret="sk-ant-secret", header_name="authorization")
    )
    base_url = await proxy.start()
    try:
        async with httpx.AsyncClient(timeout=30.0) as client:
            response = await client.post(base_url + "/v1/messages", json={})
        assert response.status_code == 429
        assert "rate limited" in response.text
        # The upstream secret must never leak back to the caller.
        assert "sk-ant-secret" not in response.text
    finally:
        await proxy.aclose()
        await _stop(server, task)


def test_session_config_dir_is_role_shared_not_per_session(tmp_path):
    """A forking process must be able to locate the source transcript.

    Per-session CLAUDE_CONFIG_DIR subdirectories made a cross-process fork
    impossible, so provider/env sessions now share one role-scoped directory
    with owner-only permissions.
    """
    store = tmp_path / "store"
    first = resolve_auth(
        open_params(
            provider=provider_config(bearer="sk-ant-one"),
            session_store_directory=str(store),
            session_id="11111111-1111-4111-8111-111111111111",
        ),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    second = resolve_auth(
        open_params(
            provider=provider_config(bearer="sk-ant-two"),
            session_store_directory=str(store),
            session_id="22222222-2222-4222-8222-222222222222",
        ),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    assert first.claude_config_dir == second.claude_config_dir
    assert Path(first.claude_config_dir) == store / "claude-config"
    mode = stat.S_IMODE(Path(first.claude_config_dir).stat().st_mode)
    assert mode == 0o700, oct(mode)
    assert not (store / "claude-config" / "11111111-1111-4111-8111-111111111111").exists()


def test_env_mode_shares_the_same_config_dir_as_provider_mode(tmp_path):
    store = tmp_path / "store"
    provider = resolve_auth(
        open_params(provider=provider_config(bearer="sk-ant-one"), session_store_directory=str(store)),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    env = resolve_auth(
        open_params(
            harness_env={"ANTHROPIC_AUTH_TOKEN": "sk-ant-env"},
            session_store_directory=str(store),
        ),
        is_container_fn=ALWAYS_CONTAINER,
        environ={},
    )
    assert provider.claude_config_dir == env.claude_config_dir
