# Feature Specification: Copilot BYOK Thinking-Proxy Shim (Issue #99)

**Feature Branch**: `fix-issue99-copilot-thinking-proxy`
**Status**: Draft
**Input**: GitHub Issue #99 — `feat(copilot): add pluggable removable thinking-proxy shim for BYOK reasoning_text / thinking passback (copilot-cli#5145)`

## Problem Statement

Copilot CLI has a BYOK thinking-mode history replay defect (github/copilot-cli#5145):

- **Trigger A**: when a thinking-enabled model emits a tool-call turn with empty prose,
  Copilot CLI drops the preceding `reasoning` (Responses API) or `thinking` (Anthropic
  Messages API) block when replaying history, including across resumed sessions.
- **Trigger B**: a background shell/subagent completion injects a runtime-synthesized,
  model-less assistant turn (`read_bash` / `read_powershell` / `read_shell` /
  `read_async_shell` / `shell_output` / `read_agent`) with no reasoning metadata.

Providers that require thinking passback reject the next request with HTTP 400:

- Responses API: `The 'reasoning_text' in the thinking mode must be passed back to the API.`
- Anthropic Messages API: `The 'content[].thinking' in the thinking mode must be passed back to the API.`

## Goal

Add a self-contained, removable, localhost-only HTTP reverse-proxy shim inside
`plugins/sofa-harness-copilot/internal/thinkingproxy` that transparently repairs missing
reasoning/thinking history for custom BYOK endpoints without changing any HCL schema,
protobuf, public config, or other plugin packages.

## Functional Requirements

### FR-1: Isolated, pluggable, removable package

- All proxy behavior lives under `plugins/sofa-harness-copilot/internal/thinkingproxy/`.
- The package MUST use Go standard library only and MUST NOT import `internal/server`,
  `copilot-sdk`, `nib/...`, or `github.com/lonegunmanb/sofa/...`.
- Expose `ProviderEndpointShim` with:
  `Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (wrappedURL string, cleanup func(), err error)`.
- Provide `NoopShim`, `Noop()`, `NewShim()`, and `New()` (factory defaults to active shim).
- Provide `SessionOptions` + session-aware wrapping (context/optional extended interface or
  helper) so `server` can pass per-session `harness_env`, child environment, session ID, and
  session store directory without coupling protocol logic into `server`.

### FR-2: Scoped automatic activation (zero configuration)

Trim whitespace on provider `BaseURL`, `Type`, `WireAPI`, and `Transport`. Activate ONLY when:

- provider is present and trimmed `BaseURL` is non-empty with `http://` or `https://` scheme;
- trimmed `Transport` is not `websockets`;
- `(type == "openai" && wire_api == "responses") || type == "anthropic"` (case-insensitive).

Strictly no-op (zero sockets, zero goroutines, unchanged `childEnv`) for hosted Copilot,
Azure, empty/invalid base URL, `wire_api == "completions"` or empty OpenAI default, and
`transport == "websockets"`.

### FR-3: Per-session routing, proxy env, NO_PROXY, and UDS gateway compatibility

- Preserve standard `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` semantics from `os.Environ()`, overlaid
  case-insensitively by per-session `OpenSessionRequest.harness_env` (an uppercase `HTTP_PROXY`
  in session env overrides a stale lowercase `http_proxy` in process env and vice versa).
- Loopback upstreams (including the mock server) MUST bypass `HTTP_PROXY` unless explicitly
  required by `NO_PROXY` matching; preserve `HTTP_PROXY`/`HTTPS_PROXY` for remote endpoints.
- The package exposes loopback `NO_PROXY` protection for direct `WrapOptions.ChildEnv` callers
  (preserving `NO_PROXY=*` verbatim); the `server.go` seam leaves `childEnv` untouched to stay
  within the 15-line diff budget.
- Always rewrite `outReq.Host = upstreamURL.Host` for TCP/TLS and UDS requests.
- If merged session env sets `SOFA_LLM_PROXY_SOCKET`, dial Unix socket with `Proxy: nil`,
  force `outReq.URL.Scheme = "http"`, and set host to `SOFA_LLM_PROXY_UPSTREAM` when set
  (falling back to `upstreamURL.Host`), even when provider `BaseURL` is `https://`.

### FR-4: URL mapping and KV-cache-preserving JSON surgery

- Bind listener strictly to `127.0.0.1:0`.
- Wrapped `BaseURL` is
  `http://127.0.0.1:<port>/_shim/<128-bit-hex>` + `strings.TrimRight(upstreamURL.EscapedPath(), "/")`
  without upstream query/fragment.
- Validate capability token with constant-time comparison; reject mismatches with HTTP 403.
- Strip `/_shim/<token>`; verify remaining path retains `upstreamURL.Path` prefix (reject `..`
  traversal); assign `outReq.URL.Path`/`RawPath` directly (no `/v1/v1` double-join); merge
  upstream and inbound query strings.
- Non-POST requests (e.g. `GET .../models`) pass through without JSON inspection.
- Parse top-level request JSON with `map[string]json.RawMessage`; preserve `tools`, `system`,
  `instructions`, and untouched `input[i]`/`messages[i]` byte-for-byte. If no repair occurs,
  body over a 64 MiB inspection cap, or non-JSON, forward original bytes untouched.
- On rewrite, update `Content-Length`, strip stale `Content-Length` and static/`Connection`-listed
  hop-by-hop headers, strip inbound `Accept-Encoding` (set `identity`), and pass through all
  auth/custom headers untouched.
- `POST .../messages/count_tokens` repairs request `messages[]` and ignores the token-count JSON
  response gracefully.

### FR-5: Zero-buffering streaming, timeouts, redirects, and secret hygiene

- Never set a global `http.Client.Timeout` or short server write timeout; bound only dial and
  TLS handshake.
- Delete inbound `Accept-Encoding`/set `identity`, set `Transport.DisableCompression = true`, and
  bypass tee parsing when upstream still responds with non-identity `Content-Encoding`.
- Stream response chunks synchronously to the client and call `http.Flusher` for SSE without
  full-body buffering.
- Parse SSE lines with a chunk-fed buffer (never `bufio.Scanner`'s 64 KiB token ceiling); allow
  at least 8 MiB per event and skip only oversized events without failing the client stream.
- Disable redirect following with `CheckRedirect` returning `http.ErrUseLastResponse`; return
  HTTP 502 on upstream dial/handshake failures so existing error classification treats them as
  transient. Never log credentials or request/response bodies.

### FR-6: Passive response caching and per-model scoping

- Record negative-cache entries for tool-call IDs emitted by completed responses that genuinely
  contained no reasoning/thinking; never repair, fold, or clone onto a negatively cached ID.
- Scope model-level "observed thinking in session cache" by request `model` so a reasoning main
  model does not poison non-reasoning subagent/compaction models.
- Responses API:
  - Skip repair when `reasoning.effort == "none"`.
  - Repair when thinking is active (`reasoning.effort` non-`none`, reasoning observed for the
    same model in cache or current `input[]`, or a synthetic drain turn exists).
  - Tee streaming SSE (`response.output_item.done`, `response.reasoning_text.delta`,
    `response.completed`) and non-streaming JSON; deduplicate response items by `output_index`
    (fallback `item.id`) so `output_item.done` + `response.completed` never double-cache;
    backfill `content` from `reasoning_text.delta` if omitted; associate each response's
    reasoning items with all `function_call.call_id`s in that response.
- Anthropic Messages API:
  - Skip repair when `thinking.type == "disabled"`, or when `thinking` is absent and neither
    same-model cache nor current `messages[]` has a `thinking`/`redacted_thinking` block.
  - Tee streaming SSE (`content_block_start`, `content_block_delta` with `thinking_delta` /
    `signature_delta`, `content_block_stop`) and non-streaming JSON; commit `thinking` only when
    `signature` is non-empty and `redacted_thinking` only when `data` is non-empty so aborted
    streams never cache unsigned blocks; associate with all `tool_use.id`s in the assistant turn.

### FR-7: Responses API history grouping and tiered repair

- Group assistant turns in `input[]` using `user`/`system`/`developer` messages (including
  EasyInputMessage items omitting `type: "message"`) and `*_call_output` items as delimiters.
- Keep built-in calls (`web_search_call`, `mcp_call`, `custom_tool_call`, `local_shell_call`)
  inside the same assistant turn. Split trailing uncached drain-only `function_call` sub-slices
  immediately after an idle assistant `message` into their own synthetic turn group.
- Prepend cached reasoning at most once per assistant turn group; never insert a `reasoning` item
  whose non-empty `id` already appears anywhere in `input[]`.
- **Trigger A (exact cache hit)**: restore exact cached `reasoning` item(s) (preserving `id`,
  `summary`, `content`, `encrypted_content`) at the head of the assistant turn, even when prose
  is non-empty.
- **Trigger B (synthetic drain fold)**: for a reasoning-less, uncached, non-negative turn group
  with empty prose whose calls are all background-drain readers and whose following contiguous
  tool outputs match the call IDs 1:1 (all-or-nothing; handle string and block-array outputs),
  replace the synthetic `function_call`(s) + matching `function_call_output`(s) with a
  `role: "user"` message containing
  `content: [{"type": "input_text", "text": "<non-empty formatted output>"}]`.
- **Rule 3 fallback (non-synthetic uncached turns)**: search nearest preceding then nearest
  subsequent `input[]` reasoning item, then same-model session cache, for a `reasoning` item
  with non-empty `content[]` containing `type == "reasoning_text"` (DeepSeek). Never clone real
  OpenAI ZDR items carrying only `encrypted_content` + `summary`. Clone stripping `id`,
  `encrypted_content`, and `status`, preserving `type: "reasoning"`, `content`, and non-null
  `summary` (`[]` if absent).

### FR-8: Anthropic Messages history repair and user-message coalescing

- **Trigger A**: prepend exact cached `thinking`/`redacted_thinking` block(s) (preserving
  `thinking`, `signature`, `data`) to any assistant message containing `tool_use` blocks when the
  leading thinking block is missing.
- **Trigger B**: for a reasoning-less, uncached, non-negative assistant message with empty prose
  whose `tool_use` blocks are all background-drain readers and whose following contiguous
  `user` `tool_result` blocks match the IDs 1:1 (all-or-nothing; handle string/content-array
  outputs), delete the synthetic assistant message, convert only matched synthetic
  `tool_result` blocks into non-empty `{"type": "text", "text": "..."}` (placeholder `(empty)`
  when stdout is empty), and preserve sibling non-synthetic blocks.
- Run a final pass coalescing maximal consecutive `role: "user"` messages, normalizing string
  `content` to `[{"type": "text", "text": "..."}]`, keeping all `tool_result` blocks strictly
  before all non-`tool_result` blocks in chronological order, and preserving `user <-> assistant`
  alternation. Never fabricate an Anthropic thinking signature.

### FR-9: Bounded cache, persistence, rollback, and shutdown

- Bound per-session cache to `<= 512` turn entries and `<= 32 MiB` total bytes, guarded by
  `sync.RWMutex` for concurrent subagent requests.
- When `SessionStoreDirectory` is non-empty, persist/reload the bounded cache at
  `<SessionStoreDirectory>/thinkingproxy/<hex(sha256(sessionID))>.json` (`0700` dir, `0600` file,
  atomic temp-file + rename, symlink-safe via `os.OpenRoot`/`os.Lstat`, `io.LimitReader`, fail-open
  on I/O errors). When empty, keep cache strictly in memory.
- Preserve cache across in-process `ResumeSession` and same-ID
  `OpenSession(ResumeSessionId)` replacements.
- Guard `OpenSession` with rollback (`Close`) for all failure paths before session store.
- `Close()` cancels proxy `BaseContext`, calls `httpServer.Close()` (not unbounded `Shutdown`),
  closes the listener, and calls `transport.CloseIdleConnections()`; closes cleanly without
  deadlock or leaks under `go test -race`.

### FR-10: Single wiring seam in `internal/server`

- `server.New()` initializes the package-private `endpointShim` field to `thinkingproxy.NewShim()`;
  tests in package `server` override the field directly with custom shims.
- `(*Server).buildProviderConfig` is the single place where BYOK `ProviderConfig.BaseURL` is
  built and wrapped through `thinkingproxy.WrapProviderURLTo(context.WithoutCancel(ctx), ...)`.
- `OpenSession` uses `thinkingproxy.BeginSession` to attach session metadata and close the proxy
  on every failure path; successful create/resume takes ownership via `thinkingproxy.TakeEndpoint`;
  `cleanupManagedSession` invokes `managed.endpoint.Close()` on session close/replacement. The
  resulting `server.go` diff is 13 additions + 2 deletions = 15 changed lines.
- Do not modify `errors.go`, `telemetry.go`, `nib/**`, `proto/**`, `internal/**`, or other plugins.

## User Scenarios & Testing

### US-1: Responses API Trigger A repair

An empty-prose tool turn from a thinking-enabled DeepSeek-compatible Responses endpoint is
repaired by injecting the exact cached `reasoning` item before forwarding; streaming SSE (including
responses over 64 KiB per line) is passed through chunk-by-chunk without buffering.

### US-2: Responses API Trigger B synthetic drain fold

A synthetic `read_bash`/`read_powershell`/`read_agent` turn with matching tool outputs is folded
into a user input message with non-empty output text; parallel drains, trailing drains, and array
outputs are handled without fabricating reasoning.

### US-3: Anthropic Messages Trigger A/B repair

An empty-prose `tool_use` assistant message gets its exact cached `thinking` + `signature`
restored; synthetic drain turns are folded into coalesced user messages with `tool_result` blocks
first and no fabricated signatures.

### US-4: Scoped activation and security

Hosted Copilot, Azure, empty base URL, `wire_api == "completions"`, and `transport == "websockets"`
create zero sockets or goroutines. Auth/custom headers and untouched JSON bytes pass through
verbatim; `Accept-Encoding` is stripped; redirects are not followed; no credentials/bodies are
logged; proxy env and `NO_PROXY`/UDS routing behave per session.

### US-5: Lifecycle and persistence

Proxy closes cleanly on `CloseSession` and every `OpenSession` failure; disk cache survives
cross-process resume when `SessionStoreDirectory` is set and remains in-memory otherwise.

## Out of Scope

- Any HCL schema, `harness "copilot"` options, protobuf, REST/CLI/WebUI change.
- Changes to other harness plugins (`codex`, `claude`, `agy`) or shared `nib/**`.
- Fixing upstream Copilot CLI behavior or changing provider/model semantics.

## Success Criteria

- All `thinkingproxy` unit and loopback integration tests pass with `go test -race -count=1`.
- `server` tests verify default active shim wiring, shim override via the package-private field,
  cleanup on close/failure, and strict no-op cases.
- No forbidden imports in `thinkingproxy`; `go vet`, `gofmt`, and `go run ./scripts/check-go-quality.go`
  (or changed-package + lint gates) pass.
