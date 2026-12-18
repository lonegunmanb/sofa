# Fix Issue #99 — Pluggable removable thinking-proxy shim for Copilot BYOK

## Problem

Upstream Copilot CLI has a BYOK thinking-mode history-replay bug (`github/copilot-cli#5145`):

1. **Trigger A — Dropped reasoning on tool-call turns**: Copilot CLI drops the `reasoning` / `thinking` block when replaying a thinking-enabled tool-call turn (for example a turn whose prose `content` is `""`).
2. **Trigger B — Synthetic background-task drain turn**: when a background shell/subagent completes, Copilot CLI injects a runtime-synthesized, model-less `assistant.message` with empty prose and tool requests such as `read_bash`, `read_powershell`, `read_agent`, etc., and no reasoning fields at all.

DeepSeek (`wire_api = "responses"`, thinking mode on by default) and Anthropic-compatible (`/v1/messages`) thinking providers reject subsequent requests with HTTP 400 (`reasoning_text` / `thinking` must be passed back).

## Goal

Add a removable, zero-config, local loopback (`127.0.0.1:0`) transparent HTTP reverse-proxy shim inside `plugins/sofa-harness-copilot/internal/thinkingproxy/` that passively learns the upstream reasoning/thinking blocks and repairs outbound BYOK requests without changing any HCL schema, protobuf, public config, or other plugin.

## Scope & Non-Goals

- **In scope**: `plugins/sofa-harness-copilot/internal/thinkingproxy/**`, the single BYOK endpoint/cleanup seam in `plugins/sofa-harness-copilot/internal/server/server.go` plus its test, and `specs/fix-issue99-copilot-thinking-proxy/**`.
- **Out of scope**: HCL schemas, `harness "copilot"` options, protobuf, root `internal/**`, `nib/**`, other plugins, and `errors.go`. The package uses Go stdlib plus `golang.org/x/net/http/httpproxy`; `golang.org/x/net v0.61.0` is promoted from `// indirect` to a direct `require` in `plugins/sofa-harness-copilot/go.mod` with no version change, as required by Issue #99.

## Architectural Constraints

1. **Zero public contract changes**: removing the shim in the future must only require deleting `internal/thinkingproxy/` and the small server seam.
2. **Self-contained shim**: `ProviderEndpointShim` with `Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (wrappedURL string, cleanup func(), err error)` plus `NoopShim`, `NewShim()`, and an optional session-aware extension (`WrapSession`) used by the server for per-session env/cache/child-env wiring. `server.New()` defaults to `NewShim()` and exposes `WithEndpointShim(...)`.
3. **Scoped automatic activation** (all fields whitespace-trimmed): only custom BYOK `openai` + `wire_api == "responses"` or `anthropic` with an `http(s)` `BaseURL`, and never for `transport == "websockets"`. Strictly zero sockets/goroutines and untouched `childEnv` for hosted Copilot (`provider == nil`), Azure, empty BaseURL, OpenAI `completions`/empty `wire_api`, and websockets.
4. **Loopback security**: bind strictly to `127.0.0.1:0`; expose `http://127.0.0.1:<port>/_shim/<128-bit-hex><upstream-escaped-path>`; constant-time token check (`403` on mismatch); validate stripped path retains upstream base path and contains no `..` traversal; merge upstream and request queries; disable redirects (`http.ErrUseLastResponse`); forward auth/custom headers and bodies untouched; never log credentials or bodies.
5. **Proxy & UDS routing**:
   - No `http.ProxyFromEnvironment`. Resolve `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` from `os.Environ()` overlaid case-insensitively by `harness_env` (uppercase in `harness_env` overrides stale lowercase in process env and vice versa), then delegate ordinary proxy selection to `golang.org/x/net/http/httpproxy.Config.ProxyFunc()` for exact `NO_PROXY`/port/subdomain/wildcard parity, with loopback upstream bypass.
   - Update `childEnv` `NO_PROXY` and `no_proxy` to include `127.0.0.1,localhost,::1`, preserving `*` verbatim.
   - Always rewrite `outReq.Host = upstreamURL.Host`.
   - When `SOFA_LLM_PROXY_SOCKET` is non-empty in the merged session env, dial Unix socket with `Proxy: nil`, force `outReq.URL.Scheme = "http"`, and set `Host`/`URL.Host` to `SOFA_LLM_PROXY_UPSTREAM` when set (else `upstreamURL.Host`).
