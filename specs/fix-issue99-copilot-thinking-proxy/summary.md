# Summary: Copilot BYOK Thinking-Proxy Shim (Issue #99)

## What Changed

- Added a self-contained, stdlib-only `plugins/sofa-harness-copilot/internal/thinkingproxy/` package exposing:
  - `ProviderEndpointShim` with `Wrap(ctx, providerType, wireAPI, baseURL) (wrappedURL, cleanup, err)`.
  - `NoopShim` / `Noop()`, `NewShim()`, and a session-aware `Shim` with activation scoped strictly to
    custom `openai` + `wire_api="responses"` and `anthropic` endpoints (hosted Copilot, Azure, empty
    base URL, `completions`, and `websockets` remain zero-socket/no-goroutine no-ops).
  - Loopback proxy bound to `127.0.0.1:0` with a 128-bit path token, `http.Flusher` SSE streaming,
    passive SSE/JSON observation, `http.ProxyFromEnvironment`-equivalent `HTTP_PROXY`/`HTTPS_PROXY`/
    `NO_PROXY` handling with session `harness_env` overlay, redirect suppression
    (`http.ErrUseLastResponse`), header passthrough, and zero credential/body logging.
  - Clean lifecycle shutdown via `cleanup()` or context cancellation (context watcher + server/listener
    close + idle-connection close) and bounded per-session disk cache persistence under
    `<SessionStoreDirectory>/thinkingproxy/`.
  - Responses API passive reasoning cache + Trigger A/Trigger B repair (including synthetic
    `read_bash`/`read_powershell` drain turns and Rule 3 fallback with ZDR guards).
  - Anthropic Messages API passive `thinking`/`redacted_thinking` cache + Trigger A restore and
    Trigger B synthetic drain coalescing for `/messages` and `/messages/count_tokens`.
- Wired the shim through a single 15-line `internal/server/server.go` seam (13 additions + 2 deletions):
  package-private `endpointShim` field defaulting to `thinkingproxy.NewShim()`, `BeginSession` cleanup
  defer, `WrapProviderURLTo` in `(*Server).buildProviderConfig`, `TakeEndpoint` ownership transfer on
  create/resume, and `managed.endpoint.Close()` on session cleanup.
- No HCL, `harness "copilot"`, protobuf, `errors.go`, `nib/**`, `internal/**`, or sibling-plugin changes.

## Old-Path Parity

- `server.New()` keeps its zero-argument default and existing options; the shim defaults to
  `thinkingproxy.NewShim()` and tests override the package-private field directly.
- `buildProviderConfig` preserves provider-type validation (`UNSUPPORTED_CAPABILITY` 400), model ID/wire
  model mapping, headers, API key/bearer token, and original `BaseURL` for inactive providers. Active
  wrapping errors surface as INTERNAL 500; `provider == nil` remains nil.
- `OpenSession`, `ResumeSession`, `CloseSession`, `storeSession` replacement, and every failure path retain
  existing response shapes while closing the proxy exactly once.
- `prepareCopilotClient` and `childEnv` behavior are unchanged.
- Removal path: delete `internal/thinkingproxy/` and revert the 15-line `server.go` seam; no public
  configuration or wire contract breaks.

## Production Wiring

- `plugins/sofa-harness-copilot/cmd/sofa-harness-copilot/main.go:10` — production `server.New()` entry point.
- `plugins/sofa-harness-copilot/internal/server/server.go:92` — `Server.endpointShim` field type
  `thinkingproxy.ProviderEndpointShim`.
- `plugins/sofa-harness-copilot/internal/server/server.go:106` — default `thinkingproxy.NewShim()`.
- `plugins/sofa-harness-copilot/internal/server/server.go:652` — `OpenSession` installs session metadata and
  defers failure cleanup via `thinkingproxy.BeginSession`.
- `plugins/sofa-harness-copilot/internal/server/server.go:1425` — `(*Server).buildProviderConfig` wraps
  `out.BaseURL` via `thinkingproxy.WrapProviderURLTo(context.WithoutCancel(ctx), ...)`.
- `plugins/sofa-harness-copilot/internal/server/server.go:793` and
  `plugins/sofa-harness-copilot/internal/server/server.go:807` — resume/create success transfers proxy
  ownership with `thinkingproxy.TakeEndpoint(ctx)` before `storeSession`.
