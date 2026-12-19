# Implementation Plan: Slice 222 QC Revise Triage LLM Client & Prompt Parser

## Overview

Implement a minimal single-turn plain-text LLM client in `internal/llmclient`
supporting `openai` (`responses`/`completions`), `azure`, and `anthropic` providers,
then add the host-side revise-triage prompt builder, conservative JSON parser, and
default completer plus runner dependency wiring in `internal/worker/runner`.

## Affected Files

- `internal/llmclient/client.go` — client options/request, validation, transport
  selection (direct vs `llmproxy` UDS), redirect blocking, 1 MiB response cap,
  error redaction, proxy resolution.
- `internal/llmclient/openai.go` — OpenAI/Azure request bodies and response parsing,
  including deterministic `max_completion_tokens` vs `max_tokens` and `json_object`
  prompt guard.
- `internal/llmclient/anthropic.go` — Anthropic request/response wire shape.
- `internal/llmclient/client_test.go` — httptest and UDS coverage for all accepted
  protocols and security constraints.
- `internal/worker/runner/types.go` — `ReviseTriageProxyConfig`, `LLMProxy`, and
  `ReviseTriage` dependency fields.
- `internal/worker/runner/sofa_worker_executor.go` — `prepareRun` proxy passthrough.
- `internal/worker/runner/worker_runner.go` — default `ReviseTriage` completer wiring.
- `internal/worker/runner/revise_triage.go` — prompt builder, strict parser, narrow
  `ReviseTriageCompleter` interface, and `newDefaultReviseTriageCompleter`.
- `internal/worker/runner/revise_triage_test.go` — prompt, parser, completer, and
  wiring tests.

## Old-Path Parity Table

| Existing path / contract | How preserve | Verification |
|---|---|---|
| `WorkerRunnerDeps` existing fields | Add optional fields only; zero-value behavior unchanged when `ReviseTriage` is nil (defaulted) and `LLMProxy` is nil (direct path). | Existing runner tests plus new default-wiring test. |
| `SofaWorkerExecutor.prepareRun` existing bundle wiring | Keep existing control plane/git/blob/sandbox/session/tool deps unchanged; only add `LLMProxy` derived from `describeLLMProxy`. Do not expose `PrimaryUpstreamHost` on revise-triage config. | Existing executor tests plus new passthrough test. |
| Direct LLM HTTP(S) behavior | New client only; no existing code path replaced in this slice. Direct transport uses standard proxy env fallback with custom priority, including NO_PROXY/SOFA_NO_PROXY CIDR matching. | `TestLLMClient_ProxyPrecedence`, `TestLLMClient_NoProxyCIDRAndStandardMatching`, `TestLLMClient_DirectClientHonorsNoProxyCIDR`. |
| UDS `llmproxy` request contract | Call `ep.NewHTTPClient` and `ep.NewRequest`; preserve full escaped endpoint path prefix (`%2F` etc.) and `RawQuery`, keeping direct and UDS targets derived from the same escaped path. Transport authentication stays authoritative: conflicting provider auth headers are not forwarded and the virtual bearer is restored on UDS, while separate configured gateway headers such as `Ocp-Apim-Subscription-Key` are forwarded by the allowlisted `llmproxy` upstream filter. | `TestLLMClient_UDSRoutingPreservesPathAndQuery`, `TestLLMClient_PreservesEscapedPathOnDirectAndUDS`, `TestLLMClient_UDSKeepsVirtualBearerAuthoritative`, `TestLLMClient_UDSRealProxyForwardsAPIMSubscriptionHeader`. |
| Error / secret handling | Never log or return raw API keys, bearer tokens, provider header values (including custom gateway keys such as `Ocp-Apim-Subscription-Key`), or Authorization header values; scrub the full bounded response body before excerpt clipping (without splitting a `[redacted]` marker at the cutoff), and scrub completer parse/client errors at the boundary via `nib/redact`. | `TestLLMClient_RedactsSecretsInErrors`, `TestLLMClient_HTTPErrorRedactsCredentialAcrossExcerptBoundary`, `TestLLMClient_HTTPErrorExcerptDoesNotSplitRedactionMarker`, `TestLLMClient_HTTPErrorRedactsCustomGatewayHeaderValues`, `TestReviseTriageDefaultCompleter_RedactsUntrustedParseErrors`, `TestReviseTriageDefaultCompleter_RedactsContextAndProviderSecretsOnHTTPError`. |
| Prompt output schema | New prompt always requests JSON; conservative parser defaults missing known issues to `keep_blocker`. Parser enforces exact allowed lowercase member names and rejects duplicate members at root and item level, with static diagnostics that never echo untrusted values. Rendered fences enforce byte caps on emitted escaped content at UTF-8/escape-safe boundaries. | `TestBuildReviseTriagePrompt`, `TestParseReviseTriageResponse`, `TestParseReviseTriageResponse_RejectsPermissiveCasingAndDuplicates`, `TestBuildReviseTriagePrompt_RenderedFenceCapsWithExpandingClosingTags`. |

## Validation Strategy

- Unit + httptest tests for each wire format, endpoint path/query construction,
  token-field rule, redirects, body cap, redaction, and proxy precedence.
- Real Unix-socket HTTP server tests for UDS routing and credential gating.
- Prompt injection escaping and truncation boundary tests; UTF-8-safe cuts.
- Strict JSON parser negative tests (malformed, trailing, unknown fields, unknown
  IDs, duplicate IDs, invalid decisions, missing downgrade rationale).
- Runner wiring tests for default completer and proxy passthrough.
- `CGO_ENABLED=0 go test -count=1` and `CGO_ENABLED=1 go test -race -count=1` on
  touched packages, `golangci-lint`, and deadcode/quality checks.
