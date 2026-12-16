# Feature Specification: Slice 211 — Host UDS LLM Proxy Gateway and `--network=none` Verification

## Summary

Implement the Stage 13 host-side Unix-domain-socket model egress gateway in
`nib/llmproxy`, wire it into the `nib` worker task Runtime and sandbox setup,
and adapt the `nib/harness/runtime` session configuration so an Agent sandbox
can run with `--network=none` while still calling a model provider through a
per-Attempt virtual bearer token. Each Attempt receives a dedicated host UDS
mounted read-only inside the container at `/.nib/llm-proxy.sock`, and a
high-entropy ephemeral virtual token that is revoked as soon as the Attempt
ends or is replaced. The host gateway validates the virtual token in memory,
resolves real upstream credentials only through the Slice 208 `SecretResolver`
(`Scope = "llm_proxy"`), and forwards requests only to explicitly allow-listed
upstream model endpoints while refusing non-allow-listed hosts, metadata
addresses, generic tunneling, and all 3xx redirects. No real upstream API key
ever enters the container environment, mounted volumes, harness configuration,
or streamed output.

## User Stories

### US1 — Per-Attempt host UDS listener and ephemeral virtual tokens

As a `nib` worker operator, I can start a dedicated Unix-domain-socket model
gateway for one task Attempt, mount it read-only into a sandbox container at
`/.nib/llm-proxy.sock`, and hand the container only a high-entropy virtual
bearer token and the socket path. When the Attempt finishes or a new Attempt
for the same task starts, the old token is revoked immediately; a revoked
gateway keeps its UDS listener as an HTTP 401 tombstone until `Close()` tears
the socket and directory down.

**Acceptance criteria**:
- `nib/llmproxy` exposes a `Manager` that starts one `Attempt` gateway per
  Attempt; each Attempt owns a dedicated socket directory and socket file, and
  a 256-bit random virtual token encoded as base64url (43 characters).
- `Attempt.ContainerEnv()` returns only the virtual token and UDS entry
  configuration (`SOFA_LLM_PROXY_SOCKET`, `SOFA_LLM_PROXY_TOKEN`,
  `SOFA_LLM_PROXY_UPSTREAM`); it never returns a real API key.
- `Attempt.Revoke()` synchronously marks the token invalid, zeros token memory,
  clears resolved secrets, and leaves the listener answering HTTP `401` for any
  subsequent request with the old token. `Attempt.Close()` revokes the token,
  closes the HTTP server, and removes the socket file and directory.
- Starting a new Attempt for the same task key (Attempt switch) revokes and
  invalidates the previous Attempt's token before the new listener is
  registered; the previous socket continues to answer `401` until it is closed.

### US2 — Allow-listed upstream forwarding with zero real-key exposure

As a security reviewer, I can verify that the gateway resolves the real
upstream credential only in host memory through the Slice 208
`secrets.SecretResolver` restricted to `Scope = "llm_proxy"`, replaces all
client-supplied credentials with that resolved credential on a single
allow-listed upstream request, never follows redirects, and never echoes the
real credential back to the container.

**Acceptance criteria**:
- Requests without a valid virtual token, or with a token revoked by Attempt
  completion/switch, are rejected with HTTP `401` before any secret resolution
  or upstream call.
- Only upstreams explicitly present in the configured allowlist are reachable;
  requests addressing any other `Host` are rejected with HTTP `403` and cause
  zero outbound connections.
- Internal metadata hosts and addresses (`169.254.0.0/16`,
  `100.100.100.200`, `fd00:ec2::254`, `fe80::/10`, and metadata hostnames)
  are always rejected, including as resolved upstream dial targets.
- The gateway rejects `CONNECT` and absolute-URI proxy-form requests, so it
  cannot act as a generic HTTP tunnel proxy.
- Client-provided `Authorization`, `X-Api-Key`, and
  `X-Sofa-LLM-Proxy-Token` headers are stripped before forwarding; the resolved
  real credential is injected in the allow-listed upstream's configured auth
  header.
- Upstream `3xx` responses are never followed (`follow_redirects=False`), never
  forwarded with their `Location` header, and are converted to a structured
  `502` `UPSTREAM_REDIRECT_BLOCKED` error.
- Upstream response bodies are streamed through the task-level Slice 208
  `StreamScrubber`, so a real credential accidentally echoed by an upstream is
  replaced with `[redacted]` before reaching the container.
- `AttemptRequest.SecretRefs` containing a scope other than `llm_proxy` are
  rejected, and credentials are looked up only from
  `ResolvedSecrets.ValuesForScope("llm_proxy")`.

### US3 — `--network=none` sandbox and harness runtime adaptation

