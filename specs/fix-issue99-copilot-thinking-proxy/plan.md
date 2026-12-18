# Implementation Plan: Issue #99 Copilot BYOK Thinking-Proxy Shim

## Technical Context

- **Language**: Go 1.27.3 (Go stdlib plus `golang.org/x/net/http/httpproxy` inside `internal/thinkingproxy`)
- **Module**: `plugins/sofa-harness-copilot` (isolated `go.mod`; no root/plugin schema changes)
- **Changed paths**:
  - `plugins/sofa-harness-copilot/internal/thinkingproxy/**` (new package + tests)
  - `plugins/sofa-harness-copilot/internal/server/server.go` (single BYOK endpoint/cleanup seam)
  - `plugins/sofa-harness-copilot/internal/server/server_test.go` (seam tests)
  - `plugins/sofa-harness-copilot/internal/server/qc_regression_test.go` (production gRPC/trimmed-provider regressions)
  - `plugins/sofa-harness-copilot/go.mod` (promote existing `golang.org/x/net v0.61.0` to direct)
  - `specs/fix-issue99-copilot-thinking-proxy/**`
- **Quality gates**: root `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`), `gofmt`, changed-package `go test -race -count=1`, `golangci-lint run` in the plugin module.

## Constitution Check

- **Spec-first**: `spec.md`, `plan.md`, and `tasks.md` are authored before production edits.
- **TDD**: failing tests are authored first for protocol repair, streaming, activation, proxy/UDS routing, persistence, and server wiring; production code follows.
- **Pure core / boundaries**: protocol transforms operate on `json.RawMessage` and byte buffers with no server/SDK imports; only the tiny seam in `server.go` adapts `sdk.ProviderConfig` and `harnessv1.OpenSessionRequest`.
- **Runtime enforcement**: deterministic byte-level repair, not prompt instructions.
- **Surgical sizing**: one removable package plus one server seam; no HCL/proto/other-plugin edits.

## Old-Path Parity Table

Investigation commands used: `rg -n "ProviderConfig|BaseURL|CreateSession|CloseSession|ResumeSession|managedSession" plugins/sofa-harness-copilot/internal/server/server.go`, `rg -n "buildProviderConfig|prepareCopilotClient|newManagedCopilotSession|cleanupManagedSession|storeSession"`, and `gopls symbols plugins/sofa-harness-copilot/internal/server/server.go`.

