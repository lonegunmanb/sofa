"""Container detection, top-level auth_mode preflight and the 3-tier credential matrix."""

from __future__ import annotations

import os
import sys
from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path

from sofa_harness_claude.backend import (
    AuthenticationError,
    SessionOpenParams,
    UnsupportedCapabilityError,
)

CONTAINER_HARNESS_MARKER = Path("/.sofa/harness")
SESSION_STORE_CONTAINER_PREFIX = "/.sofa/"
DEFAULT_UPSTREAM_BASE_URL = "https://api.anthropic.com"

AUTH_MODES = {"", "auto", "host", "provider"}

SENSITIVE_ENV_KEYS = {
    "ANTHROPIC_API_KEY",
    "ANTHROPIC_AUTH_TOKEN",
    "ANTHROPIC_BASE_URL",
    "ANTHROPIC_CUSTOM_HEADERS",
    "CLAUDE_CONFIG_DIR",
    "CLAUDE_CODE_USE_BEDROCK",
    "CLAUDE_CODE_USE_VERTEX",
    "CLAUDE_CODE_USE_FOUNDRY",
    "CLAUDE_CODE_OAUTH_TOKEN",
}
SENSITIVE_ENV_PREFIXES = ("PLUGIN_",)
PROVIDER_CREDENTIAL_ENV_KEYS = (
    "ANTHROPIC_API_KEY",
    "ANTHROPIC_AUTH_TOKEN",
    "CLAUDE_CODE_OAUTH_TOKEN",
)
# Credentials that always route through the in-memory proxy, never to the child.
PROXY_MANAGED_ENV_KEYS = (
    "ANTHROPIC_API_KEY",
    "ANTHROPIC_AUTH_TOKEN",
    "CLAUDE_CODE_OAUTH_TOKEN",
    "ANTHROPIC_BASE_URL",
    "ANTHROPIC_CUSTOM_HEADERS",
)

LOOPBACK_API_KEY_PLACEHOLDER = "sofa-loopback"


def default_is_container(
    session_store_dir: str = "",
    argv0: str | None = None,
    marker: Path = CONTAINER_HARNESS_MARKER,
) -> bool:
    """Detect the container role without ever consulting harness options."""
    try:
        if marker.exists():
            return True
    except OSError:
        pass
    normalized = (session_store_dir or "").replace("\\", "/")
    if normalized.startswith(SESSION_STORE_CONTAINER_PREFIX):
        return True
    executable = argv0 if argv0 is not None else (sys.argv[0] if sys.argv else "")
    return (executable or "").replace("\\", "/").startswith("/.sofa/harness/")


def parse_auth_mode(harness_options: dict[str, str] | None) -> str:
    """Validate the top-level auth_mode; anything else is an unsupported capability."""
    raw = (harness_options or {}).get("auth_mode", "")
    mode = (raw or "").strip().lower()
    if mode not in AUTH_MODES:
        raise UnsupportedCapabilityError(
            f"unsupported harness option auth_mode={raw!r}; expected auto, host, or provider"
        )
    return mode


def scrub_inherited_env(environ: dict[str, str] | None = None) -> dict[str, str]:
    """Copy the parent environment without any Anthropic/Claude/plugin state."""
    source = dict(os.environ if environ is None else environ)
    cleaned: dict[str, str] = {}
    for key, value in source.items():
        upper = key.upper()
        if upper in SENSITIVE_ENV_KEYS:
            continue
        if any(upper.startswith(prefix) for prefix in SENSITIVE_ENV_PREFIXES):
            continue
        cleaned[key] = value
    return cleaned


def has_header_injection(headers: dict[str, str]) -> bool:
    return any("\r" in key or "\n" in key or "\r" in value or "\n" in value for key, value in headers.items())


def parse_custom_headers(raw: str) -> dict[str, str]:
    """Parse ANTHROPIC_CUSTOM_HEADERS style newline-separated `Name: value` pairs."""
    headers: dict[str, str] = {}
    for line in (raw or "").splitlines():
        name, sep, value = line.partition(":")
        if not sep:
            continue
        name = name.strip()
        value = value.strip()
        if name and value:
            headers[name] = value
    return headers


@dataclass(slots=True)
class ProxyConfig:
    """Upstream credentials and headers the in-memory proxy must inject."""

    upstream_base_url: str
    secret: str
    header_name: str
    extra_headers: dict[str, str] = field(default_factory=dict)

    @property
    def secret_env_key(self) -> str:
        return "ANTHROPIC_AUTH_TOKEN" if self.header_name == "authorization" else "ANTHROPIC_API_KEY"

    @property
    def secrets(self) -> tuple[str, ...]:
        return (self.secret, *self.extra_headers.values())