6. **Streaming & KV-cache preservation**:
   - Stream response bytes to the client with `http.Flusher` as they arrive; no full-body buffering for SSE.
   - Chunk-fed SSE line parser without `bufio.Scanner` (64 KiB ceiling). Enforce `>= 8 MiB` per-event safety cap; skip only oversized events. Dispatch only blank-line-terminated events, and feed capture/parser before `ResponseWriter.Write` so terminal cache commits finish before any bytes that can expose a terminal event reach clients (not merely before `Flush`); nonterminal chunks still stream promptly.
   - Classify protocol routes from the forwarded escaped path by splitting on literal `/` and decoding each route segment separately; escaped separators (`%2f`/`%2F`) are opaque segment data and must never activate `/responses` or `/messages` repair/capture.
   - Strip inbound `Accept-Encoding` and set `Transport.DisableCompression = true`; if upstream still compresses (`Content-Encoding` not empty/`identity`), bypass the tee parser and stream raw bytes + headers untouched.
   - No global `http.Client.Timeout` or server `WriteTimeout`; bound only dial and TLS handshake. Upstream dial/handshake errors return `502 Bad Gateway`.
   - Parse top-level requests into `map[string]json.RawMessage`, preserving `tools`, `system`, `instructions`, and untouched `input[i]`/`messages[i]` elements byte-for-byte. Only eligible `POST` requests are inspected/repaired/captured; non-POST bodies and lengths pass through unchanged. Preserve escaped base/request paths without double-joining. If no repairs are needed, body > 64 MiB, or body is non-JSON, forward original bytes untouched. For an oversized request, retain response capture only when the known `Content-Length` equals the bytes read and the inspected prefix is one complete JSON object followed only by whitespace, using its normalized request model; if request identity cannot be established, disable capture instead of writing empty-model state. When rewritten, update `Content-Length` and strip static and `Connection`-listed hop-by-hop headers.
7. **Cache & persistence**:
   - Bound per-session cache to `<= 512` turn entries and `<= 32 MiB`, guarded by `sync.RWMutex`, counting all retained protocol/model/call-ID/block bytes, and detaching retained trimmed strings from oversized caller backing storage.
   - Record negative cache entries for call IDs / `tool_use.id`s only from completed responses that genuinely contained zero reasoning/thinking blocks; never repair, fold, or clone onto them. Fence lookup, conflict removal, and negative protection by exact normalized `(protocol, model)` equality, including when the request model is empty, and never treat an empty request model as a wildcard or substitute a response-reported alias.
   - Scope model-level observed-thinking state by request model, preserving the request model identity (including empty) when an upstream response resolves a model alias.
   - When `SessionStoreDirectory` is non-empty, persist/load `<SessionStoreDirectory>/thinkingproxy/<hex(sha256(sessionID))>.json` (`0700` dir, `0600` temp + atomic rename, symlink-safe via `os.Root`/`Lstat`, `io.LimitReader`, fail-open). Serialize snapshot acquisition through rename so stale snapshots cannot overwrite newer state. When empty, keep cache strictly in-memory.
   - Preserve in-memory cache across in-process `ResumeSession` and same-ID replacements; rollback cleanly on `OpenSession` failure.
   - `Close()` is idempotent, cancels server `BaseContext`, calls `httpServer.Close()` (never `Shutdown`), and closes idle transport connections.

## Protocol Repair Specification

### Per-model scoping, negative cache & non-thinking guards

- Responses: skip repair when `reasoning.effort == "none"`; otherwise active when effort is non-empty/non-`none`, or a reasoning item was observed for the same model in session cache or current `input[]`, or a synthetic drain turn is present.
- Anthropic: skip repair when `thinking.type == "disabled"` or when `thinking` is absent and neither same-model session cache nor `messages[]` contains any `thinking`/`redacted_thinking` block.

### Passive response caching

- **Responses API**: tee streaming SSE (`response.output_item.done`, `response.reasoning_text.delta`, `response.completed`) and non-streaming JSON. Deduplicate items within a response by `output_index` (fallback `item.id`), reconcile done/completed snapshots retaining fields only present in the full completed item, and order by output index so `output_item.done` + `response.completed` never duplicate or reorder reasoning. Backfill `content` from accumulated `reasoning_text.delta` when `done` omits it. Associate reasoning items and negative entries with all `function_call.call_id`s in the response only when the response is completed: omitted `status` and case-insensitive `"completed"` count as completed; explicit JSON `null`, non-string, empty, or other statuses (`incomplete`) must commit nothing.
- **Anthropic Messages API**: tee streaming SSE (`content_block_start`, `content_block_delta` for `thinking_delta`/`signature_delta`, `content_block_stop`, `message_stop`) and non-streaming JSON. Commit `thinking` only when `signature` is non-empty and `redacted_thinking` only with non-empty `data`; aborted streams never commit. Associate blocks with all `tool_use.id`s in the assistant message.