| Existing seam | Old behavior / callers | New behavior / parity requirement |
| --- | --- | --- |
| `Server` struct + `New(opts...)` (`server.go`) | No provider endpoint hook; `New()` has no shim state. | Add `endpointShim` field defaulting to `thinkingproxy.NewShim()`. Existing zero-arg `server.New()` keeps working and activates the shim automatically. |
| `With*` options (`server.go`) | Existing options override client factory, CLI discovery, version, stop timeout. | Add `WithEndpointShim(shim thinkingproxy.ProviderEndpointShim)` only; nil argument ignored; adapts via `thinkingproxy.AsSessionShim`; all existing options unchanged. |
| `OpenSession` (`server.go`) -> `buildProviderConfig` | `buildProviderConfig` returns `sdk.ProviderConfig` with raw `p.GetBaseUrl()`; called only by `OpenSession`. | Normalizes provider type/wire API/transport with `TrimSpace`/`ToLower` before validation and SDK mapping, while preserving raw `BaseURL` for inactive parity. Resolves `sessionID` once (resume ID, session ID, then UUID) before wrapping; passes it to `prepareCopilotClient` and `newManagedCopilotSession`; assigns `providerCfg.BaseURL = endpoint.BaseURL`; rolls back `endpoint.Close()` if `newManagedCopilotSession` fails; stores `managed.endpoint = endpoint`. Non-BYOK/empty/Azure/completions/websockets paths retain exact original `BaseURL` and `childEnv`. |
| `prepareCopilotClient` (`server.go`) | Builds `childEnv` from `os.Environ()` + `req.GetHarnessEnv()`, calls `clientFactory`, then `client.Start`. | Calls `s.endpointShim.WrapSession` with `WrapOptions{ProviderType, WireAPI, BaseURL, Transport, HarnessEnv, ChildEnv, SessionID, SessionStoreDirectory}` after `childEnv` is built and before `clientFactory`; replaces `childEnv` with `endpoint.ChildEnv`; closes endpoint on `clientFactory`/`client.Start` failure and returns `*thinkingproxy.WrappedEndpoint` alongside existing values. |
| `newManagedCopilotSession` / `managedSession` (`server.go`) | Constructs session metadata and resolves session ID; no shim cleanup handle. | Accepts the pre-resolved `sessionID`; `managedSession.endpoint` stores `*thinkingproxy.WrappedEndpoint` after construction. Existing session fields and host tools remain unchanged. |
| `cleanupManagedSession` (`server.go`) | Cancels active turn, detaches listener, disconnects SDK, stops client; called from `CloseSession` and `storeSession` replacement. | Invokes idempotent `managed.endpoint.Close()` after existing teardown (safe when nil). Existing disconnect/stop/timeout semantics unchanged. |
| `startCopilotSession` (`server.go`) | On ResumeSession/CreateSession error calls `client.Stop()` and returns classified error; on success calls `storeSession`. | On failure invokes `cleanupManagedSession(managed, s.sdkStopTimeout())`, which stops the client and closes the endpoint so no loopback socket/goroutine leaks. On success no premature close; session owns endpoint. |
| `ResumeSession` (`server.go`) | Reconnects `managed.client` using `managed.resumeCfg`; replaces SDK session. | No new shim is created; `managed.resumeCfg.Provider.BaseURL` remains the wrapped loopback URL and the shim/cache stay alive across in-process resume. |
| `WrappedEndpoint` lifetime (`thinkingproxy/shim.go`) | Loopback setup/listener lifecycle. | Setup observes the OpenSession context for cancellation, but an installed endpoint uses a background-managed lifetime that survives the unary RPC and is closed only through `Close()`/rollback/cleanup. |
| `resolveProxyEnv` (`thinkingproxy/proxyenv.go`) | Proxy matching from merged env. | Case-insensitive per-session env overlay plus UDS override; ordinary selection delegates to `httpproxy.Config.ProxyFunc()` and requires `x/net` as a direct module dependency. |
| `sessionCache.save` (`thinkingproxy/cache.go`) | Snapshot/marshal/write persistence. | Serialize snapshot acquisition, marshal, and atomic rename under `persistMu`; account for protocol/model/string bytes in 32 MiB bounds; enforce private `0700`/`0600` disk files or fail open. |
| `storeSession` (`server.go`) | Replaces same-ID session and cleans previous with `cleanupManagedSession`. | Preserve cache across same-ID replacement via the shim's ref-counted in-memory session cache and/or disk persistence; previous cleanup releases only previous ref. |
| `buildChildEnv` (`server.go`) | Merges `os.Environ()` + sorted `harness_env`, preserving order and stripping handshake vars; called only from `prepareCopilotClient`. | Unchanged for no-op paths. When shim activates, shim returns adjusted copy adding `NO_PROXY`/`no_proxy` loopback entries (preserving `*`), then `clientFactory` and `managed.childEnv` see the adjusted env. |
| Existing provider tests (`server_test.go`) | `openai` + `responses` + `websockets` asserts raw `BaseURL`; nil provider asserts native Copilot; unsupported provider rejected. | Websockets/nil/unsupported remain strict no-ops, preserving assertions. New tests cover active wrapping, env adjustment, cleanup on failure/close, resume, and same-ID replacement. |

## Architecture

### Files in `internal/thinkingproxy`

1. `shim.go`: `ProviderEndpointShim` (`Wrap(ctx, providerType, wireAPI, baseURL)`), `SessionEndpointShim` (`WrapSession(ctx, WrapOptions)`), `NoopShim`, `Shim`, `NewShim()`, `New()`, `Noop()`, activation checks, ref-counted cache lookup, `127.0.0.1:0` listener/server/transport creation, `WrappedEndpoint`/idempotent `Close()`, `childEnv` `NO_PROXY` handling, UDS/proxy env resolution.
2. `proxy.go`: path token validation, request path/query mapping, header hop-by-hop filtering, 64 MiB body inspection cap with untouched streaming fallback, upstream `http.Client` (no timeout, no redirects, `DisableCompression`), 502 error mapping, SSE/JSON response streaming with `http.Flusher`, compressed-response bypass.
3. `proxyenv.go`: case-insensitive `os.Environ()` + `harness_env` overlay and UDS override, delegating ordinary proxy matching to `golang.org/x/net/http/httpproxy.Config.ProxyFunc()` for exact parity.
4. `sse.go`: chunk-fed SSE line/event parser with CRLF handling and 8 MiB per-event cap (no `bufio.Scanner`); shared by Responses and Anthropic passive response capture.
5. `cache.go`: bounded per-session cache (`<= 512` turns, `<= 32 MiB`, `sync.RWMutex`, all retained protocol/model/block/id bytes counted), protocol+model-scoped observation/fallback state and negative entries, private disk load/save (`os.Root` + `Lstat`, `0700`/`0600`, atomic rename, `io.LimitReader`, fail-open) with snapshot-to-rename serialization.
6. `responses.go`: Responses API request inspection/turn grouping/trigger repair (Trigger A, Trigger B 1:1 fold, Rule 3 clone) and SSE/JSON passive response learning with output-index/id dedup, completed-field merge, ordered commit, completion-gated negative capture, and delta backfill.
7. `anthropic.go`: Anthropic Messages request repair (Trigger A prepend, Trigger B 1:1 fold preserving unmatched siblings + user coalescing, `count_tokens`) and SSE/JSON passive block learning with signature/data validation and protocol/model scoping.
8. `jsonutil.go`: raw JSON helpers, output text extraction, non-empty formatting, compact helpers.

