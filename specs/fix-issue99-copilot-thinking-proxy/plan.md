# Implementation Plan: Copilot BYOK Thinking-Proxy Shim (Issue #99)

**Feature Directory**: `specs/fix-issue99-copilot-thinking-proxy/`

## Technical Context

- **Language**: Go (`plugins/sofa-harness-copilot`, module `github.com/lonegunmanb/sofa-harness-copilot`, Go 1.27.3)
- **Allowed production paths**:
  - `plugins/sofa-harness-copilot/internal/thinkingproxy/**` (new, stdlib-only)
  - `plugins/sofa-harness-copilot/internal/server/server.go` (single BYOK seam, <= 15 lines target)
  - `plugins/sofa-harness-copilot/internal/server/server_test.go`
  - `specs/fix-issue99-copilot-thinking-proxy/**`
- **Forbidden**: `internal/server/errors.go`, `internal/**`, `nib/**`, `proto/**`, `web/**`, other plugins, `go.mod`/`go.sum`.
- **Quality gates**: root `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`), Go stdlib only.

## Old-Path Parity Table

Every modified production seam in `internal/server/server.go` and its existing callers/contracts:

| Seam | Current behavior | Callers / references | Parity requirement after edit |
| --- | --- | --- | --- |
| `Server` / `New(opts...)` | Constructs server with defaults; `cmd/sofa-harness-copilot/main.go` calls `server.New()` with zero args. | `New()` in `server_test.go` via `startTestGRPCServer`, `main.go`. | Add `endpointShim` field defaulting to `thinkingproxy.NewShim()`; add `WithEndpointShim`; zero-arg `New()` activates shim. Existing option order/semantics unchanged. |
| `buildProviderConfig(p, profile, model)` | Validates provider type (`openai`/`azure`/`anthropic`), maps `BaseURL`, `WireAPI`, `Transport`, headers, model IDs, API key/bearer token. | Only caller in `OpenSession` (line 649); exercised by provider config tests in `server_test.go`. | Same validation/mapping; wrapped `BaseURL` only for active BYOK endpoints; cleanup returned; `provider == nil` still returns nil config and no-op cleanup; errors remain `UNSUPPORTED_CAPABILITY` 400. |
| `OpenSession` | Validates request, builds provider config, MCP servers, client, managed session; `prepareCopilotClient` invokes `s.clientFactory(cliPath, childEnv)`; `startCopilotSession` creates/resumes and stores. | gRPC `AgentHarness.OpenSession`; tests call `srv.OpenSession` directly. | Provider/env wiring happens before `clientFactory`; `cleanup` stored in `managedSession`; all failure paths before `storeSession` call cleanup; success preserves response shapes. |
| `prepareCopilotClient` | Resolves CLI path, sets `COPILOT_HOME`, builds child env, creates/starts SDK client. | Called only from `OpenSession`. | On shim activation, `NO_PROXY`/`no_proxy` in `childEnv` includes loopback unless `*`; other env entries preserved; no change when inactive. |
| `managedSession` | Holds SDK client/session, env, turn state, hooks, telemetry, listeners. | `newManagedCopilotSession`, `startCopilotSession`, `ResumeSession`, `CloseSession`, `cleanupManagedSession`, `storeSession`. | Add optional provider cleanup holder; no change to existing fields/concurrency. |
| `cleanupManagedSession` | Cancels active turn, detaches listener, disconnects SDK session, stops client with bounded timeouts. | `CloseSession`, `storeSession` replacement. | Also invokes provider cleanup idempotently (persists cache if configured, closes listener/server/transport) without blocking. |
| `ResumeSession` | Reuses existing managed session/client; swaps SDK session or rebuilds client on transient failure. | gRPC `ResumeSession`; tests. | Proxy listener/cache remain alive on in-process resume; no re-wrap. |
| `storeSession` / `deleteSession` | Stores session by ID; replaces and cleans previous same-ID session. | `startCopilotSession`, `CloseSession`. | Same-ID replacement persists/loads cache through session store directory or shared in-memory cache; no leak of old listener. |

