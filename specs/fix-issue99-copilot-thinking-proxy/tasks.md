# Tasks: Copilot BYOK Thinking-Proxy Shim (Issue #99)

**Feature Directory**: `specs/fix-issue99-copilot-thinking-proxy/`

## Phase 1 — Spec & Characterization

- [x] T001 Record `## Old-Path Parity Table` for `server.go` seams and confirm allowed write boundaries.
- [x] T002 Add package skeleton API tests (`ProviderEndpointShim`, `NoopShim`, `NewShim`) and scoped activation/no-op tests before implementation.

## Phase 2 — Environment, URL Mapping & Proxy Core (Red → Green)

- [x] T003 Add failing tests for whitespace-trimmed activation, zero-socket/no-op cases, loopback `127.0.0.1:0`, token 403/constant-time validation, path-prefix traversal rejection, query merge, and `/v1` no-double-join.
- [x] T004 Add failing tests for case-insensitive `harness_env` proxy overlay, loopback bypass, `ProtectChildEnv` (`*` preservation), universal `Host` rewrite, and UDS `SOFA_LLM_PROXY_SOCKET`/`SOFA_LLM_PROXY_UPSTREAM` plaintext forwarding.
- [x] T005 Implement `env.go`, loopback listener, URL mapping, header forwarding, redirect suppression, upstream timeouts, and 502 classification.

## Phase 3 — Streaming, KV Preservation & Passive Caching (Red → Green)

- [x] T006 Add failing tests for zero-buffering SSE pass-through, >64 KiB SSE line handling, 8 MiB oversized-event skip, compressed-response bypass, `Accept-Encoding` stripping, and byte-identical passthrough of untouched JSON (tools/system/instructions/items, Content-Length update).
- [x] T007 Implement chunk-fed SSE parser, flushed response tee, raw JSON surgery helpers, and bounded cache with model scoping + negative cache.
- [x] T008 Add failing tests for Responses `output_item.done` + `response.completed` deduplication, delta backfill, multi-call association, and Anthropic `thinking_delta` + `signature_delta` + `redacted_thinking` commit rules (unsigned aborted stream never cached).
- [x] T009 Implement Responses and Anthropic streaming/non-streaming response caches.

## Phase 4 — Responses API Repair (Red → Green)

- [x] T010 Add strict DeepSeek loopback mock tests for Trigger A (single, parallel calls, `web_search_call` + `function_call`, exact id/summary/content/encrypted_content restore, no duplicate `rs_*` IDs).
- [x] T011 Add strict DeepSeek loopback mock tests for Trigger B (single/parallel `read_bash`/`read_powershell`/`read_agent`, trailing drain after idle assistant message, array `output`, empty stdout `(empty)` fold, function output string/array).
- [x] T012 Add Rule 3 fallback tests (nearest preceding/subsequent and same-model cache, DeepSeek `reasoning_text` + `encrypted_content` clone strips `id`/`encrypted_content`/`status`, OpenAI ZDR never cloned, negative-cached/different-model passthrough, `reasoning.effort == none` skip).
- [x] T013 Implement Responses grouping, Trigger A restore, Trigger B fold, and Rule 3 fallback.

## Phase 5 — Anthropic Messages Repair (Red → Green)

- [x] T014 Add strict Anthropic loopback mock tests for Trigger A exact `thinking` + `signature` and `redacted_thinking` restore, `/v1/messages` and `/v1/messages/count_tokens`.
- [x] T015 Add Trigger B tests (drain after `user(tool_result)`, back-to-back double drain, drain before `user(next_prompt)`, empty stdout `(empty)`, sibling text blocks) asserting `user <-> assistant` alternation, `tool_result`-first ordering, no fabricated signatures.
- [x] T016 Implement Anthropic caching, Trigger A restore, Trigger B fold, and user-message coalescing.

## Phase 6 — Persistence & Lifecycle (Red → Green)

- [x] T017 Add tests for bounded cache (512 entries / 32 MiB), role-isolated disk cache path/permissions (`0700`/`0600`), atomic write, symlink safety, in-memory-only when store dir empty, cross-process resume reload, in-process resume preservation, and fail-open I/O.
- [x] T018 Implement cache persistence and `Close()` (context-cancel watcher, `httpServer.Close`, listener close, idle connection close) and verify zero goroutine/socket leaks under `-race` (`TestCloseDoesNotLeakGoroutines`, `TestWrapShutsDownOnContextCancel`).

## Phase 7 — Single Server Seam (Red → Green)

- [x] T019 Add failing `server_test.go` tests for `server.New()` default active shim, direct `endpointShim` override, strict no-op providers, wrapped `BaseURL` before `clientFactory`, cleanup on `CloseSession`, cleanup on all `OpenSession` failure paths, and wrap error handling.
- [x] T020 Wire `thinkingproxy` at `buildProviderConfig`/`OpenSession`/`startCopilotSession`/`cleanupManagedSession` using `BeginSession`, `TakeEndpoint`, and `WrapProviderURLTo`; final `server.go` diff is 13 additions + 2 deletions = 15 changed lines.
- [x] T021 Run targeted copilot tests (`go test -race -count=1 ./internal/thinkingproxy/... ./internal/server/...`).

## Phase 8 — Verification & Artifacts

- [x] T022 Run changed-package `go test -race -count=1 ./internal/thinkingproxy/... ./internal/server/...`, `go vet`, and `gofmt -l`.
- [x] T023 Run `golangci-lint run --config /workspace/.golangci.yml ./internal/thinkingproxy/... ./internal/server/...` (0 issues) and verify stdlib-only imports via `go list`.
- [x] T024 Write `specs/fix-issue99-copilot-thinking-proxy/summary.md` and `/.sofa/artifacts/summary.md` with mandatory `## Production Wiring` and `## Rerun & Compat Tests`; call `sofa_complete_work`.

## Phase 9 — QC-001 Rework (Anthropic Trigger A Leading-Block Check)

- [x] T025 Add failing regression tests `TestAnthropicTriggerAPrependsCachedThinkingWhenLeadingBlockMissing` (exact cache fixture with late `thinking` after prose must prepend the exact cached signature at `content[0]`) and `TestAnthropicTriggerADoesNotDuplicateLeadingCachedThinking` (already-leading exact cached thinking remains byte-identical with no duplicate).
- [x] T026 Change `applyAnthropicTriggerA` to skip only when the leading content block is `thinking`/`redacted_thinking` via `messageHasLeadingThinkingBlock`, preserving prose, late blocks, `tool_use` data, and the exact cached signature; keep `messageHasThinkingBlock` for activation and Trigger B.
- [x] T027 Re-run focused regression tests, changed-package `go test -race`, `go vet`, `gofmt`, and `golangci-lint`; update summaries.
