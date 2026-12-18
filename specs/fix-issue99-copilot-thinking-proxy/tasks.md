# Tasks: Copilot BYOK Thinking-Proxy Shim (Issue #99)

**Feature Directory**: `specs/fix-issue99-copilot-thinking-proxy/`

## Phase 1 — Spec & Characterization

- [ ] T001 Record `## Old-Path Parity Table` for `server.go` seams and confirm allowed write boundaries.
- [ ] T002 Add package skeleton API tests (`ProviderEndpointShim`, `NoopShim`, `NewShim`) and scoped activation/no-op tests before implementation.

## Phase 2 — Environment, URL Mapping & Proxy Core (Red → Green)

- [ ] T003 Add failing tests for whitespace-trimmed activation, zero-socket/no-op cases, loopback `127.0.0.1:0`, token 403/constant-time validation, path-prefix traversal rejection, query merge, and `/v1` no-double-join.
- [ ] T004 Add failing tests for case-insensitive `harness_env` proxy overlay, loopback bypass, `NO_PROXY` childEnv protection (including `*`), universal `Host` rewrite, and UDS `SOFA_LLM_PROXY_SOCKET`/`SOFA_LLM_PROXY_UPSTREAM` plaintext forwarding.
- [ ] T005 Implement `env.go`, loopback listener, URL mapping, header forwarding, redirect suppression, upstream timeouts, and 502 classification.

## Phase 3 — Streaming, KV Preservation & Passive Caching (Red → Green)

- [ ] T006 Add failing tests for zero-buffering SSE pass-through, >64 KiB SSE line handling, 8 MiB oversized-event skip, compressed-response bypass, `Accept-Encoding` stripping, and byte-identical passthrough of untouched JSON (tools/system/instructions/items, Content-Length update).
- [ ] T007 Implement chunk-fed SSE parser, flushed response tee, raw JSON surgery helpers, and bounded cache with model scoping + negative cache.
- [ ] T008 Add failing tests for Responses `output_item.done` + `response.completed` deduplication, delta backfill, multi-call association, and Anthropic `thinking_delta` + `signature_delta` + `redacted_thinking` commit rules (unsigned aborted stream never cached).
- [ ] T009 Implement Responses and Anthropic streaming/non-streaming response caches.

## Phase 4 — Responses API Repair (Red → Green)

- [ ] T010 Add strict DeepSeek loopback mock tests for Trigger A (single, parallel calls, `web_search_call` + `function_call`, exact id/summary/content/encrypted_content restore, no duplicate `rs_*` IDs).
- [ ] T011 Add strict DeepSeek loopback mock tests for Trigger B (single/parallel `read_bash`/`read_powershell`/`read_agent`, trailing drain after idle assistant message, array `output`, empty stdout `(empty)` fold, function output string/array).
- [ ] T012 Add Rule 3 fallback tests (nearest preceding/subsequent and same-model cache, DeepSeek `reasoning_text` + `encrypted_content` clone strips `id`/`encrypted_content`/`status`, OpenAI ZDR never cloned, negative-cached/different-model passthrough, `reasoning.effort == none` skip).
- [ ] T013 Implement Responses grouping, Trigger A restore, Trigger B fold, and Rule 3 fallback.

## Phase 5 — Anthropic Messages Repair (Red → Green)

- [ ] T014 Add strict Anthropic loopback mock tests for Trigger A exact `thinking` + `signature` and `redacted_thinking` restore, `/v1/messages` and `/v1/messages/count_tokens`.
- [ ] T015 Add Trigger B tests (drain after `user(tool_result)`, back-to-back double drain, drain before `user(next_prompt)`, empty stdout `(empty)`, sibling text blocks) asserting `user <-> assistant` alternation, `tool_result`-first ordering, no fabricated signatures.
- [ ] T016 Implement Anthropic caching, Trigger A restore, Trigger B fold, and user-message coalescing.

## Phase 6 — Persistence & Lifecycle (Red → Green)

- [ ] T017 Add tests for bounded cache (512 entries / 32 MiB), role-isolated disk cache path/permissions (`0700`/`0600`), atomic write, symlink safety, in-memory-only when store dir empty, cross-process resume reload, in-process resume preservation, and fail-open I/O.
- [ ] T018 Implement cache persistence and `Close()` (context cancel, `httpServer.Close`, listener close, idle connection close) and verify zero goroutine/socket leaks under `-race`.

## Phase 7 — Single Server Seam (Red → Green)

- [ ] T019 Add failing `server_test.go` tests for `server.New()` default active shim, `WithEndpointShim`, strict no-op providers, wrapped `BaseURL` + `NO_PROXY` childEnv before `clientFactory`, cleanup on `CloseSession`, cleanup on all `OpenSession` failure paths, and resume cache preservation.
- [ ] T020 Wire `thinkingproxy` at `buildProviderConfig`/`OpenSession`/`prepareCopilotClient`/`managedSession` cleanup with `server.go` diff minimal (`<= 15` production lines where feasible).
- [ ] T021 Run targeted copilot tests (`go test -race -count=1 ./internal/thinkingproxy/... ./internal/server/...`).

## Phase 8 — Verification & Artifacts

- [ ] T022 Run `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...`, `go vet ./...`, and `gofmt -l`.
- [ ] T023 Run changed-package lint (`golangci-lint run` if configured) and verify no forbidden imports via `go list`.
- [ ] T024 Write `specs/fix-issue99-copilot-thinking-proxy/summary.md` and `/.sofa/artifacts/summary.md` with mandatory `## Production Wiring` and `## Rerun & Compat Tests`; call `sofa_complete_work`.
