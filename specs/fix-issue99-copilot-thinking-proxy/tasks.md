# Tasks: Issue #99 Copilot BYOK Thinking-Proxy Shim

## Phase 1 — Contract & Test Skeleton (Red)

- [x] T001 Write failing activation/no-op tests: `NoopShim`, openai+responses, anthropic, hosted/nil, Azure, OpenAI completions/empty wire API, empty/invalid BaseURL, whitespace trimming, `websockets`, and zero sockets/goroutines.
- [x] T002 Write failing proxy routing/security tests: loopback bind, token 403, base-path no double-join, `..` traversal rejection, query merge, redirect non-following, header/auth pass-through, 64 MiB untouched pass-through, `NO_PROXY` child-env protection (including `*`), and no credential/body logging.
- [x] T003 Write failing proxy-env/UDS tests: case-insensitive `harness_env` override of process env (uppercase/lowercase), loopback bypass of `HTTP_PROXY`, universal `Host` rewrite, and plaintext `http` over `SOFA_LLM_PROXY_SOCKET` even with `https://` BaseURL.
- [x] T004 Write failing Responses API tests: Trigger A single/parallel/`web_search_call`+`function_call`; SSE `output_item.done`+`response.completed` dedup; >64 KiB SSE line; Trigger B single/parallel drain readers, trailing drain after idle assistant message, array outputs; Rule 3 clone/ID/encrypted stripping, ZDR non-cloning, negative-cache/different-model subagent safety.
- [x] T005 Write failing Anthropic API tests: Trigger A streaming `thinking_delta`+`signature_delta` and `redacted_thinking`, `count_tokens`; aborted unsigned stream not cached; Trigger B drain after `user(tool_result)`, back-to-back double drain, drain before next prompt, empty stdout, sibling text blocks, strict `user <-> assistant` alternation and `tool_result`-first order; no fabricated signatures.
- [x] T006 Write failing KV-cache byte-identity and streaming tests: untouched body exact bytes; repaired body preserves raw `tools`/`system`/`instructions`/untouched items; `Accept-Encoding` stripped; `Content-Length` updated; chunked SSE flushed before upstream completes; compressed response bypass; 502 on dial/TLS errors.
- [x] T007 Write failing cache/persistence/lifecycle tests: 512-entry and 32 MiB bounds; disk path/permissions/atomicity/symlink safety; load fail-open; empty store dir strictly in-memory; in-process resume preservation; same-ID replacement; `Close()` idempotent and leak-free under `-race`.
- [x] T008 Write failing `server` seam tests in `plugins/sofa-harness-copilot/internal/server/server_test.go`: default shim wrapping BYOK responses, no-op for existing native/azure/completions/websockets, `WithEndpointShim` override, cleanup on `OpenSession` failures and `CloseSession`, `NO_PROXY` child env, resume reuse.

## Phase 2 — Implement `internal/thinkingproxy` (Green)

- [x] T009 Implement `shim.go`: interfaces, activation, loopback listener/server/transport, ref-counted session cache, idempotent `Close`, `childEnv` protection, UDS/proxy wiring.
- [x] T010 Implement `proxyenv.go` and `jsonutil.go`: case-insensitive env overlay, `x/net/http/httpproxy` matcher parity, UDS override, and raw JSON/text helpers.
- [x] T011 Implement `sse.go`: chunk-fed CRLF-capable SSE parser with 8 MiB event cap and no 64 KiB scanner limit.
- [x] T012 Implement `cache.go`: bounded in-memory cache with retained-string accounting, protocol/model-scoped negative state, private symlink-safe atomic disk persistence with `os.Root`, and serialized snapshot-to-rename saves.
- [x] T013 Implement `proxy.go`: token/path validation, header filtering, request inspection with untouched fallback, upstream client/transport, streaming response pass-through and passive tee dispatch.
- [x] T014 Implement `responses.go`: response SSE/JSON capture/dedup/backfill and request grouping/Trigger A/Trigger B/Rule 3 repairs.
- [x] T015 Implement `anthropic.go`: response SSE/JSON block capture and request Trigger A/Trigger B/coalescing repairs.
- [x] T016 Run `go test -race -count=1 ./internal/thinkingproxy/...`, fix failures, and confirm all regression tests are green.

