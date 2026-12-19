# Tasks: Slice 222 QC Revise Triage LLM Client & Prompt Parser

## Spec & Plan
- [x] Write `spec.md` and `plan.md` including the Old-Path Parity Table before production edits.

## LLM Client (`internal/llmclient`)
- [x] Define minimal `Client`, `Options`, and `Request` with no streaming, tools, or retries.
- [x] Implement provider validation, endpoint path construction, and Azure `RawQuery` preservation.
- [x] Implement OpenAI `completions` and `responses` wire bodies and response parsing.
- [x] Implement deterministic `max_completion_tokens` vs `max_tokens` selection and `json_object` JSON prompt guard.
- [x] Implement Azure wire body/response handling with query fidelity.
- [x] Implement Anthropic `/v1` dedup and messages wire body/response handling.
- [x] Implement direct transport with redirect blocking, 1 MiB response cap, and proxy precedence.
- [x] Implement credential-gated `llmproxy` UDS transport using `Endpoint.NewHTTPClient`/`NewRequest` with full path/query preservation.
- [x] Implement `nib/redact` error scrubbing for API keys, bearer tokens, virtual tokens, and auth headers.

## Prompt / Parser / Runner Wiring
- [x] Define `ReviseTriageCompleter`, `ReviseTriagePromptInput`, `ReviseTriageRequest`, and assessment types.
- [x] Implement `BuildReviseTriagePrompt` with five bounded fences, sorted criteria, JSON requirement, and case-insensitive closing-tag escaping.
- [x] Implement strict conservative `ParseReviseTriageResponse` with rejection/default semantics.
- [x] Implement `newDefaultReviseTriageCompleter` with provider credential/header materialization and optional timeout.
- [x] Add `ReviseTriageProxyConfig`, `WorkerRunnerDeps.LLMProxy`, and `WorkerRunnerDeps.ReviseTriage`.
- [x] Pass `SocketPath` and `VirtualToken` through `prepareRun` from `describeLLMProxy`.
- [x] Default `deps.ReviseTriage` to `newDefaultReviseTriageCompleter(deps.LLMProxy)` in `NewWorkerRunner` for deadcode cleanliness.

## Tests (Red-Green-Refactor + Adversarial)
- [x] Cover four wire formats, Azure `?api-version=`, Anthropic `/v1` dedup, and OpenAI token-field rules.
- [x] Cover UDS multi-host routing with full path/query, credential gating, redirect rejection, 1 MiB rejection, and secret redaction.
- [x] Cover proxy precedence through `lookupEnv`.
- [x] Cover prompt fences, truncation bounds, UTF-8 boundaries, sorted criteria, and mixed-case injection escaping.
- [x] Cover parser rejection matrix (malformed, trailing, extra fields, unknown/duplicate IDs, invalid decision, missing rationale) and conservative defaults.
- [x] Cover default completer direct/UDS paths and runner wiring.

## QC Round 1 Repairs (QC-001 … QC-007)
- [x] QC-001: Scrub the full bounded response body before clipping error excerpts and register all provider header values (incl. `Ocp-Apim-Subscription-Key`) with the redactor.
- [x] QC-002: Remove untrusted field names/values from parser diagnostics and scrub context + provider credentials on completer errors.
- [x] QC-003: Preserve base URL escaped path (`RawPath`/`EscapedPath`) when appending provider operations for both direct HTTP and UDS, keeping query intact.
- [x] QC-004: Keep UDS virtual bearer authoritative; do not forward conflicting provider auth headers.
- [x] QC-005: Support standard proxy bypass matching including CIDR entries for `HTTP(S)_PROXY`/`NO_PROXY` and `SOFA_PROXY_URL`/`SOFA_NO_PROXY` while retaining precedence.
- [x] QC-006: Enforce exact allowed JSON member names and reject duplicate members at both object levels before any downgrade.
- [x] QC-007: Apply byte budgets to emitted escaped fence content while keeping UTF-8 and escaped closing tags intact.
- [x] Added adversarial regression tests for all seven findings in `internal/llmclient/client_test.go` and `internal/worker/runner/revise_triage_test.go`.

## QC Round 2 Repairs (QC-008 … QC-009)
- [x] QC-008: Keep `Ocp-Apim-Subscription-Key` out of the UDS conflicting-auth-header filter so configured APIM subscription headers are forwarded through `llmproxy`, while the virtual bearer stays authoritative, other provider auth headers are filtered, and all header values remain redacted in diagnostics.
- [x] QC-009: Make error excerpt truncation marker-safe so a `[redacted]` placeholder is never split mid-marker at the 2048-byte cutoff.
- [x] Added adversarial regression tests: `TestLLMClient_UDSRealProxyForwardsAPIMSubscriptionHeader` (real `llmproxy.Manager`), updated `TestLLMClient_UDSKeepsVirtualBearerAuthoritative`, and `TestLLMClient_HTTPErrorExcerptDoesNotSplitRedactionMarker`.

## Verification Artifacts
- [x] Run targeted `CGO_ENABLED=0 go test -count=1 ./internal/llmclient/... ./internal/worker/runner/...` and `CGO_ENABLED=1 go test -race -count=1` on the same packages, `golangci-lint`, and quality/deadcode checks.
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
