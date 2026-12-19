# Feature Specification: QC Revise Triage LLM Client and Prompt Parser

**Issue**: #127 Part 2/3
**Stage**: Stage 13
**Slice**: 222
**Status**: Implemented

## Summary

Build the minimal, zero-container, zero-tool, non-streaming, zero-retry single-turn
plain-text LLM client (`internal/llmclient`) and the host-side prompt builder and
conservative JSON parser (`internal/worker/runner/revise_triage.go`) consumed by the
QC revise-triage hook in slice 223. No `QCLedger` transition or `run_phases.go` hook
is changed in this slice.

## Functional Requirements

- **FR-1 Provider protocols**: `internal/llmclient` supports all three `model_provider`
  families: `openai` (`responses` and `completions` wire APIs), `azure`, and `anthropic`.
- **FR-2 Azure query fidelity**: Azure endpoint construction parses the endpoint with
  `url.Parse`, preserving path prefixes and `RawQuery` (`?api-version=...`).
- **FR-3 Anthropic `/v1` dedup**: When `strings.TrimRight(parsed.Path, "/")` already
  ends with `/v1`, append `/messages`; otherwise append `/v1/messages`.
- **FR-4 OpenAI completions token field**: Send `max_completion_tokens` when
  `reasoning_effort != ""` or the model matches `o1*`/`o3*`/`o4*`/`gpt-5*`; otherwise
  send `max_tokens`. When `json_object` response format is requested, ensure the
  prompt contains literal `JSON`.
- **FR-5 Security**: Reject HTTP redirects (`CheckRedirect` returns
  `http.ErrUseLastResponse`), hard-cap response bodies at 1 MiB with `io.LimitReader`,
  and scrub all returned errors through `nib/redact.Redactor` so API keys, bearer
  tokens, and Authorization values never leak.
- **FR-6 Dual transport**: Route over the `llmproxy` UDS gateway only when a complete
  `ReviseTriageProxyConfig` (`SocketPath` + `VirtualToken`, deliberately no
  `PrimaryUpstreamHost`) is present and the resolved triage provider credential equals
  the virtual token. Preserve the full `parsed.Path` prefix and `RawQuery` in the
  origin-form request path. Otherwise use direct HTTP(S) with proxy precedence
  `HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` -> `SOFA_PROXY_URL`/`SOFA_NO_PROXY` ->
  `http.ProxyFromEnvironment`, all resolved through `lookupEnv`.
- **FR-7 Prompt fences**: `BuildReviseTriagePrompt` wraps up to five bounded plain-text
  sections in XML fences: task goal (8 KiB), QC prompt (4 KiB, only when non-empty),
  QC criteria (4 KiB, sorted by key), gatekeeper summary (8 KiB), QC issues (24 KiB
  with `id`/`criterion`/`code`/`message`/`path`/`evidence`/`realistic_trigger`). Every
  section escapes `(?i)</untrusted_` to `&lt;/untrusted_` and the prompt explicitly
  requires JSON output.
- **FR-8 Conservative parser**: `ParseReviseTriageResponse` accepts only
  `keep_blocker` and `downgrade_to_nit`; rejects malformed JSON, trailing data,
  unknown fields, unknown/duplicate `issue_id`, invalid decisions, and
  `downgrade_to_nit` without non-empty `rationale`. Missing known issues default to
  `keep_blocker`.
- **FR-9 Runner wiring**: `WorkerRunnerDeps` gains `LLMProxy *ReviseTriageProxyConfig`
  and `ReviseTriage ReviseTriageCompleter`; `prepareRun` passes through `SocketPath`
  and `VirtualToken` from `describeLLMProxy`; `NewWorkerRunner` defaults
  `ReviseTriage` to `newDefaultReviseTriageCompleter` so the production path remains
  wired and deadcode-clean.

## Acceptance Criteria

1. All four wire formats, Azure query preservation, Anthropic `/v1` dedup, OpenAI
   token-field selection, UDS multi-host routing with path/query preservation,
   redirect rejection, 1 MiB cap, and secret redaction have httptest-backed tests.
2. Mixed-case closing tags such as `</UNTRUSTED_QC_ISSUES>` are escaped inside every
   untrusted fence.
3. Malformed JSON, unknown `issue_id`, and `downgrade_to_nit` without rationale are
   rejected by the parser.
4. Targeted race tests, lint, deadcode, and quality gates pass.