- `plugins/sofa-harness-copilot/internal/server/server.go:1227` — `cleanupManagedSession` closes the endpoint
  (`_ = managed.endpoint.Close()`).
- `plugins/sofa-harness-copilot/internal/thinkingproxy/shim.go:16` — `ProviderEndpointShim` interface.
- `plugins/sofa-harness-copilot/internal/thinkingproxy/shim.go:96` — `NewShim()`.
- `plugins/sofa-harness-copilot/internal/thinkingproxy/shim.go:106` — `(*Shim).Wrap`.
- `plugins/sofa-harness-copilot/internal/thinkingproxy/shim.go:231` — `BeginSession` failure cleanup.
- `plugins/sofa-harness-copilot/internal/thinkingproxy/shim.go:289` — `WrapProviderURLTo`.
- `plugins/sofa-harness-copilot/internal/thinkingproxy/shim.go:316` — `TakeEndpoint` ownership transfer.

## Rerun & Compat Tests

Commands:

```bash
cd plugins/sofa-harness-copilot
go test -race -count=1 ./internal/thinkingproxy/... ./internal/server/...
go vet ./internal/thinkingproxy/... ./internal/server/...
golangci-lint run --config /workspace/.golangci.yml ./internal/thinkingproxy/... ./internal/server/...
```

Exact tests exercised:

- Responses strict DeepSeek loopback mocks:
  - `TestResponsesTriggerAStrictDeepSeekRepair`
  - `TestResponsesTriggerAParallelAndBuiltinCalls`
  - `TestResponsesTriggerBSyntheticDrainStrictDeepSeek`
  - `TestResponsesStreamingPassThroughAndLargeLineBackfill`
  - `TestResponsesRule3FallbackAndZDRGuards`
  - `TestResponsesKVPromptCachePreservationOnRepair`
  - `TestResponsesUpstreamErrorNotCached`
- Anthropic strict loopback mocks:
  - `TestAnthropicTriggerAStrictMockRestoresStreamingThinking`
  - `TestAnthropicTriggerARedactedThinkingAndCountTokens`
  - `TestAnthropicUnsignedOrAbortedStreamNeverFabricatesThinking`
  - `TestAnthropicTriggerBSyntheticDrainCoalescing`
  - `TestAnthropicNegativeCacheAndModelScoping`
  - `TestAnthropicByteIdentityHeadersAndRepairedKVFields`
- Activation, no-op, proxy env, streaming, and lifecycle:
  - `TestActivationAndNoopShim`
  - `TestActivationTrimsWhitespace`
  - `TestWrapActiveBindsLoopbackAndMapsPaths`
  - `TestProxyEnvOverlayAndLoopbackBypass`
  - `TestProxyUsesSessionHarnessEnvOverStaleLowercase`
  - `TestUDSForwardingForcesPlaintextAndUpstreamHost`
  - `TestCloseDoesNotLeakGoroutines`
  - `TestWrapDirectInterfaceCleanupIsIdempotent`
  - `TestWrapShutsDownOnContextCancel`
- Persistence:
  - `TestDiskCachePersistsAcrossShimInstances`
  - `TestEmptySessionStoreKeepsCacheInMemoryOnly`
  - `TestConcurrentWrapsShareSessionCache`
  - `TestDiskCacheSymlinkIsFailOpen`
  - `TestCorruptDiskCacheIsIgnoredAndReplaced`
- Single seam wiring and compatibility:
  - `TestThinkingProxyDefaultActivationAndCloseSessionCleanup`
  - `TestThinkingProxyWithEndpointShimOverrideAndCleanup`
  - `TestThinkingProxyInactiveProvidersAndNoopShimRemainUntouched`
  - `TestOpenSessionProviderAndConfigMapping` (existing provider mapping compatibility)
  - `TestCLIPathDiscoveryPrecedenceAndHarnessEnvIsolation` (existing child env compatibility)

## Verification Results

- `go test -race -count=1 ./internal/thinkingproxy/... ./internal/server/...`: PASS.
- `go vet ./internal/thinkingproxy/... ./internal/server/...`: PASS.
- `golangci-lint run --config /workspace/.golangci.yml ./internal/thinkingproxy/... ./internal/server/...`: 0 issues.
- `gofmt -l` on changed Go files: clean.
- `go list` for `internal/thinkingproxy` production imports: stdlib only.
- `server.go` diff vs base `3bbf1c1`: 13 insertions, 2 deletions (15 changed lines).