As an operator, I can build a sandbox container with `network = "none"`, mount
the Attempt socket at `/.nib/llm-proxy.sock`, and let a harness inside the
container call the gateway with the virtual token while direct external network
access fails. The `nib/harness/runtime` session configuration rewrites the model
provider to the UDS gateway and virtual token and exposes a UDS HTTP client.

**Acceptance criteria**:
- `nib/sandbox/runtime` accepts an optional host LLM proxy socket path, virtual
  token, and upstream host on both `SessionMountLayout` and
  `NodeContainerSpec`; `BuildRunArgs` emits
  `-v <host-socket>:/.nib/llm-proxy.sock:ro`,
  `-e SOFA_LLM_PROXY_SOCKET=/.nib/llm-proxy.sock`,
  `-e SOFA_LLM_PROXY_TOKEN=<virtual-token>`, and
  `-e SOFA_LLM_PROXY_UPSTREAM=<host>` only when configured.
- When no LLM proxy configuration is supplied, rendered container arguments are
  unchanged from the existing baseline.
- `nib/harness/runtime` provides `LLMProxyEndpoint`,
  `ApplyLLMProxyToSession`, `MaterializeProviderConfigForLLMProxy`, and
  `NewLLMProxyHTTPClient`; applying an endpoint replaces any provider API key
  or bearer token with the virtual token, rewrites the provider base URL to the
  UDS-dialable logical upstream host, and injects the `SOFA_LLM_PROXY_*`
  harness environment variables.
- `GRPCClientOpener.Open` applies `SessionConfig.LLMProxy` before building the
  `OpenSessionRequest`, so the plugin receives only the virtual token and UDS
  configuration.
- A real `--network=none` container integration test proves: (1) direct
  external/public network access from inside the container fails; (2) a request
  through `/.nib/llm-proxy.sock` with the virtual token succeeds against a
  local controlled stub upstream; (3) container environment variables, mount
  contents, and captured logs contain zero occurrences of the real upstream API
  key; (4) after `Attempt.Revoke()`, the same container call with the old token
  is rejected with HTTP `401`; and (5) `Attempt.Close()` removes the host
  socket and directory.

### US4 — Worker task Runtime exposes the active per-Attempt LLM proxy

As a `nib` worker operator, I can configure allow-listed model upstreams on a
`TaskWorker` and have every task Attempt run with an active host UDS proxy
capability available through `Runtime.LLMProxy()`. The executor can use that
capability to configure `nib/sandbox/runtime` with the read-only
`/.nib/llm-proxy.sock` mount and virtual-token environment, while the worker
revokes the token when the Attempt ends, is aborted, is fenced, or is replaced.

**Acceptance criteria**:
- A `TaskWorker` constructed with LLM proxy upstreams starts a dedicated
  `llmproxy.Attempt` for each accepted task Attempt using the task `OwnerRef`
  and only the task's `llm_proxy`-scoped `SecretRefs` (other scopes remain
  available to the Slice 208 secret access path and are never passed to the
  gateway).
- `Runtime.LLMProxy()` returns the active Attempt capability for the running
  task; when no LLM proxy is configured, it returns an untyped `nil`.
- The capability exposes the host socket path, in-container
  `/.nib/llm-proxy.sock` path, virtual token, primary upstream host, and
  container environment. Populating `sandboxruntime.SessionMountLayout` or
  `sandboxruntime.NodeContainerSpec` from it renders the proxy socket mount and
  `SOFA_LLM_PROXY_*` environment without any real upstream key.
- Task completion, abort, pause, worker stop, and fencing revoke the active
  Attempt token. Task end closes the listener and removes the socket directory;
  starting a new Attempt for the same task key revokes the previous token, so
  the previous UDS listener answers `401` until it is closed.
- A worker-level test proves `Runtime.LLMProxy()` exposes the active Attempt,
  performs a real UDS forwarding call through the virtual token, renders the
  sandbox mount/env, and observes the Attempt switch `401` and post-completion
  socket cleanup.

## Forbidden Areas

- No real upstream model API key in container environment variables, mounted
  volumes, harness configuration, or logs.
- No generic forward/tunnel HTTP proxy and no automatic redirect following.
- No `sofa/internal`, HCL, `cty`, Git, or `golden` dependency in `nib/llmproxy`.
- No edits under `pkg/nibexecutor/**`, `cmd/sofa-executor/**`, or
  `nib/actor/registry/**`.
- No test backdoors in production code.

## Out of Scope

- Implementing the concrete `sofa.worker.v1` / `sofa.merge.v1` executor logic
  that consumes `Runtime.LLMProxy()` (Slice 212) and updating external
  Python/Node harness plugins to dial UDS natively.
- Non-Linux hosts and isolated-kernel runtimes that require TCP plugin
  transport (`requires loopback port forwarding`); `network = "none"` remains
  rejected for those configurations as before.