### Server seam (`internal/server/server.go`)

- `thinkingproxy.WrapOptions` carries provider type/wire API/base URL/transport, `HarnessEnv`, `ChildEnv`, `SessionID`, `SessionStoreDirectory`.
- Server calls the shim after `buildChildEnv` and before `clientFactory`, assigns the returned `BaseURL` to `providerCfg`, passes returned `ChildEnv` to `clientFactory`, and stores the endpoint as `managed.endpoint`.
- `WrappedEndpoint.Close()` is idempotent and invoked on every pre-`storeSession` failure and via `cleanupManagedSession` (covers `CloseSession` and same-ID replacement); installed endpoints survive the unary `OpenSession` RPC context.
- `SessionID` is generated once in `OpenSession` if absent so disk cache paths match the eventual session ID.

## Protocol Details

### Responses API

- Cache reasoning items by `call_id` and model-scoped observation; store raw `json.RawMessage` items so Trigger A restores exact `id`/`summary`/`content`/`encrypted_content`.
- SSE capture deduplicates output items by `output_index` then `item.id`, accumulates `response.reasoning_text.delta` for backfill, and commits on `response.completed` (or full JSON body).
- Request groups: boundaries are user/system/developer messages and `*_call_output`; built-in calls stay inside assistant groups; split trailing uncached drain-reader `function_call`s after an empty assistant message into their own synthetic group.
- Trigger A restores exact blocks once per group, skipping blocks whose non-empty `id` already exists in `input[]`.
- Trigger B folds matching synthetic drain `function_call` + contiguous `function_call_output` pairs (1:1, string or block-array outputs) into a single `role: "user"` `input_text` message.
- Rule 3 searches nearest preceding, nearest subsequent, then same-model cache for plain-text `reasoning_text`; clones with `id`/`encrypted_content`/`status` removed and `summary: []` ensured. Never clones ZDR-only items or negatively cached call IDs.

### Anthropic Messages API

- Cache `thinking` blocks only with non-empty `signature`, and `redacted_thinking` only with non-empty `data`; associate with all `tool_use.id`s at message completion (`message_stop` or non-streaming JSON).
- Trigger A prepends exact cached thinking/redacted blocks to an assistant `tool_use` message lacking leading thinking blocks.
- Trigger B folds synthetic drain assistant turns: delete the synthetic assistant message, convert matched `tool_result` blocks to non-empty `text`, preserve sibling blocks, then coalesce consecutive `user` messages with string normalization and stable `tool_result`-first ordering.
- `POST /v1/messages/count_tokens` uses the same request repair; token-count JSON response is ignored.

### Cache & Shutdown

- Cache entries: turn records (protocol, model, call IDs, raw blocks, negative flag) plus model observation/fallback items. Mutation recomputes size including retained strings and evicts oldest turns/items to hold `<= 512` turns and `<= 32 MiB`.
- Persistence writes atomically on cache mutation/close when `SessionStoreDirectory` is non-empty; snapshot acquisition through rename is serialized, symlink escape is prevented with `os.OpenRoot` + `Lstat`, directory/file modes are enforced as `0700`/`0600`, and all I/O errors fail open.
- Request/response fidelity: only eligible POSTs are inspected/repaired; escaped base and request paths are preserved; SSE events dispatch only on blank-line completion and cache commits precede terminal flushes.
- In-memory ref-counted session caches let same-ID replacements share state; `Close()` calls `context.CancelFunc`, `httpServer.Close()`, and `transport.CloseIdleConnections()` exactly once.