## Phase 3 — Wire Single Server Seam (Green)

- [x] T017 Wire `ProviderEndpointShim` default (`thinkingproxy.NewShim()`), `WithEndpointShim`, `prepareCopilotClient` wrapping before `clientFactory`, `managedSession.endpoint`, failure rollback, `cleanupManagedSession`, and `ResumeSession` preservation in `internal/server/server.go`.
- [x] T018 Run `go test -race -count=1 ./internal/server/...` and verify existing provider/CLI/env tests plus new seam tests pass.

## Phase 4 — Refactor, Lint & Verification

- [x] T019 Run `gofmt`/`gopls format` on changed Go files and inspect diffs for `funlen <= 80` / `gocognit <= 30`; split any long functions without `nolint`.
- [x] T020 Run `golangci-lint run ./internal/thinkingproxy/... ./internal/server/...` in the plugin module and fix all findings.
- [x] T021 Run `(cd plugins/sofa-harness-copilot && go test -race -count=1 ./...)` and confirm 100% pass.
- [x] T022 Re-audit modified paths against allowed boundaries (no `errors.go`, `nib/**`, `proto/**`, root `internal/**`, or other plugins; only the required `x/net` direct promotion in plugin `go.mod`).
- [x] T023 Write `/.sofa/artifacts/summary.md` with mandatory `## Production Wiring` (exact `file:line`) and `## Rerun & Compat Tests` (exact test names), and mark tasks complete.
- [x] T024 Add adversarial QC regression tests for proxy matcher parity, escaped URL, non-POST fidelity, cache isolation/bounds/private-disk/concurrent-save, 1:1 drain matching, capture ordering/completion, and SSE terminal ordering.
- [x] T025 Add production gRPC/server regression tests proving the OpenSession endpoint survives the unary RPC and trimmed provider activation succeeds.
- [x] T026 Run changed-package `go test -race -count=1` and `golangci-lint`, then finalize `summary.md` and mark QC tasks complete.
- [x] T027 Add QC-006 adversarial regression `TestMissingModelDoesNotBorrowReasoning` proving exact normalized model equality (including empty request model) across Responses/Anthropic, negative protection, alias identity, cross-protocol isolation, and one-time explicit-model replay.
- [x] T028 Add QC-007 adversarial regression `TestPaddedModelDoesNotPinOversizedBacking` proving trimmed retained model/protocol/call-ID strings detach from oversized padded input backing arrays while preserving unpadded 32 MiB eviction, 512-turn cap, and small persistent reload controls.
- [x] T029 Add QC-011 adversarial regression `TestExplicitNullStatusIsNotCompletion` proving explicit `status: null` and `incomplete` do not create negative entries or commit reasoning, while omitted and `completed` statuses still record negative entries.
- [x] T030 Add QC-012 adversarial regression `TestTerminalSSEVisibleOnlyAfterCacheCommit` over real HTTP/1.1 proving terminal SSE bytes do not become readable while the persistent cache snapshot is paused (capture runs before `ResponseWriter.Write`), with promptly flushed preterminal and Anthropic `message_stop` controls.
- [x] T031 Add QC-013 adversarial regression `TestEscapedSeparatorDoesNotActivateProtocolRepair` proving `/models%2Fresponses` preserves exact body and forwarded URI while `/responses` still folds, using segment-aware decoded route classification.
- [x] T032 Add QC-014 adversarial regression `TestOversizeRequestCaptureUsesVerifiedModel` plus small-request controls in `TestSmallRequestIdentityCaptureControls`, proving an inspected oversized JSON request retains its exact model/bytes for explicit replay, omitted-model replay stays empty-model scoped, and an uninspectable >64 MiB request disables capture instead of writing empty-model state.
