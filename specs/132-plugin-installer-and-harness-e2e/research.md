# Research: Slice 132

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`

## R1 — How do Claude Code and Copilot report built-in tool names?

Probed both harnesses while paused for a human interjection. Copilot reports lowercase
(`view`, `grep`, `glob`); Claude Code reports the display names (`Read`, `Grep`, `Glob`, `LS`,
`NotebookRead`). `internal/session/gates.go:isReadOnlyBuiltInTool` matched lowercase only, so Gate 1
denied the Claude spellings. Decision: normalise with `ToLower(TrimSpace(...))` and keep the original
name everywhere else (quota keys, events). Verified by
`TestGate1_ReadOnlyBuiltInToolsAreCaseInsensitive`.

## R2 — What does the codex `app-server` protocol look like?

`codex app-server` speaks JSON-RPC-like frames **without** a `jsonrpc` field: `{id, method, params}`
for client requests, `{id, result|error}` for replies, `{method, params}` for notifications, and
server-initiated requests that must be answered with the exact raw `id` bytes echoed back. The
`initialize` reply carries `userAgent` / `platformFamily` / `platformOs`. `thread/start` returns
`{thread:{id}, model, modelProvider, cwd}`; `turn/start` streams `item/agentMessage/delta` and ends
with `turn/completed`. Approval policy is `untrusted|on-request|never`; sandbox policy is
`dangerFullAccess|readOnly|workspaceWrite|externalSandbox`. The plugin (slice 130) drives this
client; the E2E fake implements exactly these frames.

## R3 — How does the codex plugin host the sofa tools?

The host tools are exposed through the `-c` MCP configuration: the plugin writes a temporary MCP
stdio bridge entry pointing at its own binary in bridge mode, so `sofa_complete_work`,
`sofa_checkpoint`, `sofa_pause_for_human` and `sofa_request_decision` surface as MCP tools. Live
smoke confirmed all four round-trip. Multiple MCP namespaces (sofa + an independent `ext` server) are
asserted in the container case (FR-011).

## R4 — Can codex reuse a host login inside a container?

No, and it must not try. `runtime = "container"` refuses `model_provider = null` with
`401 AUTHENTICATION`; a forged `options = { _test_runtime_mode = "host" }` is ignored because the
mode is derived from the sandbox spec on the host side, not from the plugin options. On
`runtime = "host"` the plugin keeps `CODEX_HOME` (default `~/.codex`) untouched and neutralises rogue
third-party MCP servers with `-c mcp_servers.<name>.enabled=false` instead of rewriting
`config.toml`; the E2E asserts the file is byte-identical.

## R5 — Why does codex refuse some paths?

`codex` rejects `CODEX_HOME`/`HOME` under a temp directory: *"Refusing to create helper binaries under
temporary dir".* The host bundle case therefore dumps its isolated home under a non-temporary path,
and the live smoke used `/root/sofa-live-codex-*`.

## R6 — What does the claude plugin need at runtime?

The container bundle is a standalone CPython 3.12 tree plus `claude_agent_sdk/_bundled/claude`. Both
are glibc artefacts (`cpython-*-gnu`, `manylinux_2_28`), so the container image must provide
`glibc >= 2.28`: `docker.io/library/golang:1.27` is pinned; `alpine` musl cannot load the binary.

## R7 — How does credential injection work for claude?

`auth.resolve_auth` selects the provider credential when `model_provider` is set and starts a
`127.0.0.1:0` proxy; the child CLI receives `ANTHROPIC_BASE_URL` pointing at the proxy and the
placeholder `ANTHROPIC_API_KEY=sofa-loopback`. The proxy replaces the placeholder with the real
`x-api-key` (api_key auth) or `Authorization: Bearer` (bearer auth) and forwards
`provider.headers` verbatim. AUTH modes are `""|auto|host`; `host` raises `401` inside a container.

## R8 — Why did the Claude E2E loop forever?

Three independent causes, each fixed with its own RED test:

1. The SSE stub reused a constant `tool_use` id, so the CLI deduplicated every later tool call and
   only the first `Write` survived.
2. `_schema_from_spec` flattened the host JSON Schema into `{name: python_type}`. The SDK's simple
   form marks every parameter required, so `sofa_checkpoint` (only `completed` + `next_steps`) was
   rejected with `Input validation error: 'decisions' is a required property`. Fixed by forwarding the
   decoded schema verbatim.
3. After an accepted completion the host locks the round (Gate 3); the stub kept requesting tools.
   Terminal calls are now detected by pairing `tool_use.id` with its `tool_result` and answering with
   plain text so the turn ends.

## R9 — Why does `sofa_checkpoint` appear only after `ToolSearch`?

Bundled `claude` 2.1 defers MCP tool schemas behind `ToolSearch`: a host tool becomes callable only
after `ToolSearch` with `{"query":"select:mcp__sofa__<name>"}`. The stub performs that step instead of
disabling tool search, so the deferred-schema path is exercised rather than bypassed.

## R10 — Which provider headers actually reach the endpoint?

With api_key auth the upstream request carries `x-api-key: <provider key>`; with bearer auth it carries
`Authorization: Bearer <token>`. `provider.headers` are copied verbatim (the E2E asserts a custom
`X-Stub-Tenant` header). The loopback placeholder is always replaced and is asserted absent in every
request.

## R11 — Why `-p 1` in the quality gate?

`internal/actor/merge` asserts a `<15ms` synchronous-intake budget
(`TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager`). With the default
`-p GOMAXPROCS` the package is starved by the other ~60 packages and the measured intake drifts to
~19ms. `internal/actor/**` is frozen by this slice's guardrails, so the gate runs packages serially,
which is also what the constitution's Tier 1 contract implies (deterministic, zero contention).

## R12 — Why did the codex stderr test flake?

`cmd.Stderr = tail` is drained by an `exec` copy goroutine. On stdout EOF the reader composed
`ErrClosed` immediately, so when the child exited mid-drain the error lost its tail (`connection
closed` with no detail). `cmd.Wait()` reaps that copy, so the reader now waits on a `processDone`
channel before reporting. Reproduced deterministically by a fake that closes stdout *before* writing
stderr.