@dataclass(slots=True)
class AuthResolution:
    """Everything OpenSession needs to configure the Claude SDK child process."""

    mode: str
    claude_config_dir: str
    child_env: dict[str, str]
    proxy: ProxyConfig | None
    secrets: tuple[str, ...] = ()


def _require_provider(params: SessionOpenParams) -> ProxyConfig:
    provider = params.provider
    assert provider is not None
    provider_type = (provider.type or "").strip().lower()
    if provider_type != "anthropic":
        raise UnsupportedCapabilityError(
            f"claude harness only supports provider type 'anthropic', got {provider.type!r}"
        )
    if has_header_injection(dict(provider.headers)):
        raise UnsupportedCapabilityError("provider headers must not contain CR/LF characters")
    api_key = provider.api_key if provider.WhichOneof("auth") == "api_key" else ""
    bearer = provider.bearer_token if provider.WhichOneof("auth") == "bearer_token" else ""
    if not (api_key or bearer):
        raise AuthenticationError(
            "provider.type='anthropic' requires provider.api_key or provider.bearer_token"
        )
    if bearer:
        return ProxyConfig(
            upstream_base_url=(provider.base_url or DEFAULT_UPSTREAM_BASE_URL).rstrip("/"),
            secret=bearer,
            header_name="authorization",
            extra_headers=dict(provider.headers),
        )
    return ProxyConfig(
        upstream_base_url=(provider.base_url or DEFAULT_UPSTREAM_BASE_URL).rstrip("/"),
        secret=api_key,
        header_name="x-api-key",
        extra_headers=dict(provider.headers),
    )


def _require_env_credentials(params: SessionOpenParams) -> ProxyConfig:
    env = params.harness_env
    oauth = env.get("CLAUDE_CODE_OAUTH_TOKEN", "").strip()
    auth_token = env.get("ANTHROPIC_AUTH_TOKEN", "").strip()
    api_key = env.get("ANTHROPIC_API_KEY", "").strip()
    headers = parse_custom_headers(env.get("ANTHROPIC_CUSTOM_HEADERS", ""))
    if has_header_injection(headers):
        raise UnsupportedCapabilityError("ANTHROPIC_CUSTOM_HEADERS must not contain CR/LF characters")

    if oauth:
        secret, header = oauth, "authorization"
    elif auth_token:
        secret, header = auth_token, "authorization"
    elif api_key:
        secret, header = api_key, "x-api-key"
    else:  # pragma: no cover - guarded by the caller
        raise AuthenticationError("no Anthropic credentials found in harness_env")
    return ProxyConfig(
        upstream_base_url=(env.get("ANTHROPIC_BASE_URL") or DEFAULT_UPSTREAM_BASE_URL).rstrip("/"),
        secret=secret,
        header_name=header,
        extra_headers=headers,
    )


def _claude_dir(env: dict[str, str]) -> Path:
    explicit = (env.get("CLAUDE_CONFIG_DIR") or "").strip()
    if explicit:
        return Path(explicit)
    return Path.home() / ".claude"


def host_credentials_present(claude_dir: Path) -> bool:
    for name in (".credentials.json", "credentials.json"):
        candidate = claude_dir / name
        try:
            if candidate.is_file() and candidate.stat().st_size > 0:
                return True
        except OSError:
            continue
    return False


