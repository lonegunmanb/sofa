# Tasks: Slice 211

## Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` for Slice 211.

## Red Tests

- [x] T002 Write failing `nib/llmproxy` unit tests for Attempt token issuance,
  revocation, Attempt-switch revocation, missing/invalid token `401`, and
  `ContainerEnv` zero-real-key assertions.
- [x] T003 Write failing `nib/llmproxy` unit tests for allow-listed forwarding,
  real-credential injection via `SecretResolver` (`Scope = "llm_proxy"`),
  non-allow-listed host/metadata rejection, `CONNECT`/absolute-URI rejection,
  3xx redirect blocking, and streamed response secret scrubbing.
- [x] T004 Write failing `nib/sandbox/runtime` tests for the read-only
  `/.nib/llm-proxy.sock` mount and virtual-token env injection plus unchanged
  baseline when unconfigured.
- [x] T005 Write failing `nib/harness/runtime` tests for
  `ApplyLLMProxyToSession`, `MaterializeProviderConfigForLLMProxy`,
  `NewLLMProxyHTTPClient`, and `Open` with `SessionConfig.LLMProxy` using the
  loopback plugin.
- [x] T006 Write the failing `--network=none` container integration test and
  probe helper under `nib/llmproxy/container_integration_test.go` and
  `nib/llmproxy/testdata/containerprobe`.

## Implementation

- [x] T007 Implement `nib/llmproxy` types, manager/Attempt lifecycle, ephemeral
  token generation/revocation, and credential resolution.
- [x] T008 Implement the whitelist-forwarding UDS HTTP gateway, metadata/SSRF
  guard, hop-by-hop/auth header sanitization, 3xx rejection, and response
  stream scrubbing.
- [x] T009 Implement `nib/llmproxy` UDS client/endpoint helpers.
- [x] T010 Add `LLMProxySocketPath`/`LLMProxyToken`/`LLMProxyUpstreamHost`
  fields and `appendLLMProxyArgs` to `nib/sandbox/runtime`, propagating through
  `NodeContainerSpec`/`NodeContainerLayout`.
- [x] T011 Implement `nib/harness/runtime/llm_proxy.go` and wire
  `SessionConfig.LLMProxy` into `GRPCClientOpener.Open`.

## Verification and Artifacts

- [x] T012 Refresh `tests/arch/testdata/nib_dependency_snapshot.json` for the
  new `nib/llmproxy` package.
- [x] T013 Run `go test ./nib/llmproxy/... ./nib/sandbox/runtime/...
  ./nib/harness/runtime/...`, `go test -tags=integration ./nib/llmproxy/...`,
  `go run ./cmd/nibboundary ./nib/...`, and
  `go run ./scripts/check-go-quality.go`.
- [x] T014 Write the factual change and verification summary to
  `specs/211-host-uds-llm-proxy-gateway-and-network-none-verification/summary.md`
  and `/.sofa/artifacts/summary.md`.

## QC-001 Rework — Worker Runtime.LLMProxy() Wiring

- [x] T015 Write failing `nib/worker` tests proving `Runtime.LLMProxy()`
  exposes the active `*llmproxy.Attempt` for a task Attempt, forwards through
  the UDS virtual token to a stub upstream, populates `nib/sandbox/runtime`
  proxy mount/env fields, revokes the previous token with `401` on Attempt
  switch, revokes on task abort with `401`, rolls back the reservation on
  proxy start failure, removes the socket after task completion, returns
  untyped `nil` when unconfigured, and rejects invalid proxy configuration.
- [x] T016 Implement per-Attempt `llmproxy.Manager`/`Attempt` lifecycle in
  `nib/worker/*.go`: worker options, task-scoped `llm_proxy` SecretRef
  filtering, `Runtime.LLMProxy()` return, abort/pause/fence/stop revocation,
  and task-end close/cleanup.
- [x] T017 Refresh `tests/arch/testdata/nib_dependency_snapshot.json` for the
  `nib/worker -> nib/llmproxy` edge, then run `go test ./nib/llmproxy/...
  ./nib/worker/... ./nib/sandbox/runtime/... ./nib/harness/runtime/...`,
  `go test -race ./nib/llmproxy/... ./nib/worker/...`,
  `go test -tags=integration ./nib/llmproxy/...`, `go run ./cmd/nibboundary
  ./nib/...`, and `go run ./scripts/check-go-quality.go`.
- [x] T018 Update both Slice 211 summary files with the worker Runtime wiring
  and verification evidence.