## Complexity Tracking

No constitution violations. All production functions will be decomposed to satisfy `funlen <= 80` and `gocognit <= 30` without `nolint` suppressions.

## Old-Path Parity Table — QC Round 2 Rework Seams

Investigation commands used: `rg -n "lookupTurnForModel|setModelObserved|rememberTurn|normalizeCallIDs|setResponseModel|responseStatusCompleted|copyFlushFeed|protocolForPath|prepareRequest|isCountTokensPath" plugins/sofa-harness-copilot/internal/thinkingproxy`.

| Modified seam | Old behavior / callers | New parity requirement |
| --- | --- | --- |
| `sessionCache.rememberTurn` / `setModelObservedLocked` / `rememberModelReasoning` / `normalizeCallIDs` (`cache.go`) | Retained trimmed model/protocol/call-ID strings as substrings of caller input, allowing oversized padded input backing storage to stay pinned; `turnBytes`/`modelBytes` already count retained lengths. | Clone every retained protocol/model/call-ID string after trimming so cache byte accounting and GC retention match; preserve existing 512-turn / 32 MiB eviction and identity replacement behavior. |
| `sessionCache.lookupTurnForModel` (`cache.go`) | Treated an empty request `model` as a wildcard and matched any model's turn. | Require exact normalized `(protocol, model)` equality even when `model` is empty; keep `lookupTurn` test helper behavior unchanged since production repair uses only `lookupTurnForModel`. |
| `responsesCapture` / `anthropicCapture` model handling (`responses_capture.go`, `anthropic.go`) | Response model could replace the request model (alias or empty request) and alter cache key identity. | Keep only the trimmed request model as cache/observation key for both protocols; ignore response-reported model aliases. |
| `responseStatusCompleted` + `commitWithStatus` (`responses_capture.go`) | Missing status and explicit JSON `null` both decoded as empty string and were treated as completed; positive reasoning could also commit on an incomplete response. | Treat omitted status and case-insensitive `"completed"` as completed; explicit `null`, non-string, empty, or non-completed statuses must not commit positive or negative cache state. |
| `copyFlushFeed` (`proxy.go`) | Wrote bytes to `ResponseWriter` (and could auto-flush) before invoking `onChunk`, exposing terminal SSE events before cache persistence finished. | Feed the capture/parser before `Write` so terminal cache commit completes before any terminal bytes can reach clients; preserve prompt nonterminal SSE streaming and `Flush` behavior. |
| `protocolForPath` / `prepareRequest` / `isCountTokensPath` (`proxy.go`) | Classified and suppressed capture using fully decoded `u.Path`, so `/tenant%2fblue/v1/models%2Fresponses` was misclassified as `/responses` and rewritten. | Classify the forwarded escaped `rawPath` by splitting on literal `/` and decoding each route segment separately; only real final `responses` / `messages` and `messages/count_tokens` segments activate repair/capture. |

## Old-Path Parity Table — QC-014 Oversized Request Identity

Investigation commands used: `rg -n "prepareRequest|readInspectableBody|extractRequestModel|plan\\.capture|plan\\.model|newResponseCapture" plugins/sofa-harness-copilot/internal/thinkingproxy` and `gopls references -d` on `prepareRequest`, `writeResponse`, `requestPlan`, and `extractRequestModel` in the plugin module.

| Modified seam | Old behavior / callers | New parity requirement |
| --- | --- | --- |
| `requestPlan` (`proxy.go`) | An empty `model` doubled as both an explicitly omitted model and an unknown request identity; oversized requests set `capture=true` with `model=""`. | Add `modelKnown` so a verified omitted model remains cache-scoped to `""`, while an uninspectable request disables capture instead of writing empty-model state. |
| `prepareRequest` / `readInspectableBody` / `extractRequestModelIdentity` (`proxy.go`) | Buffered requests always extracted the model; the >64 MiB branch forwarded bytes but never established request identity. | Keep `maxInspectBodyBytes` and byte-for-byte forwarding unchanged. For oversized bodies, only when the known `Content-Length` equals the bytes read and the inspected buffer is one complete JSON object followed only by whitespace, record the trimmed request model and keep capture enabled; otherwise disable capture. |
| `writeResponse` (`proxy.go`) | `writeResponse` created a capture sink whenever `plan.capture` was true, even for an unknown request model. | Create a capture sink only when `plan.capture && plan.modelKnown`, preserving all response streaming, compression, and repair behavior for verified identities. |