## Package Architecture

```text
plugins/sofa-harness-copilot/internal/thinkingproxy/
├── shim.go            # ProviderEndpointShim, NoopShim, Shim, session options, activation
├── proxy.go           # loopback HTTP server, URL mapping, auth token, request forwarding
├── env.go             # case-insensitive harness_env overlay, proxy function, NO_PROXY, UDS
├── stream.go          # zero-buffering SSE/JSON tee, chunk-fed line parser, response headers
├── responses.go       # Responses API caching, grouping, Trigger A/B/Rule 3 repair
├── anthropic.go       # Anthropic Messages caching, Trigger A/B repair, user coalescing
├── cache.go           # bounded per-session cache, negative cache, disk persistence
├── rawjson.go         # RawMessage-preserving JSON helpers (small, no re-marshal of untouched)
└── *_test.go          # unit + loopback integration tests (strict DeepSeek/Anthropic mocks)
```

All files remain under `funlen <= 80` and `gocognit <= 30`; parsing, grouping, and repair are split into small pure helpers.

## Server Wiring Design (minimal seam)

1. Add `endpointShim thinkingproxy.ProviderEndpointShim` to `Server` and `WithEndpointShim`.
   `New()` sets `endpointShim: thinkingproxy.NewShim()`.
2. In `OpenSession`, pass session metadata (harness env, session ID, session store directory,
   base env) to a `thinkingproxy` session-aware wrap helper, then build provider config with the
   returned wrapped `BaseURL` and keep the cleanup function.
3. Before `s.clientFactory` in `prepareCopilotClient`, apply loopback `NO_PROXY` protection to
   `childEnv` when the shim activated.
4. Store `cleanup` on `managedSession`; call it from `cleanupManagedSession` (and on every
   `OpenSession` error path before `storeSession`). `thinkingproxy` cleanup is idempotent.

To stay close to the 15-line `server.go` budget, session metadata/building helpers live in
`thinkingproxy` and `server.go` only retains the thin call sites. No protocol parsing enters
`server`, `telemetry.go`, or `errors.go`.

## Protocol Repair Design

### Activation and environment

- Activation trims fields and matches `openai` + `wire_api == responses` or `anthropic`, excluding
  `azure`, `websockets`, empty/invalid URLs, and `completions`.
- Effective env = `os.Environ()` overlaid case-insensitively by session `harness_env`. Build a
  proxy function equivalent to `httpproxy.Config.ProxyFunc()` using stdlib: match `NO_PROXY` /
  `no_proxy` (comma-separated host, domain suffix, `*`, CIDR, optional port, `.domain`) with
  loopback/localhost bypass when not explicitly proxied; otherwise use `HTTP_PROXY`/`HTTPS_PROXY`
  (all_proxy if present). UDS mode (`SOFA_LLM_PROXY_SOCKET`) disables proxy and forces plaintext HTTP.
- `childEnv` NO_PROXY protection appends `127.0.0.1,localhost,::1` to `NO_PROXY` and `no_proxy`
  (case-insensitive) without corrupting `*`; preserves existing HTTP(S)_PROXY.

### Loopback proxy

- `net.Listen("tcp", "127.0.0.1:0")`, random 16-byte token hex in path `/_shim/<token>`.
- Handler validates method/path/token constant-time, maps path preserving upstream base path and
  query, reads request body up to 64 MiB, rewrites JSON only if repair occurs, updates
  `Content-Length`, strips hop-by-hop and `Accept-Encoding` (sets `identity`).
- Outbound `http.Transport`: `Proxy` from effective env (or nil for UDS), bounded dial/TLS
  timeouts, `DisableCompression: true`, `ForceAttemptHTTP2: false`; `http.Client` has no timeout
  and `CheckRedirect` returns `http.ErrUseLastResponse`.
- Response streaming: copy status/headers (skipping hop-by-hop, preserving auth/custom), flush each
  chunk; tee through a parser unless response `Content-Encoding` is non-identity.