### Responses request repair

- Turn grouping: delimit assistant turns by `user`/`system`/`developer` messages (including EasyInputMessage items omitting `type`) and `*_call_output` items; keep built-in calls (`web_search_call`, `mcp_call`, `custom_tool_call`, `local_shell_call`) inside the same assistant turn. Split off any trailing uncached drain-only `function_call` sub-slice immediately following an idle assistant `message` item into its own synthetic turn group.
- At most one reasoning injection per assistant turn group; never insert a reasoning item whose non-empty `id` already exists anywhere in `input[]`.
- **Trigger A — exact cache hit**: restore exact cached reasoning item(s) (preserving `id`, `summary`, `content`, `encrypted_content`) at the head of the group even when prose is non-empty.
- **Trigger B — synthetic drain fold**: when a reasoning-less, uncached, non-negative group has empty prose, all calls are background-drain readers (`read_bash`, `read_powershell`, `read_shell`, `read_async_shell`, `shell_output`, `read_agent`), and the immediately following contiguous `function_call_output` items match call IDs 1:1 (string or content-block-array output), replace the calls + outputs with one `role: "user"` message containing `content: [{"type":"input_text","text":"<non-empty formatted output>"}]`.
- **Rule 3 — last-resort fallback (Responses only)**: for an uncached, non-negative, non-synthetic tool turn lacking reasoning, search nearest preceding then nearest subsequent `input[]` and then same-model session cache for a `reasoning` item with non-empty `content[]` of type `reasoning_text`. Clone it stripping `id`, `encrypted_content`, and `status`, preserving `type: "reasoning"`, `content`, and non-null `summary` (`[]` if absent). Never clone OpenAI ZDR items containing only `encrypted_content` + `summary`. Never fabricate Anthropic thinking signatures.

### Anthropic request repair

- **Trigger A — exact cache hit**: prepend exact cached `thinking`/`redacted_thinking` blocks at the head of an assistant message containing `tool_use` blocks that lacks leading thinking blocks.
- **Trigger B — synthetic drain fold**: delete the synthetic assistant message, convert only its matched `tool_result` blocks in the following `user` message to non-empty `{"type":"text","text":"<non-empty formatted output>"}` (`(empty)` when stdout is empty), preserve sibling non-synthetic blocks, and coalesce maximal runs of consecutive `user` messages (normalize string `content` to `[{"type":"text","text":s}]`; keep all `tool_result` blocks strictly before non-`tool_result` blocks in chronological order).
- Repair requests to `POST /v1/messages/count_tokens` normally; ignore the token-count response gracefully.

## Acceptance Criteria

- [ ] Only allowed paths are modified; zero HCL/proto/public config/other-plugin changes.
- [ ] Self-contained `internal/thinkingproxy/` package using Go stdlib plus direct `golang.org/x/net/http/httpproxy`; active by default in `server.New()` with `NoopShim`/`WithEndpointShim` override seam.
- [ ] Strict no-op (zero sockets/goroutines, untouched `childEnv`) for hosted Copilot, Azure, OpenAI `completions`/empty `wire_api`, `websockets`, and empty BaseURL with whitespace-trimmed fields.
- [ ] Per-session case-insensitive proxy resolution, loopback bypass, `NO_PROXY` protection, universal `Host` rewrite, and plaintext HTTP-over-UDS forwarding tests (including `https://` BaseURL).
- [ ] Loopback integration tests cover Responses Trigger A (single, parallel, web_search_call + function_call, SSE done/completed dedup, >64 KiB SSE line), Responses Trigger B (single/parallel drain readers, trailing drain after idle assistant message, array output), Rule 3 fallback & subagent/ZDR/negative-cache safety, Anthropic Trigger A (`thinking_delta` + `signature_delta`, `redacted_thinking`, `count_tokens`, aborted unsigned stream), Anthropic Trigger B (drain after tool_result, back-to-back drains, drain before next prompt, empty stdout, sibling text blocks, strict alternation/tool_result-first), KV byte-identity + `Accept-Encoding`/`Content-Length`, persistence/resume/rollback/close leak checks, and `-race`.
- [ ] `(cd plugins/sofa-harness-copilot && go test -race -count=1 ./...)` and `golangci-lint run` pass for changed packages; summary written to `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
