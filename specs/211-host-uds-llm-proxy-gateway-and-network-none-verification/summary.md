# Slice 211 Summary — Host UDS LLM Proxy Gateway and `--network=none` Verification

## Scope and Isolation

- Implemented within the Slice 211 allowed paths:
  - `nib/llmproxy/**`
  - `nib/sandbox/runtime/**`
  - `nib/harness/runtime/**`
  - `nib/worker/*.go`
  - `specs/211-host-uds-llm-proxy-gateway-and-network-none-verification/**`
- Regenerated `tests/arch/testdata/nib_dependency_snapshot.json` to record the
  new `nib/llmproxy` package and the `nib/worker -> nib/llmproxy` edge.
- No files under `pkg/nibexecutor/**`, `cmd/sofa-executor/**`, or
  `nib/actor/registry/**` were modified.
- No test backdoors were added and no `//nolint` complexity exemptions were
  used.

## Implementation

### `nib/llmproxy`

- Added per-Attempt UDS gateway `Manager` and `Attempt` lifecycle.
- Each Attempt receives a dedicated socket directory/listener and a 256-bit
  random base64url virtual token (43 characters), stored as raw bytes plus a
  SHA-256 digest for constant-time comparison.
- `Attempt.Revoke()` invalidates the token, zeroes token material, clears
  resolved secrets, and keeps the UDS listener serving HTTP `401` tombstones.
  `Attempt.Close()` closes the listener and removes the socket and directory.
  Switching Attempts for the same `TaskKey` revokes the previous Attempt first.
- `Attempt.ContainerEnv()` exposes only `SOFA_LLM_PROXY_SOCKET`,
  `SOFA_LLM_PROXY_TOKEN`, and `SOFA_LLM_PROXY_UPSTREAM`; no real credentials
  are ever exposed.
- Credentials resolve lazily through `secrets.SecretResolver` restricted to
  `Scope = "llm_proxy"`; non-`llm_proxy` scopes in `AttemptRequest.SecretRefs`
  are rejected.
- Gateway authenticates before secret resolution or upstream dialing, rejects
  `CONNECT` and absolute-URI proxy-form requests, enforces the configured host
  allowlist, blocks metadata/link-local targets and private targets unless
  explicitly allowed, strips hop-by-hop and client auth headers (including
  `Authorization`, `X-Api-Key`, and `X-Sofa-LLM-Proxy-Token`), injects the real
  upstream credential in host memory, disables redirect following, converts
  `3xx` responses to `502 UPSTREAM_REDIRECT_BLOCKED` without `Location`, and
  streams response bodies through `ResolvedSecrets.Stream()` so echoed
  credentials are redacted.
- Added UDS client helpers (`Endpoint`, request/client constructors) that dial
  the Unix socket and attach the virtual bearer token.

### `nib/sandbox/runtime`

- Added optional LLM proxy socket, token, and upstream hosts fields to
  `SessionMountLayout` and `NodeContainerSpec`, propagated by
  `NodeContainerLayout`.
- Added `appendLLMProxyArgs` to validate all-or-nothing proxy configuration,
  reject reserved `/.nib` mounts and explicit `SOFA_LLM_PROXY_*` env entries,
  mount the socket read-only as `-v <abs>:/.nib/llm-proxy.sock:ro` (rendered
  as `/.nib/llm-proxy.sock`), and inject the three `SOFA_LLM_PROXY_*` env vars.
- When proxy configuration is absent, rendered container arguments remain
  unchanged from the baseline.

### `nib/harness/runtime`

- Added `LLMProxyEndpoint`, `SessionConfig.LLMProxy`,
  `ApplyLLMProxyToSession`, `MaterializeProviderConfigForLLMProxy`, and
  `NewLLMProxyHTTPClient`.
- Applying a proxy endpoint deep-copies provider/session configuration,
  rewrites the provider base URL to the UDS logical upstream host, replaces any
  real provider API key or bearer token with the virtual token, and injects the
  `SOFA_LLM_PROXY_*` harness environment variables without performing host
  environment lookups for real credentials.
- `GRPCClientOpener.Open` applies `SessionConfig.LLMProxy` before converting to
  `OpenSessionRequest`, so plugins receive only the UDS configuration.

### `nib/worker`

- Added optional `Options.LLMProxy *LLMProxyOptions{Upstreams, SocketRoot}`.
  `NewTaskWorker` validates the allowlist and owns an `*llmproxy.Manager`;
  when `Options.LLMProxy` is nil, no manager or listeners are created and
  `Runtime.LLMProxy()` returns untyped `nil`.