### Raw JSON preservation

- Top-level request parsed as `map[string]json.RawMessage`; array items retained as raw bytes when
  untouched. Non-JSON/oversized/unmodified bodies forwarded byte-for-byte.
- Rewritten JSON re-marshals only the top-level map; untouched raw values (`tools`, `system`,
  `instructions`, unmodified items) remain identical bytes because `json.RawMessage` marshals
  verbatim. Keep original key ordering where possible by using a small ordered object wrapper when
  repaired; untouched values stay raw.

### Responses API repair

- Cache keyed by call ID and model; turn entries hold reasoning items with `id`, `summary`,
  `content`, `encrypted_content` and output/tool metadata; negative entries mark completed
  no-reasoning responses.
- Streaming parser accumulates `reasoning_text.delta` and `output_item.done`, then reconciles
  `response.completed` by `output_index`/`item.id` (no duplicates, content backfill).
- Request grouping scans `input[]` for assistant turns, keeping built-in calls in-turn and
  splitting trailing drain-only `function_call`s after an idle assistant message. Applies Tier 1
  exact cache hit, Tier 2 Trigger B fold, Tier 3 plain-text `reasoning_text` clone fallback,
  respecting negative cache/model scope/`reasoning.effort == "none"` and existing `id` set.

### Anthropic Messages repair

- Streaming parser tracks `content_block_start` by index, accumulates `thinking_delta` and
  `signature_delta`, commits only signed thinking blocks and non-empty `redacted_thinking` on
  `content_block_stop`, and records all `tool_use.id`s.
- Non-streaming JSON commits signed thinking/redacted blocks and tool_use IDs.
- Request repair handles `/messages` and `/messages/count_tokens`: skip when disabled/never
  observed; prepend exact cached thinking blocks for Trigger A; fold synthetic drain turns
  (delete assistant, convert matched `tool_result` to non-empty text, preserve siblings), then
  coalesce adjacent user messages with `tool_result` blocks first.

### Cache persistence and lifecycle

- `cache` bounded to 512 entries / 32 MiB with `sync.RWMutex`; optional disk file under
  `<SessionStoreDirectory>/thinkingproxy/<sha256(sessionID)>.json`, atomic write (`0600`), safe
  directory open (`0700`, `os.OpenRoot`/`Lstat`), bounded read, fail-open.
- `Close()` idempotent via `sync.Once`: cancel server context, `httpServer.Close()`, close
  listener, `transport.CloseIdleConnections()`, persist cache.

## Constitution Check

- **I. Spec-first**: this spec/plan/tasks are written before production code.
- **II. TDD**: failing tests precede each implementation phase; targeted `go test -race` loops.
- **III. Pure boundaries**: `thinkingproxy` is stdlib-only and independent from `server`/SDK/`nib`.
- **IV. Runtime enforcement**: protocol repair is deterministic proxy logic; no prompt trust.
- **V. Traceability**: explicit spec requirements, parity table, and artifact summary.
- **VI. Surgical sizing**: one plugin-local proxy package plus one narrow wiring seam.

## Complexity Tracking

- No `//nolint` suppressions; functions split to satisfy `funlen <= 80` and `gocognit <= 30`.
- No HCL/proto/public config changes; removal path is deleting `internal/thinkingproxy/` and the
  small `server.go` seam.

## Verification Gates

1. `cd plugins/sofa-harness-copilot && go test -race -count=1 ./internal/thinkingproxy/...`
2. `cd plugins/sofa-harness-copilot && go test -race -count=1 ./internal/server/...`
3. `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...`
4. `cd plugins/sofa-harness-copilot && go vet ./...`
5. `gofmt -l plugins/sofa-harness-copilot`
6. `golangci-lint run` on changed copilot package (if configured) and changed-package `go test -race`.
7. Write `specs/fix-issue99-copilot-thinking-proxy/summary.md` and `/.sofa/artifacts/summary.md`
   with mandatory `## Production Wiring` and `## Rerun & Compat Tests`.