def resolve_auth(
    params: SessionOpenParams,
    is_container_fn: Callable[[str], bool] = default_is_container,
    environ: dict[str, str] | None = None,
) -> AuthResolution:
    """Apply the top-level preflight and the P1/P2/P3 credential matrix."""
    auth_mode = parse_auth_mode(params.harness_options)
    is_container = bool(is_container_fn(params.session_store_directory))
    child_env = scrub_inherited_env(environ)
    child_env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
    child_env["ENABLE_CLAUDEAI_MCP_SERVERS"] = "false"
    # Tool search defers MCP tool schemas behind a synthetic `ToolSearch`
    # helper, which models occasionally imitate by printing raw <tool_use>
    # XML instead of calling the native API. Host tools are exposed eagerly,
    # so pin the standard (non-deferred) tool mode; harness_env can still
    # override this below.
    child_env["ENABLE_TOOL_SEARCH"] = "false"
    # Execute same-batch builtin tools one at a time so their start/complete
    # observations reach the host turn gate in deterministic call order even
    # when the model emits multiple tool_use blocks in one response.
    child_env["CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY"] = "1"

    # Non-sensitive harness_env entries are inherited by the child; credential
    # keys never are, in any mode. CLAUDE_CONFIG_DIR is re-honoured below for the
    # host-login path only, where an explicit directory mirrors codex's CODEX_HOME.
    for key, value in params.harness_env.items():
        if key.upper() in PROXY_MANAGED_ENV_KEYS or key.upper() == "CLAUDE_CONFIG_DIR":
            continue
        child_env[key] = value

    provider_set = params.provider is not None and bool((params.provider.type or "").strip())
    env_provider_credentials = any(
        params.harness_env.get(key, "").strip() for key in PROVIDER_CREDENTIAL_ENV_KEYS
    )

    if auth_mode == "provider":
        # Strict provider semantics: credentials must arrive from an explicit
        # model_provider block (or explicit harness_env credentials) and are
        # always proxied in memory. Never fall back to a host login, even when
        # sandbox.runtime = "host" and ~/.claude credentials are present.
        if params.provider is not None:
            proxy = _require_provider(params)
        elif env_provider_credentials:
            proxy = _require_env_credentials(params)
        else:
            raise AuthenticationError(
                "harness option auth_mode='provider' requires a model_provider block "
                "with api_key or bearer_token (or explicit provider credentials via harness_env)"
            )
        config_dir = _session_config_dir(params, child_env)
        return AuthResolution(
            mode="provider",
            claude_config_dir=config_dir,
            child_env=child_env,
            proxy=proxy,
            secrets=proxy.secrets,
        )

    if auth_mode == "host":
        if is_container:
            raise AuthenticationError(
                "host Claude credentials (~/.claude) are only available when "
                'sandbox.runtime = "host"; use provider credentials inside containers'
            )
        if provider_set:
            raise UnsupportedCapabilityError("auth_mode='host' cannot be combined with provider credentials")
        leaked = [key for key in PROVIDER_CREDENTIAL_ENV_KEYS if params.harness_env.get(key)]
        if leaked:
            raise UnsupportedCapabilityError(
                "auth_mode='host' cannot be combined with harness_env credentials: " + ", ".join(sorted(leaked))
            )

    if provider_set:
        proxy = _require_provider(params)
        config_dir = _session_config_dir(params, child_env)
        return AuthResolution(mode="provider", claude_config_dir=config_dir, child_env=child_env, proxy=proxy, secrets=proxy.secrets)

    if env_provider_credentials:
        proxy = _require_env_credentials(params)
        config_dir = _session_config_dir(params, child_env)
        return AuthResolution(mode="env", claude_config_dir=config_dir, child_env=child_env, proxy=proxy, secrets=proxy.secrets)

    if is_container:
        raise AuthenticationError(
            "no Anthropic credentials supplied and host ~/.claude credentials are unavailable "
            'inside containers; host login requires sandbox.runtime = "host"'
        )

    explicit_dir = (params.harness_env.get("CLAUDE_CONFIG_DIR") or "").strip()
    if explicit_dir:
        child_env["CLAUDE_CONFIG_DIR"] = explicit_dir
    claude_dir = _claude_dir(child_env)
    if not host_credentials_present(claude_dir):
        raise AuthenticationError(
            f"host Claude credentials not found in {claude_dir}; run `claude` login first or pass provider credentials"
        )
    child_env["CLAUDE_CONFIG_DIR"] = str(claude_dir)
    return AuthResolution(mode="host", claude_config_dir=str(claude_dir), child_env=child_env, proxy=None)


def _session_config_dir(params: SessionOpenParams, child_env: dict[str, str]) -> str:
    """Return the role-shared CLAUDE_CONFIG_DIR for provider/env sessions.

    The directory is deliberately *not* keyed by session id: a native fork runs
    in a second process and must locate the source `<uuid>.jsonl` under
    `projects/**`. The `session_store_directory` already isolates the role
    (work vs qc) and the container, so one directory per role is the narrowest
    shared scope that still keeps sessions of other roles unreadable.
    """
    root = params.session_store_directory or child_env.get("TMPDIR") or "/tmp"
    config_dir = Path(root) / "claude-config"
    config_dir.mkdir(parents=True, exist_ok=True)
    try:
        config_dir.chmod(0o700)
    except OSError:
        pass
    return str(config_dir)


def child_env_with_proxy(resolution: AuthResolution, base_url: str) -> dict[str, str]:
    """Final child env: only the loopback base URL and a placeholder key."""
    env = dict(resolution.child_env)
    env["CLAUDE_CONFIG_DIR"] = resolution.claude_config_dir
    if resolution.proxy is not None:
        env["ANTHROPIC_BASE_URL"] = base_url
        env["ANTHROPIC_API_KEY"] = LOOPBACK_API_KEY_PLACEHOLDER
        env.pop("ANTHROPIC_AUTH_TOKEN", None)
        env.pop("CLAUDE_CODE_OAUTH_TOKEN", None)
        env.pop("ANTHROPIC_CUSTOM_HEADERS", None)
    return env