- On each accepted task reservation, the worker starts one
  `*llmproxy.Attempt` with an Attempt ID derived from the lease (or
  `<task>/g<generation>-a<attempt>`), a task key (`TaskID`, falling back to
  lease identity) used for Attempt-switch revocation, the task `OwnerRef`, and
  only `SecretRefs` whose scope is `llm_proxy`. Non-`llm_proxy` refs remain on
  the existing task-scoped secret path and are never passed to the gateway.
- The active Attempt is stored on `activeTask` and exposed through
  `taskRuntime.LLMProxy()` as the opaque `executor.LLMProxyManager` handle.
  Executors can type-assert `*llmproxy.Attempt` and copy `SocketPath()`,
  `VirtualToken()`, `PrimaryUpstreamHost()`, `ContainerSocketPath()`, and
  `ContainerEnv()` into `nib/sandbox/runtime` (`LLMProxySocketPath`,
  `LLMProxyToken`, `LLMProxyUpstreamHost`), which renders the read-only
  `/.nib/llm-proxy.sock` mount and `SOFA_LLM_PROXY_*` environment variables.
- Abort and pause handlers, self-fencing (`fenceActiveLocked`), and worker
  stop/context shutdown (`stopActive`) revoke the active Attempt immediately.
  `runTask` closes the Attempt before `removeActive`, so the token is revoked
  and the listener/socket directory are removed before `ActiveTasks()` reaches
  zero. `Manager.Close()` on worker shutdown tears down any remaining attempts.
- If `StartAttempt` fails after reservation, or the reservation is no longer
  usable when the Attempt attaches, the worker rolls back the reservation
  (removing `active`, cancelling, closing any attempt, and clearing resolved
  secrets).
- Added worker-level tests in `nib/worker/llm_proxy_test.go`:
  - `TestWorkerRuntimeExposesActiveAttemptProxyAndSandboxConfig`
  - `TestWorkerLLMProxyAttemptSwitchRevokesPreviousToken`
  - `TestWorkerWithoutLLMProxyConfigReturnsNilRuntimeCapability`
  - `TestNewTaskWorkerRejectsInvalidLLMProxyConfiguration`
  - `TestWorkerAbortTaskRevokesActiveLLMProxyToken`
  - `TestWorkerLLMProxyStartFailureRollsBackReservation`

Concrete `sofa.worker.v1` / `sofa.merge.v1` executor logic that consumes
`Runtime.LLMProxy()` remains Slice 212 scope; the Slice 211 worker Runtime
capability and sandbox handoff are implemented and tested here.

## Verification Evidence

- `go test ./nib/worker/... -count=1` — PASS
- `go test ./nib/llmproxy/... ./nib/sandbox/runtime/... ./nib/harness/runtime/... -count=1` — PASS
- `go test -race ./nib/worker/... ./nib/llmproxy/... -count=1` — PASS
- `go test -tags=integration ./nib/llmproxy/... -count=1` — PASS against the nested Podman engine. `TestNetworkNoneContainerUsesOnlyUDSLLMProxy` proved direct egress fails inside `--network=none`, UDS gateway calls succeed against a local controlled stub upstream, no real API key appears in container env/streams/`podman inspect`, redirects are blocked with zero canary hits, a revoked token receives HTTP `401`, and `Close()` removes the socket. No `formal` or `chaos` build-tagged tests are part of Slice 211.
- `go run ./cmd/nibboundary ./nib/...` — PASS (`[NIB001]` boundary clean)
- `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` and `go test ./tests/arch` — PASS
- `go run ./scripts/check-go-quality.go` — PASS (gofmt, go vet, nibboundary, golangci-lint incl. `funlen <= 80`/`gocognit <= 30`/`errorlint`/`nilerr`/`noctx`/`bodyclose`/`durationcheck`/`nolintlint`, and `go test ./... -count=1`)

## Spec-First Artifacts

- `specs/211-host-uds-llm-proxy-gateway-and-network-none-verification/spec.md`
- `specs/211-host-uds-llm-proxy-gateway-and-network-none-verification/plan.md`
- `specs/211-host-uds-llm-proxy-gateway-and-network-none-verification/tasks.md` (all tasks `[x]`)
- `specs/211-host-uds-llm-proxy-gateway-and-network-none-verification/summary.md`
