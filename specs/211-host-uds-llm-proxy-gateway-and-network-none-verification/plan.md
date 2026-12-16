# Implementation Plan: Slice 211

## Constitution Check

- **Spec-first**: `spec.md`, `plan.md`, and `tasks.md` are authored before any
  production code.
- **Strict TDD**: failing unit and container integration tests are written
  before the corresponding implementation.
- **Pure `nib` boundary**: `nib/llmproxy` imports only the standard library,
  `nib/model`, and `nib/worker/secrets`; it has no `sofa/internal`, HCL/`cty`,
  Git, or `golden` imports.
- **No test backdoors**: all behavior is driven through production types
  (`Manager`, `Attempt`, `SecretResolver`, `SessionMountLayout`,
  `LLMProxyEndpoint`) and real Podman containers in the integration suite.
- **Quality gates**: every production function stays within `funlen <= 80` and
  `gocognit <= 30`; `errorlint`, `nilerr`, `noctx`, `bodyclose`, and
  `durationcheck` are respected without complexity `//nolint` exemptions.
- **Slice isolation**: production changes are limited to `nib/llmproxy/**`,
  `nib/sandbox/runtime/**`, `nib/harness/runtime/**`, and `nib/worker/*.go`;
  the generated architecture snapshot is refreshed only to keep
  `go test ./...` green.

## Architecture

### 1. `nib/llmproxy` — per-Attempt UDS model egress gateway

- **Types and contract (`types.go`)**
  - Fixed container contract constants: `ContainerSocketDir = "/.nib"`,
    `ContainerSocketPath = "/.nib/llm-proxy.sock"`, and the three
    `SOFA_LLM_PROXY_*` environment variable names.
  - `Upstream{Host, BaseURL, SecretName, AuthHeader, AuthScheme, ExtraHeaders,
    AllowPrivate}` defines the explicit model-provider allowlist. `Host` is the
    logical `Host` header accepted over UDS; `BaseURL` is the real upstream.
  - `Config{Resolver, Upstreams, SocketRoot}` configures a `Manager`.
  - `AttemptRequest{AttemptID, TaskKey, Owner, SecretRefs, Upstreams}` starts an
    Attempt. Per-Attempt upstreams override manager defaults by canonical host.
  - Structured `ErrorCode` values and JSON error envelope
    `{"error":{"code":...,"message":...}}` carry no secrets.
- **Manager and Attempt lifecycle (`manager.go`)**
  - `Manager.StartAttempt` validates the `OwnerRef` and requires every
    `SecretRef.Scope` to equal `model.SecretScopeLLMProxy`; each Attempt gets a
    256-bit random base64url virtual token (stored as raw bytes plus a SHA-256
    digest for constant-time comparison), a short host temp directory, a
    `unix` listener, and an `http.Server`.
  - Starting an Attempt with the same `TaskKey` revokes the previous Attempt
    first. `Attempt.Revoke` marks the Attempt revoked, zeroes token bytes and
    digest, clears resolved secrets, and keeps the listener answering `401` as
    a tombstone; `Attempt.Close` closes the server and removes the socket file
    and directory. `Manager.Close` closes all Attempts.
  - `Attempt.ContainerEnv` emits only the socket path, virtual token, and
    logical upstream host.
- **Request handling and egress policy (`gateway.go`, `upstream.go`)**
  - Token extraction accepts `Authorization: Bearer <token>`,
    `X-Api-Key: <token>`, or `X-Sofa-LLM-Proxy-Token: <token>` and verifies the
    SHA-256 digest in constant time. Missing/invalid/revoked tokens return
    `401 INVALID_TOKEN` before any secret resolution.
  - Reject `CONNECT` and absolute-URI proxy-form requests; reject unknown
    `Host` values with `403 UPSTREAM_NOT_ALLOWED`.
  - Resolve credentials lazily and once per Attempt through the injected
    `secrets.SecretResolver` (`OwnerRef` plus `Scope = "llm_proxy"`), read the
    credential from `ResolvedSecrets.ValuesForScope("llm_proxy")`, and keep it
    in memory only. Resolution failures return `503 SECRET_UNAVAILABLE` with
    no secret material.
  - Build a safe `http.Transport` whose dialer resolves targets and rejects
    metadata/link-local addresses always and private addresses unless the
    explicitly configured upstream sets `AllowPrivate` (local stub tests).
    The `http.Client` disables redirect following
    (`CheckRedirect` returns `http.ErrUseLastResponse`).
  - Strip hop-by-hop headers and all client auth headers; forward allowed
    request headers; inject the resolved credential using the upstream's
    configured header/scheme. Strip `Accept-Encoding`, reject non-identity
    response encodings, convert any `3xx` response to
    `502 UPSTREAM_REDIRECT_BLOCKED`, and stream response bodies through the
    Attempt `ResolvedSecrets.Stream()` prefix-aware scrubber so real secrets
    are replaced with `[redacted]`.
- **UDS client helpers (`client.go`)**
  - `Endpoint{SocketPath, UpstreamHost, VirtualToken}` builds
    `http://<upstreamHost>/<path>` requests over a Unix-socket transport,
    attaches `Authorization: Bearer <virtualToken>`, and disables redirects.

### 2. `nib/sandbox/runtime` — minimal-privilege socket mount and virtual-token env

- Add `LLMProxySocketPath`, `LLMProxyToken`, and `LLMProxyUpstreamHost` to
  `SessionMountLayout` and `NodeContainerSpec`.
