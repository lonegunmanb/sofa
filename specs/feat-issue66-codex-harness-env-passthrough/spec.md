# Feature Specification: `sofa-harness-codex` non-credential `harness_env` passthrough

**Feature Branch**: `feat-issue66-codex-harness-env-passthrough`
**Created**: 2026-12-11
**Status**: Implemented
**Issue**: GitHub Issue #66 — `bug(codex-harness): non-credential harness_env entries (e.g. HTTP_PROXY/HTTPS_PROXY) are dropped instead of passed to codex child process`

## Problem Statement

`plugins/sofa-harness-codex/internal/server/server.go` builds the `codex app-server`
child environment from `sanitizeChildEnv(os.Environ())` plus `auth.ExtraEnv` and
`CODEX_HOME`. `req.GetHarnessEnv()` is consulted only for credential preflight
(`hostCredentialEnv`, `hostCodexHome`), so every non-credential entry the host
delivers — `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy`, `NO_PROXY`,
`no_proxy` and custom non-sensitive flags — is silently dropped. Operators behind a
corporate egress proxy therefore see codex requests fail to leave the sandbox, even
though the host supplied the proxy via `harness_env`.

The Python `sofa-harness-claude` plugin already behaves correctly:
`plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py` copies every
`params.harness_env` entry into `child_env`, skipping only the credential keys it
manages itself (`PROXY_MANAGED_ENV_KEYS`) and `CLAUDE_CONFIG_DIR`.

Additionally, `plugins/sofa-harness-codex/internal/server/config.go` renders no
`[shell_environment_policy]` table at all, so codex child shells (the `shell` tool)
inherit codex's default `core` policy, which cannot see forwarded proxy variables.
The frozen Stage 9 slice 130 contract (`docs/stage9/130-plugin-codex-harness.md` §3.2
item 5) requires an explicit `shell_environment_policy` with credential excludes.

## Actors

- **Operator / control plane**: supplies provider credentials through
  `model_provider` and non-credential environment (proxies, custom flags) through
  `harness_env`.
- **`sofa-harness-codex`**: resolves credentials (`resolveAuth`) and launches
  `codex app-server`.
- **`codex app-server` and its `shell` tool**: must observe forwarded proxies while
  never observing a credential.

## User Stories

### US-1 — Forwarded proxy variables reach the codex child process (P0)

As an operator behind an egress proxy, I supply `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`
in `harness_env`, so that `codex app-server` and the commands it runs use the proxy.

**Acceptance scenarios**

1. Given `harness_env` contains `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`
   (and the lowercase spellings), the `codex app-server` child environment carries
   exactly those keys and values.
2. Given `harness_env` contains a custom non-sensitive entry such as
   `CUSTOM_TOOLCHAIN_MIRROR`, the child environment carries it.
3. Every key is forwarded regardless of the resolved `auth_mode`.

### US-2 — Credentials and `CODEX_HOME` stay exclusively owned by `resolveAuth` (P0)

As a security reviewer, I require that forwarding cannot be used to smuggle a
credential or to redirect codex state.

**Acceptance scenarios**

1. `harness_env` entries for `OPENAI_API_KEY`, `AZURE_OPENAI_API_KEY`,
   `CODEX_API_KEY`, `SOFA_CODEX_PROVIDER_API_KEY`,
   `SOFA_CODEX_PROVIDER_AUTHORIZATION`, `SOFA_API_TOKEN`, `PLUGIN_*` and any
   `scrubbedEnvPrefixes`/`scrubbedEnvExact` key are never merged into the child
   environment.
2. A `harness_env["CODEX_HOME"]` value never replaces the `CODEX_HOME` that
   `resolveAuth`/`locateSession` selected for the session.
3. In provider mode the child environment carries exactly the credential variable
   that `resolveAuth` chose (`SOFA_CODEX_PROVIDER_API_KEY` or
   `SOFA_CODEX_PROVIDER_AUTHORIZATION`) and the value comes from `ProviderConfig`.
4. `auth_mode = "host"` combined with harness-env credentials is still rejected with
   `400`, unchanged.

### US-3 — `shell_environment_policy` keeps credential keys out of child shells (P0)

As a security reviewer, I require codex's own `shell` tool to see forwarded
non-credential variables but never a credential.

**Acceptance scenarios**

1. `config.toml` rendered by `writeConfig` contains a
   `[shell_environment_policy]` table whose `exclude` list names
   `SOFA_CODEX_PROVIDER_API_KEY`, `SOFA_CODEX_PROVIDER_AUTHORIZATION`,
   `OPENAI_API_KEY`, `AZURE_OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_HOME`,
   `SOFA_MCP_BRIDGE_TOKEN` and the `*_KEY` / `*_TOKEN` / `*_SECRET` globs.
2. The policy inherits broadly enough (`inherit = "all"`) that forwarded
   `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` are visible to child shells, and keeps
   codex's default excludes enabled.
3. The host-login / fork override path (`overrideArgs`) emits the identical policy
   as `-c shell_environment_policy.*` flags with no credential value on the command
   line.

## Functional Requirements

- **FR-001**: `OpenSession` MUST merge every non-credential `harness_env` entry into
  the `codex app-server` child environment.
- **FR-002**: A key MUST be dropped when `isScrubbedEnvKey` matches it
  (case-insensitive prefix/exact scrub lists) or when it is `CODEX_HOME`.
- **FR-003**: Empty keys, keys containing `=`/NUL, and values containing NUL MUST be
  dropped instead of producing an invalid environment entry.
- **FR-004**: `auth.ExtraEnv` and the session `CODEX_HOME` MUST be merged *after* the
  forwarded entries so `resolveAuth` always wins.
- **FR-005**: `codexConfig.render()` and `codexConfig.overrideArgs()` MUST both emit
  the same `[shell_environment_policy]` (`inherit`, `ignore_default_excludes`,
  `exclude`) contract.
- **FR-006**: No credential value may appear in `config.toml` or in a `-c`
  command-line argument; the policy carries variable names and globs only.

## Non-Goals

- Changing `resolveAuth`'s credential matrix or its error codes.
- Forwarding `harness_env` into MCP upstream `stdio` servers (unchanged).
- Downstream plugins, actor code, scheduler, or Stage 7 Track A IM slices.

## Success Criteria

- **SC-001**: `cd plugins/sofa-harness-codex && go test -race -count=1 ./...` passes.
- **SC-002**: `go run ./scripts/check-go-quality.go` passes (repo-wide `gofmt`,
  `go vet ./...`, `go test ./... -count=1`).
- **SC-003**: New unit tests prove proxy/custom forwarding end to end through a real
  re-executed fake `codex app-server`, and prove credentials and `CODEX_HOME` remain
  governed by `resolveAuth`.