- In `buildRunArgsWithNesting`, `appendLLMProxyArgs` (new `llm_proxy.go`)
  validates an all-or-nothing configuration, mounts the host socket file
  read-only at `/.nib/llm-proxy.sock` (`-v <abs>:/.nib/llm-proxy.sock:ro`),
  and injects the three `SOFA_LLM_PROXY_*` env entries. Validation rejects an
  empty/relative socket path, a malformed token (must be 32–256 base64url
  characters), whitespace/control characters, or a token without a socket.
- `NodeContainerLayout` propagates the three fields into the rendered layout.
  When all fields are empty, the rendered argv is byte-for-byte unchanged.

### 3. `nib/harness/runtime` — UDS endpoint and provider configuration adaptation

- Add `LLMProxyEndpoint{SocketPath, VirtualToken, UpstreamHost}` and
  `SessionConfig.LLMProxy *LLMProxyEndpoint`.
- `ApplyLLMProxyToSession` deep-copies `HarnessEnv` and `Provider`, verifies the
  provider base URL host matches the endpoint upstream host, rewrites the
  provider base URL to `http://<upstreamHost><path>` (dialed over UDS), replaces
  any `APIKey`, `BearerToken`, or auth header with the virtual token, and adds
  `SOFA_LLM_PROXY_SOCKET`, `SOFA_LLM_PROXY_TOKEN`, and
  `SOFA_LLM_PROXY_UPSTREAM` to `HarnessEnv`.
- `MaterializeProviderConfigForLLMProxy` builds a provider config without
  calling any host-environment lookup, so the real credential is never
  materialized on the container-facing path.
- `GRPCClientOpener.Open` applies `cfg.LLMProxy` before converting to the
  protobuf request. `NewLLMProxyHTTPClient` returns an `http.Client` that dials
  the given Unix socket and refuses redirects.

### 4. `nib/worker` — per-Attempt Runtime capability and sandbox handoff

- Add optional `LLMProxyOptions{Upstreams, SocketRoot}` to `worker.Options`.
  `NewTaskWorker` builds an owned `llmproxy.Manager` from the worker's
  `SecretResolver` when configured and leaves it nil otherwise.
- On accepted task reservations, the worker starts one `llmproxy.Attempt` with
  the task `OwnerRef`, a stable task key for Attempt-switch revocation, and
  only the `llm_proxy`-scoped `SecretRefs`. Non-`llm_proxy` refs stay on the
  Slice 208 secret path and are never passed to the gateway.
- Store the `*llmproxy.Attempt` on the active task and return it from
  `taskRuntime.LLMProxy()` (as the opaque `executor.LLMProxyManager` handle,
  untyped nil when disabled). Executors can type-assert
  `*llmproxy.Attempt` and copy `SocketPath`, `VirtualToken`, and
  `PrimaryUpstreamHost` into `sandboxruntime.NodeContainerSpec` or
  `SessionMountLayout`, and use `ContainerSocketPath`/`ContainerEnv` for
  harness configuration.
- Revoke the Attempt token on abort, pause, fence, and worker stop; close the
  Attempt (which revokes, closes the listener, and removes the socket dir) when
  the task run exits. Closing the owned manager on worker stop tears down any
  remaining attempts. A new Attempt for the same task key revokes the previous
  Attempt via `llmproxy.Manager`.

### 5. Verification

- Unit tests in `nib/llmproxy` cover token entropy/revocation, Attempt switch,
  token rejection, whitelist/metadata blocking, auth-header stripping and real
  credential injection, 3xx blocking, streaming scrubbing, and scope
  enforcement.
- Unit tests in `nib/sandbox/runtime` cover the rendered argv mount/env and
  unchanged baseline.
- Unit tests in `nib/harness/runtime` cover session/provider rewrite, no real
  key materialization, and a UDS round trip.
- Worker-level tests in `nib/worker` prove `Runtime.LLMProxy()` exposes the
  active Attempt, forwards through the virtual token to a stubbed upstream,
  configures `nib/sandbox/runtime` with the read-only
  `/.nib/llm-proxy.sock` mount and virtual-token env, revokes the previous
  token with `401` on Attempt switch, removes the socket after completion, and
  returns an untyped nil when LLM proxy is not configured.
- `nib/llmproxy/container_integration_test.go` (`//go:build integration`) builds
  a tiny static probe binary, imports it as a scratch Podman image, starts a
  `--network=none` container through `nib/sandbox/runtime`, and verifies direct
  egress failure, UDS gateway success, zero real-key leakage, redirect
  blocking, and post-revocation `401`.
- Refresh `tests/arch/testdata/nib_dependency_snapshot.json` for the new
  `nib/llmproxy` package and the `nib/worker` dependency edge, then run
  `go test ./nib/llmproxy/... ./nib/worker/... ./nib/sandbox/runtime/...
  ./nib/harness/runtime/...`, `go test -race ./nib/llmproxy/... ./nib/worker/...`,
  `go test -tags=integration ./nib/llmproxy/...`, `go run ./cmd/nibboundary
  ./nib/...`, and `go run ./scripts/check-go-quality.go`.

## Complexity Tracking

No constitution exceptions are required. Two small internal helpers keep the
gateway's forwarding path and Attempt lifecycle below the repository
complexity gates without `//nolint` complexity overrides.
