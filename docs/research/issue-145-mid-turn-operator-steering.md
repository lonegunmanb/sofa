# Issue #145 — Mid-Turn Operator Steering Across Codex, Claude, Copilot, and AGY Harnesses

Status: Research & Design (no production code changed by this document).
Scope: `nib.harness.v2`, the four external AgentHarness plugins, `nib/session` / `internal/session`, `internal/worker/runner`, and the board-message REST/Actor/nib route.

## 0. Executive Summary

Today an operator board message (`POST /api/v1/runs/{run_id}/nodes/{node_id}/messages`,
`internal/server/server.go:427-429`) is durable and injected into the model only at a **host drain
boundary**:

- before a turn starts: `GateController.DrainTurnInterjections` (`nib/session/gates.go:1257-1270`),
- at a non-host `PreToolUse` gate: `GateController.drainPreToolInterjections`
  (`nib/session/gates.go:1305-1319`, called at `:1393`), which is deferred while another non-host
  tool is in flight,
- at a host-tool wrapper boundary: `GateController.drainHostToolInterjections`
  (`nib/session/gates.go:1324-1334`, called at `:2001`), appended into the host tool result.

Those drains are the **only** board-message delivery routes. `PostToolUseAck.additional_context`
(`nib/proto/nib/harness/v2/harness.proto:256-259`) is a separate **read-budget / duplicate-read
advisory** transport: `GateController.PostToolUseContext` (`nib/session/gates_read_budget.go:197-253`)
builds its context from read-budget settlements, never drains the board queue, and only returns it
when the plugin advertises `supports_post_tool_context`. Codex advertises
`SupportsPostToolContext: false` (`plugins/sofa-harness-codex/internal/server/server.go:163-167`) and
so does AGY (`plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py:137`); Claude and Copilot
advertise `true` (`plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py:242`,
`plugins/sofa-harness-copilot/internal/server/server.go:321`). `afterTool` in Codex can decode an
`ack.GetAdditionalContext()` (`server.go:2133-2172`, at `:2171`) but because the capability is false
and the host never routes board messages through `PostToolUseAck`, Codex PostToolUse is **not** a
board-message delivery route.

Only **Codex** already has a native in-flight `turn/steer` helper wired inside its plugin, and even
there `session.steerTurn` has **zero production callers**. The other harnesses differ materially:

- **Claude**: pinned `claude-agent-sdk 0.2.190` exposes streaming-input plumbing (`connect` /
  `query(str | AsyncIterable)` / `interrupt`, only usable with streaming mode), but the plugin still
  calls `client.query(prompt)` with a plain string per turn.
- **Copilot**: pinned `copilot-sdk/go v1.0.19` has non-blocking `Session.Send` and an experimental
  `MessageOptions.Mode` with `SendModeImmediate`, but the plugin only uses `SendAndWait` and exposes
  no `Send` in `sdkSession`.
- **AGY** has two backends selected by `HybridBackend.open_session`
  (`plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:1777-1802`): ACP
  (`AgyACPBackend`) and the `google-antigravity` SDK (`GoogleAntigravityBackend`). Neither has native
  steer. ACP `session/prompt`/`session/cancel` exist (`acp_backend.py:1570`, `:1556`), while SDK
  `run_turn` calls `Agent.chat` (`backend.py:1261`) and cancels via `response.cancel()`
  (`backend.py:1361`). Critically, the ACP PreToolUse bridge carries `additional_context` on the
  plugin side (`acp_backend.py:930-939`, at `:936`; `_decision_to_dict` at `:417-431`, at `:430`),
  but the Python hook bridge discards it and returns only `allow`/`deny` + `reason`
  (`plugins/sofa-harness-agy/src/sofa_harness_agy/hook_bridge.py:230-246`); the PostToolUse bridge
  also discards its response (`hook_bridge.py:206-227`). So in ACP mode host-side gate accounting
  happens, but the operator text is **not currently model-visible through the PreToolUse hook**.

This document proposes:

1. a `supports_mid_turn_steer` capability flag and a `steer_turn` / `steer_turn_ack` frame pair in
   `nib.harness.v2`, with a single terminal disposition and explicit ownership for
   `APPLIED` / `QUEUED` / definite non-delivery / host-local `UNKNOWN`;
2. a control-plane + `WorkerRunner` wiring design that covers both the legacy RunActor/NodeActor
   route and the nib-backed REST→`postNibBoardMessage`→`EnqueueDecisionReq`→retry route, arms human
   confirmation gate accounting at admission/reservation time (not after ack), and never replays an
   unconfirmed steer through a hook drain;
3. phased baby-step implementation slices with mode-specific AGY validation and a hook fallback
   only at **model-visible boundaries** (turn start, host-tool result, inline denial feedback, or a
   validated cancel-and-resume), never by consuming pending text at an allowed PreToolUse that
   cannot deliver it (AGY ACP and SDK).

---

## 1. Capability Matrix

Legend:

- **Native mid-turn steer** — a protocol/SDK primitive that appends operator text to the
  *currently running* model turn without ending that turn.
- **Hook injection (board-message bill of materials)** — whether operator board text drained at a
  host boundary reaches the model through a tool hook. `PreToolUseDecision.additional_context` is
  the board-message path; `PostToolUseAck.additional_context` is advisory-only (see 1.2).
- **Cancel-and-resume fallback** — abort the active turn and re-prompt the same session with the
  operator message.

| Harness | Native mid-turn steer | Board-message hook injection today | Cancel-and-resume fallback | Primary evidence (pinned version) |
|---|---|---|---|---|
| **Codex** (`sofa-harness-codex`) | **Yes at protocol/plugin-helper level, not exposed to host.** JSON-RPC `turn/steer` (`TurnSteerParams{threadId,input,expectedTurnId}`) exists; `session.steerTurn` calls it under a compaction fence and suppresses while compacting. **Zero production callers** wire `HostTurnFrame` to `steerTurn`. `CallLocked` writes the request and, on timeout, deletes the pending id **without retracting** it (`appserver/client.go:315-343`); timeout-after-write is not proof of non-delivery. Pinned bundle is `rust-v0.174.0` (`plugins/sofa-harness-codex/scripts/build-bundle.go:34`); at that tag the app-server `turn/steer` RPC replies after enqueueing (`codex-rs/core/src/session/turn_input.rs:1-6,855-860,1165-1175`; app-server `turn_processor.rs:1256-1257,1338`) and abort clears pending queued input (`core/src/tasks/mod.rs:719-725`, `input_queue.rs:444-463`), so **RPC success is `QUEUED`, not `APPLIED`**; `steerTurn` also returns `nil` for compaction suppression (`server.go:1754-1775`, `ErrCallSuppressed`), conflating `SUPPRESSED` with success. | **Yes via PreToolUse / host-tool only.** `gateTool` forwards `PreToolUseDecision.additional_context` into hook `Context` (`server.go:2081-2129`, at `:2125`); host-tool results use `drainHostToolInterjections`. **PostToolUse is NOT a board route**: `SupportsPostToolContext: false` (`server.go:163-167`), even though `afterTool` decodes an ack context (`:2133-2172`, at `:2171`). | **Yes, existing:** `AbortTurn` → `turn/interrupt` (`server.go:603-619`); `ResumeSession` restarts app-server if dead (`:623`). | Plugin `go.mod` uses local `nib/sdk/go` replace; Codex 0.174.0 comment at `server.go:163-167`; `internal/appserver/protocol.go:139-145`; `server.go:1754-1777` (`steerTurn`), `:568-580` (`readHostFrames`), `:2081-2129` (`gateTool`), `:2133-2172` (`afterTool`); `server_test.go:1061-1091`, `:1922-1964`; production-test fake `internal/server/fakecodex_test.go:364-369` (the separate `scripts/testdata/fakecodex` has **no** `turn/steer` handler). |
| **Claude** (`sofa-harness-claude`) | **SDK surface exists; plugin not on streaming input.** `ClaudeSDKClient.connect()` accepts `str | AsyncIterable` (`client.py:106-124`); `query()` accepts `str | AsyncIterable[dict]` and for an iterable runs `async for msg in prompt: ... await self._transport.write(...)` (`client.py:290-326`, loop at `:319`), so a long-lived iterable awaits iteration and the caller must run a receive loop concurrently. Current plugin calls `await client.query(prompt)` with a plain string (`sdk_backend.py:1521-1536`, at `:1532`). `interrupt()` says "only works with streaming mode" (`client.py:328-332`). | **Yes via PreToolUse; PostToolUse advisory works** (`supports_post_tool_context=True`, `servicer.py:242`). `_on_pre_tool_use` maps `decision.additional_context` to hook `additionalContext` (`sdk_backend.py:1179-1213`); `_on_post_tool_use` / `_on_post_tool_use_failure` use `_post_tool_context_hook` (`:1215-1268`, `:1849-1866`), but that is advisory transport, not board-message delivery. | **Yes, already implemented:** `interrupt()` calls `client.interrupt()` (`sdk_backend.py:1781-1786`); `reset_after_abort()` disconnects and sets `_pending_resume_id` (`:1787-1796`). Requires streaming mode for interrupt. | `plugins/sofa-harness-claude/pyproject.toml` (`claude-agent-sdk>=0.2.0`), `uv.lock:138-139` (`0.2.190`); `sdk_backend.py:1179-1268,1447,1521-1536,1781-1796,1849-1866`; SDK `/opt/sofa-pyvenv/lib/python3.13/site-packages/claude_agent_sdk/client.py:39,106-124,290-326,328-332`. |
| **Copilot** (`sofa-harness-copilot`) | **Pinned SDK supports immediate steering; plugin does not wire it.** `Session.Send` is non-blocking (`session.go:465`); `MessageOptions.Mode` defaults to `"enqueue"` and documents "Immediate steering inherits the active format..." (`types.go:2691-2708`, at `:2694,2704`); generated RPC defines `SendMode` with `SendModeEnqueue`/`SendModeImmediate` (`rpc/zrpc.go:26579-26586`), `SendRequest.Mode` docs "`immediate` interjects during an in-progress turn" (`:15048-15051`), `SendMessagesRequest.Mode` (`:15107-15110`), and `QueuePendingItemsResult` distinguishes `InFlightSteeringCount` (folded into the running turn) from pending `SteeringMessages` (`:14056-14074`), with `QueueStateResult` pending `SteeringMessages` (`:14141-14144`). Plugin `sdkSession` exposes only `SendAndWait`/`On`/`Abort`/`Disconnect`/`ReadMCPResource` (`sdk_iface.go:41-48`) and `RunTurn` uses `SendAndWait` (`server.go:560-622`, at `:610`). | **Yes via PreToolUse; PostToolUse advisory works** (`SupportsPostToolContext: true`, `server.go:321`). `handlePreToolUse` → `ObservePreTool` (`server.go:1462-1511`), context/reason at `denyReasonWithContext` (`:1513-1523`); `handlePostToolUse` / `handlePostToolUseFailure` / `sendPostToolUse` (`:1525-1603`), advisory transport only. | **Yes:** `AbortTurn` calls `sdkSess.Abort` without `turnMu` (`server.go:753-786`); `ResumeSession` rebuilds the client and reconnects the stored session ID (`:793-854`). | `plugins/sofa-harness-copilot/go.mod` (`copilot-sdk/go v1.0.19`); `internal/server/sdk_iface.go:17-29,41-48,107-139` (`officialSession.SendAndWait`/`Abort`); `server.go:560-622,753-854,1462-1603`; SDK `session.go:465,505,542,640,668,2151`; `types.go:2691-2708`; `rpc/zrpc.go:14056-14074,14141-14144,15048-15051,15107-15110,26579-26586`. |
| **AGY — ACP backend** (`AgyACPBackend`) | **No.** ACP `run_turn` issues one `session/prompt` and awaits it (`acp_backend.py:1559-1593`, at `:1570`); abort is `session/cancel` (`:1543-1557`, at `:1556`). No steer/queue primitive in the ACP surface. | **Host-side accounting only; model-visible PreToolUse context is currently DROPPED.** ACP installs a PreToolUse hook (`acp_backend.py:209`); `_decision_to_dict` carries `additional_context` (`:417-431`, at `:430`), and the bridge handler returns `additional_context` (`:930-939`, at `:936`); the Python `hook_bridge._dispatch_pre_tool_use` ignores it and returns only `{"decision":"allow"}` or deny+reason (`hook_bridge.py:230-246`). `_dispatch_post_tool_use` also discards its response (`hook_bridge.py:206-227`), even though `_handle_bridge_post_tool_use` builds `{"additional_context": context}` (`acp_backend.py:940-966`, at `:965`). AGY advertises `supports_post_tool_context=False` (`servicer.py:137`). Host `GateController` still drains/records interjections before the hook response, so gate accounting occurs but the text does not reach the model; moreover `LocalNodeControlPlane.DrainInterjectionsForRole` marks the role consumed before the hook response (`internal/worker/runner/types.go:623-650`), so consuming on an allowed PreToolUse loses the text. On **deny**, `GateController` folds context into `deny_reason` (`nib/session/gates.go:1400-1405,1488-1493`) and AGY forwards the reason, with model visibility depending on `deny_feedback_mode` (`servicer.py:119-137`). | **Yes, ACP cancel + new prompt** (needs validation): `abort_turn()` sends `session/cancel` (`acp_backend.py:1556`), next `run_turn` sends a fresh `session/prompt` (`:1570`). Does not fix the PreToolUse context drop for non-urgent messages. | `plugins/sofa-harness-agy/pyproject.toml` + `uv.lock:365-366` (`google-antigravity 0.1.24`); `backend.py:1777-1802`; `acp_backend.py:209,417-431,930-966,1488,1543-1557,1559-1593`; `hook_bridge.py:206-227,230-246,249-255`; `servicer.py:119-137`; `internal/worker/runner/types.go:623-650`; `nib/session/gates.go:1400-1405,1488-1493`. |
| **AGY — SDK backend** (`GoogleAntigravityBackend` / `GoogleAntigravitySession`) | **No.** `HybridBackend` selects this backend for `mode in ("key","sdk")` and for `mode=auto` with `GEMINI_API_KEY` or `GOOGLE_API_KEY` (`backend.py:1777-1802`). `GoogleAntigravitySession.run_turn` calls `await self._agent.chat(prompt)` (`backend.py:1247-1262`, at `:1261`); cancellation catches `asyncio.CancelledError` and calls `await response.cancel()` (`:1361`); there is no ACP `session/prompt` or `session/cancel` in this mode. | **The SDK backend installs its own tool hook; allow-path context is NOT delivered by the pinned router.** `_build_hooks` registers `@ag_hooks.pre_tool_call_decide` (`backend.py:935-942,993-1036`, `LocalAgentConfig` at `:1527`) and returns `HookResult(allow=True, message=additional_context, modified_args=...)` on allow; pinned `google-antigravity 0.1.24` `connections/local/hook_router.py:204-218` serializes only `modified_args` on allow and `reason` on deny, so the allow-path `message` is not model-visible. Deny reason forwarding depends on `deny_feedback_mode` (`servicer.py:119-137`). `supports_post_tool_context=False` (`servicer.py:137`). Allowed PreToolUse text is dropped in both AGY backends; do not consume pending board text there. | **Validated per mode:** cancel the active `Agent.chat` via `response.cancel()` (`backend.py:1361`) and start a new chat with the operator text; lifecycle/session-resume behavior must be validated in P7b. The ACP `abort_turn` (`session/cancel`) path is **not** available here. | `plugins/sofa-harness-agy/pyproject.toml` + `uv.lock:365-366` (`google-antigravity 0.1.24`); `backend.py:916-1547` (`GoogleAntigravitySession`), `:935-942,993-1036` (SDK hook), `:1247-1262`, `:1357-1363`, `:1527` (`LocalAgentConfig`), `:1777-1802` (`HybridBackend` mode selection); pinned `connections/local/hook_router.py:204-218`; `servicer.py:119-137`. |

`supports_post_tool_context` capability summary (recorded as required):

| Plugin | `supports_post_tool_context` | Evidence |
|---|---|---|
| Codex | `false` (PostToolUse `additionalContext` corrupts strict-provider function-call pairing; keep PostToolUse silent, deliver advisories via PreToolUse) | `plugins/sofa-harness-codex/internal/server/server.go:163-167` |
| Claude | `true` | `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py:242` |
| Copilot | `true` | `plugins/sofa-harness-copilot/internal/server/server.go:321` |
| AGY | `false` | `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py:137` |

### 1.1 Detailed per-harness observations

- **Codex**: `steerTurn` (`server.go:1754-1777`) invokes app-server JSON-RPC `turn/steer` with a
  compaction fence and suppresses while compacting; tests `server_test.go:1061-1091` and
  `:1922-1964` cover compaction suppression/fencing. `RunTurn` (`server.go:500-559`) feeds host
  frames to `forwarder.HandleHostFrame` in `readHostFrames` (`server.go:568-580`). The actual
  `turn/steer` test response handler lives in `internal/server/fakecodex_test.go:364-369`; the
  separate `scripts/testdata/fakecodex` tree has **no** `turn/steer` handler. `CallLocked`
  (`internal/appserver/client.go:315-343`) registers a pending channel, checks `ctx.Err()` before
  writing, then writes the JSON-RPC frame (`:331`); on `<-ctx.Done()` (`:336-341`) it deletes the
  pending id and returns the context error **without retracting the request**, and a later response
  is dropped as an unmatched id. This is the concrete reason the host cannot treat a steer timeout
  after write as definite non-delivery.
- **Claude**: pinned SDK `ClaudeSDKClient` (`client.py:39`) has `connect(prompt: str | AsyncIterable
  | None)` (`:106-124`; `:124` chooses `_empty_stream()` for `None`/`str` and auto-connects);
  `query(prompt, session_id)` (`:290-326`) sends a string or iterates an async iterable at `:319`,
  stamping `session_id` and awaiting `_transport.write` for each message; `interrupt()` (`:328-332`)
  is only valid in streaming mode. The plugin's `run_turn` (`sdk_backend.py:1521-1536`) calls
  `await client.query(prompt)` at `:1532`; `ClaudeSDKClient(options=options)` is constructed at
  `:1447`. A streaming-input steer spike must keep receiving concurrently while the long-lived input
  iterable is awaited, and must interleave with `_on_pre_tool_use` / `can_use_tool` hooks.
- **Copilot**: plugin `RunTurn` uses `SendAndWait` (`server.go:610`) through `officialSession`
  (`sdk_iface.go:107-139`); `sdkSession` (`sdk_iface.go:41-48`) has no `Send`. The pinned SDK
  documents `Mode` as `"enqueue"` default and immediate steering inheriting the active format
  (`types.go:2691-2708`), with the generated RPC `SendMode`/`SendModeImmediate`
  (`rpc/zrpc.go:26579-26586`) and `SendRequest.Mode` semantics (`:15048-15051`). Because
  `InFlightSteeringCount` and `SteeringMessages` distinguish folded-in vs still-waiting steering
  (`:14056-14074`), the P6 spike must test an integrated `SendAndWait` turn plus concurrent
  `Send`/`Mode=immediate` and determine ack/lifecycle ordering before claiming native steer.
- **AGY ACP**: `acp_backend.py:209` registers a managed PreToolUse hook; `_resolve_pre_tool_use`
  returns a dict (`:417-431`) with `additional_context` at `:430`, and `_handle_bridge_pre_tool_use`
  exposes it to the Python bridge at `:936`. But `hook_bridge._dispatch_pre_tool_use`
  (`hook_bridge.py:230-246`) only sends tool metadata, ignores `additional_context` in the
  response, and returns `{"decision": "deny", "reason": reason}` or `{"decision": "allow"}`. Host
  `GateController` still drains/records the interjection before producing the hook decision, so
  `mustPauseForHuman`/`unrepliedHumanMessages` accounting happens for worker roles (QC is exempt via
  `SuppressHumanBoardGate`, `runner.go:747-757`, `gates.go:105-107,1280-1287`); model-visible
  delivery does not.
  `_dispatch_post_tool_use` (`hook_bridge.py:206-227`) calls the bridge RPC and throws away the
  response (`return {}`), while `_handle_bridge_post_tool_use` builds `additional_context` at
  `acp_backend.py:965` — consistent with `supports_post_tool_context=False` but also meaning no
  advisory reaches the model. On deny, `_dispatch_pre_tool_use` forwards `reason`
  (`hook_bridge.py:243-245`); `GateController` folds interjection context into `deny_reason`
  (`gates.go:1400-1405,1488-1493`), and AGY advertises `DENY_FEEDBACK_MODE_INLINE` vs `BLIND`
  depending on the isolated-home environment (`servicer.py:119-137`), so denial feedback is
  model-visible only in INLINE mode. `session/update` is handled around `acp_backend.py:1488`.
  Crucially, the host's `LocalNodeControlPlane.DrainInterjectionsForRole` appends the role to
  `interjectionDelivered` and persists it **before** the hook response is known
  (`internal/worker/runner/types.go:623-650`), so an allowed AGY PreToolUse that consumes a board
  message loses its text even though the turn continues.
- **AGY SDK**: `GoogleAntigravitySession` (`backend.py:916`) uses `Agent.chat(prompt)` (`:1261`)
  and cancels an in-flight response with `response.cancel()` (`:1361`). No ACP session or
  `session/cancel` exists. `HybridBackend.open_session` (`:1787-1802`) selects SDK for explicit
  `key`/`sdk` or `auto` with `GEMINI_API_KEY`/`GOOGLE_API_KEY`, otherwise ACP; operators using
  `mode=auto` with an API key therefore run the SDK backend even though the plugin is described as
  "ACP". The SDK backend does install a hook: `_build_hooks` (`backend.py:935-942`) registers
  `@ag_hooks.pre_tool_call_decide` (`:993-1036`) which calls `cb.pre_tool_use`, returns
  `HookResult(allow=False, message=deny_reason)` on deny and
  `HookResult(allow=True, message=additional_context, modified_args=...)` on allow; `LocalAgentConfig`
  is built at `:1527`. However pinned `google-antigravity 0.1.24`
  (`connections/local/hook_router.py:204-218`) copies only `result.modified_args` on ALLOW and
  `result.message` into `reason` on DENY. Therefore allow-path context is **not** model-visible in
  SDK mode either; deny reason visibility depends on `DENY_FEEDBACK_MODE_INLINE`/`BLIND`
  (`servicer.py:119-137`). Any AGY fallback or hook-context statement must be split by backend and
  must not consume pending text on an allowed PreToolUse.

### 1.2 Current host-side delivery path (shared by all four)

**Board-message queues and drains**

- Durable queue and per-role ledger: `LocalNodeControlPlane.EnqueueInterjection`
  (`internal/worker/runner/types.go:559-598`), `DrainInterjectionsForRole` (`:600-660`),
  `HasPendingInterjections` (`:743`), and `InterjectionDelivered` per-role ledger state
  (`types.go:456-458`). `Target=worker|qc|both` is normalized and tracked per role.
- `GateController` drains:
  - `DrainTurnInterjections` (`nib/session/gates.go:1257-1270`),
  - `drainPreToolInterjections` (`:1305-1319`; called at `:1393`; returns empty `AdditionalContext`
    while another non-host tool is in flight and defers the text),
  - `drainHostToolInterjections` (`:1324-1334`; called at `:2001`; interjection text is appended to
    the host tool result context).
  Text is formatted with `session.FormatInterjectionForLLM` (`nib/session/diary.go:178-186`, MCP
  provenance fence).
- Gate accounting happens inside the drains: `recordInterjectionsLocked` (`gates.go:1275-1289`)
  sets `mustPauseForHuman` when `WaitForConfirmation`, increments `unrepliedHumanMessages` (only for
  roles without `SuppressHumanBoardGate`; QC is exempt at `nib/session/runner.go:747-757,1005`,
  `gates.go:105-107,1280-1287`), and emits exactly one `EventHumanInterjection` (GateController is
  the single emitter).
  `recordMidTurnInterjectionsLocked` (`:1292-1299`) tracks pending/deferred text for recovery.
  These flags are consumed by `preToolHumanGateLocked` (`:1536-1539`, function at `:1705`),
  `hostToolHumanGateLocked` (`:2210-2217`), and `hostToolCompletionGateLocked` (`:2219-2223`,
  blocking completion while `unrepliedHumanMessages > 0`).

**PostToolUseAck advisory transport (NOT board-message delivery)**

- `GateController.PostToolUseContext` (`nib/session/gates_read_budget.go:197-253`) releases
  post-tool reservations and settles the read-only budget. It builds read-budget/stall advisories
  and returns `PostToolUseOutput{AdditionalContext: advisory}` only when
  `supportsPostToolContext` is true; otherwise it queues the advisory in
  `queuePendingAdvisoryLocked(advisory)`. It never calls `DrainInterjections` and never drains the
  operator board queue.
- Therefore a long non-host command completing in Codex does **not** deliver a pending board
  message via PostToolUseAck; the message waits for the next turn start, non-host PreToolUse, or
  host-tool drain. Codex's `SupportsPostToolContext=false` (`server.go:163-167`) and AGY's
  `servicer.py:137` must be reflected by any acceptance test or implementation; `afterTool`'s
  ability to decode `ack.GetAdditionalContext()` (`server.go:2133-2172`) is not a delivery path.

---

## 2. Protocol Proposal for nib.harness.v2

### 2.1 Capability flag

Add to `GetCapabilitiesResponse` (`nib/proto/nib/harness/v2/harness.proto:57-73`), using the next
free tag after `builtin_tools = 12`:

```proto
// Native mid-turn steering: when true the host may send SteerTurnRequest on the
// active RunTurn stream and the plugin MUST answer with SteerTurnAck.
bool supports_mid_turn_steer = 13;
```

Proto3 default `false` keeps every existing plugin on the hook/turn-boundary fallback. The host
**MUST NOT** send `steer_turn` unless the plugin advertised `true` during the capability handshake
(see 2.4 for why this is mandatory, not an optimization).

### 2.2 HostTurnFrame steer message

Extend the existing oneof (`harness.proto:228-236`, fields 1–5):

```proto
message HostTurnFrame {
  oneof payload {
    StartTurnRequest start_turn = 1;
    PreToolUseDecision pre_tool_use_decision = 2;
    PostToolUseAck post_tool_use_ack = 3;
    InvokeHostToolResponse invoke_host_tool_response = 4;
    FlushRequest flush_request = 5;
    SteerTurnRequest steer_turn = 6; // new
  }
}

message SteerTurnRequest {
  string steer_id = 1;            // stable idempotency key (HumanInterjection.ID)
  string turn_id = 2;             // expected active turn; empty = current active turn
  string text = 3;                // host-formatted via FormatInterjectionForLLM (MCP fence preserved)
  string target_role = 4;         // "worker" | "qc" | "both"; host routing hint, plugin may ignore
  bool wait_for_confirmation = 5; // mirrors HumanInterjection.WaitForConfirmation
  int64 deadline_unix_millis = 6; // optional host deadline; 0 = turn lifetime
}
```

`text` is produced by `session.FormatInterjectionForLLM` (`nib/session/diary.go:178-186`) so MCP
provenance fences are preserved; the raw persisted record remains in the host. The plugin must send
`steer_turn` on the **existing active `RunTurn` bidirectional stream** — at most one active
`RunTurn` stream per `session_id` (`harness.proto:12-16`) — serialized with other host frames and
`FlushRequest` ordering.

### 2.3 Ack, ownership, and failure semantics

Add `SteerTurnAck` to `PluginTurnFrame` (`harness.proto:274-283`, new field 7) and a status enum.
Multiple frames per `steer_id` are allowed only for progress (`QUEUED` then a terminal state);
**exactly one terminal disposition** per `(steer_id, target_role)` is committed by the host.

```proto
enum SteerTurnStatus {
  STEER_TURN_STATUS_UNSPECIFIED = 0;
  STEER_TURN_STATUS_APPLIED = 1;     // terminal: text entered the running turn's model context
  STEER_TURN_STATUS_QUEUED = 2;      // non-terminal: plugin owns delivery; final ack REQUIRED before TurnResult
  STEER_TURN_STATUS_SUPPRESSED = 3;  // terminal definite non-delivery: safe for host hook fallback
  STEER_TURN_STATUS_REJECTED = 4;    // terminal definite non-delivery: safe for host hook fallback
  STEER_TURN_STATUS_UNSUPPORTED = 5; // terminal definite non-delivery: capability/frame mismatch
  STEER_TURN_STATUS_FAILED = 6;      // terminal: plugin-owned queued delivery definitely failed; safe fallback
}

message SteerTurnAck {
  string steer_id = 1;
  string turn_id = 2;
  SteerTurnStatus status = 3;
  string reason = 4;          // human-readable diagnostics (plugin-scrubbed)
  bool applied_to_model = 5;  // true ONLY when status=APPLIED and text is model-visible
}
```

`UNKNOWN` is a **host-local** outcome, never inferred from a plugin ack.

**Codex acknowledgement mapping (pinned `rust-v0.174.0`).** `plugins/sofa-harness-codex/scripts/build-bundle.go:34`
pins `rust-v0.174.0`. At that tag, `turn/steer` submission replies before updating model context
(`codex-rs/core/src/session/turn_input.rs:1-6`), enqueues and reports `Steered` (`:855-860`,
`:1165-1175`), and app-server returns that as RPC success (`turn_processor.rs:1256-1257,1338`);
abort clears pending queued input (`core/src/tasks/mod.rs:719-725`,
`core/src/session/input_queue.rs:444-463`). Therefore the Codex plugin **MUST ack `QUEUED` on
`turn/steer` RPC success, never `APPLIED`**. It may ack `APPLIED` only after correlated evidence
that the steered input entered model context (for example an observed app-server turn/item event
tied to the queued input); if the pinned app-server protocol exposes no such correlation, the
plugin MUST either keep `supports_mid_turn_steer=false` or send only `QUEUED` and let the host
resolve the turn-end outcome as `UNKNOWN` — never `APPLIED` on RPC success. On an abort that clears
queued input, the plugin may send terminal `FAILED`/`SUPPRESSED`; otherwise `TurnResult` without a
conclusive ack becomes host `UNKNOWN` with no automatic fallback. The existing helper `steerTurn`
(`plugins/sofa-harness-codex/internal/server/server.go:1754-1775`) returns `nil` for compaction
suppression (including `ErrCallSuppressed`); it must expose a distinct `SUPPRESSED` outcome instead
of conflating suppression with queued/success. The local fake only logs and returns success
(`internal/server/fakecodex_test.go:364-370`), so tests need a fake that enqueues and then aborts
before consumption.

**Ownership and host state machine** (per `steer_id` × role; `Target=both` is two independent role
entries because the worker and QC sessions are drained independently at
`worker_runner.go:872-891`):

| Host state | Meaning | Allowed transitions |
|---|---|---|
| `RESERVED` | Admission happened; text is hidden from hook drains for this role; gate accounting is already armed (see 3.4); at most one steer frame per `steer_id`. | `APPLIED`, `QUEUED_OWNED`, `FALLBACK_RELEASED` (definite non-delivery or pre-write failure), `UNKNOWN` (frame written, no conclusive ack by deadline) |
| `QUEUED_OWNED` | Plugin accepted ownership and must inject before turn end; host MUST NOT release text to hook drains while owned. | `APPLIED` (plugin's final ack), `FALLBACK_RELEASED` (plugin sends terminal `FAILED`/`SUPPRESSED`/`REJECTED` guaranteeing it did not and will not apply), `UNKNOWN` (turn ends without final ack) |
| `APPLIED` | Terminal; confirmed model-visible. Host commits per-role delivery ledger (`types.go:456-458`) and removes the pending FIFO item; never hook-fallback. Late duplicate acks are idempotent. | terminal |
| `FALLBACK_RELEASED` | Terminal for the steer attempt; plugin guaranteed the text was not/will not be applied. Host unhides the item for the normal turn-start/PreToolUse/host-tool drain. Accounting already armed once at admission, so the fallback drain MUST NOT increment counts or re-emit `EventHumanInterjection`. | terminal (hook path owns delivery) |
| `UNKNOWN` | Frame was written to the transport but the outcome cannot be resolved. Host MUST NOT auto-fallback (the plugin may still apply it, e.g. Codex `CallLocked` timeout after write, `client.go:315-343`). Keep text hidden from automatic hook/turn replay. Continue accepting a late `SteerTurnAck` on the active stream until `TurnResult`: late `APPLIED` → `APPLIED` (fallback suppressed); late definite terminal `FAILED`/`SUPPRESSED`/`REJECTED`/`UNSUPPORTED` → `FALLBACK_RELEASED`. If `TurnResult` or stream close arrives with no conclusive ack → terminal `UNKNOWN`, surface operator-visible delivery-unknown status; an explicit operator retry creates a new attempt/ID. | terminal with operator-visible `delivery_unknown` status |

Rules that resolve the previous ambiguities:

- **No timeout-as-non-delivery.** A timeout after the frame was written is `UNKNOWN`, not
  `SUPPRESSED`/`UNSUPPORTED`. Only a pre-write failure (transport never accepted the frame) or an
  explicit terminal `FAILED`/`SUPPRESSED`/`REJECTED`/`UNSUPPORTED` ack allows hook fallback.
- **QUEUED is plugin ownership, not host fallback.** Once the host receives `QUEUED`, the item is
  excluded from host hook drains. The plugin MUST send a final `APPLIED` or `FAILED` ack before its
  `TurnResult`; the host processes plugin frames in stream order, so an ack emitted before
  `TurnResult` is consumed first. A turn ending while still `QUEUED`/`UNKNOWN` becomes terminal
  `UNKNOWN` and is not auto-replayed.
- **Turn-end and abort ordering.** On `TurnResult`, host abort (`AbortTurn`), or pause/abort
  (`PauseNodeReq`): a `RESERVED` frame that was never sent is safely released to hook fallback
  (accounting already armed once); a written-but-unresolved or still-`QUEUED` steer becomes
  `UNKNOWN`; no new steer frames are sent while pause is pending or the turn is ending.
- **Idempotency.** `steer_id` is the stable interjection ID. Host sends at most one steer frame per
  `(steer_id, role)`; a retry of the same frame returns the cached disposition. Plugins MUST cache
  the terminal ack per `steer_id` for the session and never apply the same `steer_id` twice.
- **Honest delivery guarantee.** The protocol guarantees **at-most-once automatic application per
  `steer_id` across native steer and hook fallback**. It does not claim exactly-once end-to-end
  when the transport outcome is `UNKNOWN`; that outcome is surfaced as `delivery_unknown` instead of
  blindly re-sending. Confirmed model-visible delivery is `APPLIED`.
- **Required tests** (P2/P3/P4): (a) applied-before-timeout — frame written, ack late but before
  `TurnResult` → `APPLIED`, no hook fallback, single ledger commit; (b) queued-before-hook — plugin
  acks `QUEUED`, concurrent PreToolUse/turn-start drain does not deliver text; final `APPLIED`
  removes it; final `FAILED` releases and hook delivers exactly once; (c) timeout-after-write with no
  ack → `UNKNOWN`, no auto fallback; (d) definite rejection → hook fallback once with accounting
  unchanged; (e) old-descriptor wire decode test (2.4).

### 2.4 Backward compatibility (corrected old-binary behavior)

- New fields use new tags only; existing `PreToolUseDecision`/`PostToolUseAck` semantics are
  unchanged (`harness.proto:248-259`).
- **Capability gating is mandatory.** The host must check `supports_mid_turn_steer` from the
  plugin's `GetCapabilitiesResponse` before ever writing field 6. This is the only protection for
  already-released binaries: an older generated descriptor decodes the new oneof field as unknown
  bytes and leaves `HostTurnFrame.Payload == nil`. In `nib/sdk/go/forwarder.go:323-325`,
  `HandleHostFrame` checks `frame == nil || frame.Payload == nil` and returns `ErrNilHostFrame`
  **before** the payload switch (`:326-338`); `ErrUnsupportedHostFrame` (`:22-24`) is only the
  default case for a recognized payload type. Codex's `readHostFrames` (`server.go:568-580`)
  cancels the turn on every error except `ErrUnsupportedHostFrame` (`:575-577`), so an
  already-released plugin that somehow receives field 6 **cancels its turn** rather than ignoring
  it.
- A newly built SDK with the updated proto can handle `steer_turn` (or report `UNSUPPORTED`), but
  that cannot change old binaries already deployed. P2 must add a wire-decode regression test that
  encodes a `HostTurnFrame{steer_turn}` and decodes it with the pre-change descriptor fixture,
  asserting `Payload == nil` / `ErrNilHostFrame`; P4 must test that the host never sends steer to a
  plugin whose capability is `false`.

---

## 3. Control-Plane & `WorkerRunner` Wiring Proposal

### 3.1 Goal

`POST /api/v1/runs/{run_id}/nodes/{node_addr}/messages` should push an urgent operator message into
the currently active model turn without duplicating it at the next tool hook or turn boundary, while
preserving the existing hook fallback for plugins without native steering and for explicit
`delivery=hook` requests.

### 3.2 Request shape and routing (legacy AND nib-backed routes)

Extend `run.EnqueueInterjectionReq` (`internal/actor/run/node_types.go:916-930`) with:

```go
type InterjectionDelivery string
const (
    InterjectionDeliveryAuto  InterjectionDelivery = "auto"  // steer if capability+active turn, else hook
    InterjectionDeliverySteer InterjectionDelivery = "steer" // require steer attempt or definite fallback policy
    InterjectionDeliveryHook  InterjectionDelivery = "hook"  // legacy hook/turn-boundary path only
)
// New field: Delivery InterjectionDelivery `json:"delivery,omitempty"` (default auto)
```

Validate/normalize server-side (default `auto`). Do not conflate it with
`WaitForConfirmation`/`Target`.

**Legacy route (RunActor/NodeActor)**

- `handlePostBoardMessage` (`internal/server/handlers.go:2261-2322`) calls
  `s.cfg.Backend.EnqueueInterjection` (`:2316`); `daprBackend.EnqueueInterjection`
  (`internal/server/handlers.go:232-245`) calls the node stub directly. The citations
  `run_actor.go:9051-9064`, `:9182` are the separate failed-node wake path, not this REST path.
- Add a node/worker control operation mirroring `PauseNodeReq`
  (`internal/actor/run/node_types.go:531-546`) to push a reservation/steer to the active worker
  attempt; the Dapr/NodeActor FIFO record keeps the hint (e.g. a `Delivery` field on the
  interjection/ConversationEntry persisted with the message) so Actor restart/recovery preserves
  it. `RunActor` keeps wake-first ordering (`run_actor.go:9051-9064`, `:9182`).
- `WorkerRunner` resolves the live session/turn for the target role and calls a new runtime
  `SteerTurn(ctx, SteerRequest)`; if no active turn, capability is false, or delivery is `hook`,
  fall through to the existing `LocalNodeControlPlane` queue (`types.go:559-598`) so the next drain
  delivers it.

**Nib-backed route (must be wired; previously missing from the proposal)**

`handlePostBoardMessage` checks `s.isNibBackedNode(sum)` at `handlers.go:2311-2317` and returns via
`s.postNibBoardMessage` **before** the legacy `Backend.EnqueueInterjection` call at `:2316`, so a
steer change confined to a RunActor/node RPC would never see nib-backed posts. Current nib flow:

1. `postNibBoardMessage` (`handlers.go:2324-2370`) persists the durable row via
   `boardStore().appendInterjection` (`:2344`) using `nibBoardAppendInput`
   (`internal/server/nib_node_projection.go:779-788`) → `session.ConversationEntry` plus a blocked
   `session.HumanInterjection` (`nib_node_projection.go:790-838`, entry creation `:826-836`).
2. If a task snapshot exists, it calls `deliverNibBoardInterjection` (`handlers.go:2358`,
   `internal/server/nib_task_decision.go:23-69`). That builds `worker.EnqueueDecisionReq{TaskID,
   Generation, Attempt, LeaseID, Decision: executor.Decision{ID, Answer, Target, WaitForConfirmation,
   SourceKind, SourceClientName, PreserveID: true}}` (`nib_task_decision.go:37-54`) and calls the
   generation/attempt/lease-fenced worker `/enqueue_decision`; the worker validates the fence in
   `TaskWorker.handleEnqueueDecision` (`nib/worker/handlers.go:99-145`) via `OnCheckDecisionTarget`
   (`nib/worker/gen/workerstate/domain/control.go:139-172`): a **process-id mismatch** returns 409
   `STALE_PROCESS` (`handlers.go:127-131`), while a generation/attempt/lease mismatch produces
   **no active match** (`ControlNotFound`, HTTP 200 with `Accepted:false, Found:false`,
   `handlers.go:141-145`); on a match it enqueues into the matched active attempt
   (`act.enqueueDecision`). `EnqueueDecisionReq` is defined
   at `nib/worker/types.go:151-158`; `executor.Decision` at `nib/worker/executor/spi.go:141-150`.
3. On a transient delivery failure, `postNibBoardMessage` calls
   `scheduleNibBoardDeliveryRetry` (`handlers.go:2359`, `internal/server/nib_board_delivery.go:36-72`)
   which spawns `retryNibBoardDelivery` (`:75-110`, bounded attempts/backoff). Before each attempt it
   refreshes the target via `resolveNibBoardRetryTarget` (`:118-146`): `GetTask(ctx, taskID,
   expectedGeneration)`; on missing lease it keeps retrying (failover keeps Generation and rotates
   Lease/Attempt), on terminal/generation change/404 it stops. `retryNibBoardDelivery` then calls
   `deliverNibBoardInterjection` with the **same persisted `entry`** (`:100`).

Proposed hint trace for nib-backed tasks:

1. Add `Delivery` to `session.ConversationEntry` (`nib/session/diary.go:616-635`) and
   `nibBoardAppendInput` (`nib_node_projection.go:779-788`); copy it into the entry in
   `appendInterjection` and into the blocked `HumanInterjection` (`:826-836`). This makes the hint a
   durable property of the board row and the replay source of truth.
2. Add `Delivery` to `executor.Decision` (`spi.go:141-150`) so it travels inside the existing
   `worker.EnqueueDecisionReq` (`nib/worker/types.go:151-158`) without a new RPC; copy
   `entry.Delivery` into `Decision` in `deliverNibBoardInterjection` (`nib_task_decision.go:37-54`).
3. Retry automatically preserves the hint because `retryNibBoardDelivery` reuses the persisted
   `entry` and generation/lease fence (`nib_board_delivery.go:75-146`).
4. **Durable per-(message ID, role) ownership across nib failover (must be added).** Persisting
   `Delivery` alone is insufficient. On the production nib route, reservations live in the
   attempt-local `GateController`; `internal/cli/worker_cmd.go:678-685` builds the executor without
   a `ControlPlane`, so `resolveControlPlane` (`internal/worker/runner/sofa_worker_executor.go:2126-2136`)
   constructs `LocalNodeControlPlane` with no `StatePath`; `activeTask.decisions` is per attempt
   (`nib/worker/types.go:206-207,217-245`); and `retryNibBoardDelivery` resends the same
   `ConversationEntry` to a rotated lease (`internal/server/nib_board_delivery.go:75-110,118-146`).
   Therefore:
   - **Authoritative server record:** persist a `DeliveryDisposition` per `(entry.ID, role)` on the
     durable board row with `state` (`RESERVED|SENT|QUEUED|APPLIED|FALLBACK_RELEASED|UNKNOWN`),
     owner fence `(Generation, Attempt, LeaseID, WorkerID)`, and `sent_at`. Atomically write `SENT`
     **before** calling `/enqueue_decision`; do not leave ownership only in memory.
   - **Durable worker state:** configure production `LocalNodeControlPlane.StatePath`
     (`internal/worker/runner/types.go:433-440,470-540`) and persist the reservation/steer
     disposition before writing a steer frame, so an in-place attempt restart consults the same
     record.
   - **Fenced disposition report:** add a worker→server generation/attempt/lease-fenced report
     (ack callback/board API) that updates the board row on `QUEUED`/`APPLIED`/definite failure and
     ignores stale fences; this is the authority for retry decisions.
   - **Retry/rotation quarantine:** `resolveNibBoardRetryTarget`/`retryNibBoardDelivery` must consult
     the persisted disposition before resending. If a prior owner reached `SENT`/`QUEUED` and died
     without a definite pre-send failure or terminal non-delivery report, transition to `UNKNOWN`
     and quarantine: no `/enqueue_decision` resend and no hook fallback. Retry to a new lease is
     allowed only after a definite pre-send failure or terminal
     `FAILED`/`SUPPRESSED`/`REJECTED`/`UNSUPPORTED`.
   - **Replacement-attempt check:** the worker receiving a retried `EnqueueDecisionReq` must check
     the carried disposition and its durable state; if an owner fence mismatch or prior-send state
     indicates possible delivery, skip steering and report quarantined/unknown rather than send.
5. Active runner consumption: today `activeTask` decisions are pulled only when
   `attemptScopedControlPlane.DrainInterjections` / `DrainInterjectionsForRole`
   (`internal/worker/runner/sofa_worker_executor.go:1447-1466`) calls `drainRuntimeDecisions`
   (`:1680-1705`), which converts answer/decisions via `enqueueDecisionAnswer` (`:1660-1677`) into
   `NodeControlPlane.EnqueueInterjection` (`types.go:559-598`) and only then lets `GateController`
   drain at hooks/turn boundaries. For `delivery=auto|steer` to be immediate, the worker's
   `handleEnqueueDecision` path must notify a per-attempt active-runner steering hook registered by
   `SofaWorkerExecutor`/`WorkerRunner` (or the Decision queue must expose a push callback) so the
   live `RunTurn` stream gets `steer_turn` immediately instead of waiting for the next pull. The
   decision is still recorded/admitted in the GateController at reserve time (3.4); on definite
   non-delivery/fallback it is enqueued into the normal FIFO via `enqueueDecisionAnswer` so the next
   drain delivers it once. `DrainInterjections*` must filter out items with an active reservation
   for that role.
6. `delivery=hook` explicitly skips the steer hook: the decision stays in `activeTask.decisions`,
   is pulled by the existing drain path, and uses legacy hook/turn-boundary injection at
   model-visible boundaries. This is the explicit override tested below.

Required nib-backed REST→worker tests (P4):

- `delivery=steer` on a running nib-backed node with valid TaskID/Generation/Attempt/LeaseID
  triggers the active runner steer path and preserves `Delivery` in the persisted board entry.
- Definite pre-send `/enqueue_decision` failure (request not accepted) schedules
  `retryNibBoardDelivery`; a rotated lease (same generation, incremented Attempt) receives the retry
  with the same message ID and same `Delivery` hint, and the final ack/fallback is single-delivery.
- **Accepted-before-response-loss on a replacement lease:** the first lease accepts the decision
  and steers (or may have written a steer frame) but the worker/network dies before the response or
  terminal ack reaches the server. The same-generation retry to the new lease consults the durable
  board-row `SENT`/`QUEUED` disposition, transitions to `UNKNOWN`, and must NOT resend the decision
  or release hook fallback; the operator sees `delivery_unknown`. Retry may proceed only after a
  definite pre-send failure or terminal non-delivery report.
- Explicit `delivery=hook` never sends `steer_turn`; the message appears at the next model-visible
  drain (turn start or host-tool boundary).
- Retry stop precision: an authoritative generation change, terminal task, or missing task stops
  retry in `resolveNibBoardRetryTarget` (`nib_board_delivery.go:90-102,118-146`); retry does not
  stop on a stale delivery 409 (`STALE_PROCESS`, which is a **process-id** mismatch at
  `nib/worker/handlers.go:127-131`; a lease/generation mismatch instead returns 200
  `Accepted:false, Found:false` from `workerstate/domain/control.go:139-172`). Same-generation
  lease-rotation retry refreshes the target snapshot, but the durable disposition rule above still
  prevents resending after a possible send.

### 3.3 Pushing to an active turn

1. Only when the target role's node attempt is `RUNNING`, the harness advertises
   `supports_mid_turn_steer=true`, and a live `RunTurn` stream exists, the host reserves the
   interjection (3.4) and sends `HostTurnFrame.steer_turn` on that active stream — never opening a
   second `RunTurn` (`harness.proto:12-16`).
2. The writer serializes `steer_turn` with existing host frames and `FlushRequest` ordering;
   `turn_id` pins the expected active turn so a stale turn cannot receive a new turn's steer.
3. `Target=worker|qc|both` maps to the worker or QC session/drain hooks (`worker_runner.go:872-891`,
   `types.go:456-458,600-660`); each role has independent reservation/ledger state. If one role has
   no active turn or capability while the other does, the active role steers and the other falls
   back independently.
4. No active turn, capability `false`, `delivery=hook`, pause pending, or Codex compacting →
   do not send a frame; either keep it queued for the next boundary or use definite fallback
   (`FALLBACK_RELEASED` where it was a reserved steer attempt).

### 3.4 Admission/accounting vs text delivery (confirmation gate during reservation)

Current code records interjections inside drains **before** tool gates:
`recordInterjectionsLocked` (`gates.go:1275-1289`) is called from all three drains (`:1266`,
`:1310`, `:1329`), setting `mustPauseForHuman`/`unrepliedHumanMessages` for non-suppressed worker
roles and emitting `EventHumanInterjection` (QC has `SuppressHumanBoardGate=true` at
`nib/session/runner.go:747-757,1005` and stays exempt, `gates.go:105-107,1280-1287`);
`preToolHumanGateLocked` (`:1536-1539`) and the host-tool gates (`:2210-2223`) then block
mutations/completion. If a steer reservation hid the message from the
drains while waiting for an `APPLIED` ack, a concurrent mutating `PreToolUse` or completion could
slip through with the old gate state.

Proposed invariant: **admission/accounting is atomic with reservation, before sending the steer
frame; text delivery is separate.**

- `reserveSteerInterjection(role, item)` acquires the role GateController mutex and in one critical
  section: (a) registers `reservedSteerIDs[item.ID]` so every `Drain*Interjections` filters the text
  out (no duplicate hook delivery); (b) idempotently admits the item for that role via an
  `admitInterjectionLocked` helper equivalent to `recordInterjectionsLocked`
  (`nib/session/gates.go:1275-1289`): for the **worker** role (and any role whose GateController
  does not set `SuppressHumanBoardGate`) set `mustPauseForHuman` when `WaitForConfirmation` and
  increment `unrepliedHumanMessages`; for **QC** (`SuppressHumanBoardGate=true` in
  `nib/session/runner.go:747-757,1005`; documented at `gates.go:105-107`) DO NOT set
  `mustPauseForHuman` or `unrepliedHumanMessages` — QC has no board-reply tool and must never park
  for a human, and `sofa_qc_submit_verdict` is a `HostToolHandoff`
  (`nib/session/protocol_tools.go:308-312`) that is still subject to `mustPauseForHuman` at
  `gates.go:2210-2216,2427-2432`, so arming QC would block the verdict; in both roles emit a single
  `EventHumanInterjection` and record `accountedInterjectionIDs[(item.ID, role)]`; (c) returns only
  after the gate flags are visible to concurrent PreToolUse/host-tool/completion checks.
- Because (b) runs before sending, a concurrent mutating `PreToolUse` is denied by Gate 1
  (`gates.go:1536-1539`/`:1705`) and a completion host tool is rejected while
  `unrepliedHumanMessages > 0` (`:2219-2223`), even if the steer ack is still pending.
- On `APPLIED`: mark the role delivered in the interjection ledger and remove the pending FIFO
  item; gate flags stay counted once (no re-increment).
- On definite fallback release: drop the reservation; a later drain returns the text, but
  `recordInterjectionsLocked`/`recordMidTurnInterjectionsLocked` consult
  `accountedInterjectionIDs` and skip accounting/event emission for already-admitted IDs (while
  still tracking the text in `pendingTurnInterjections`/`deferredInterjections` as needed). No
  double count, no second `EventHumanInterjection`.
- On `UNKNOWN`: keep the reservation (hidden) and accounting armed; the operator-visible status is
  `delivery_unknown`; no hook fallback and no double count.
- Per-role keying / QC exemption: `accountedInterjectionIDs` and reservations are keyed by
  `(interjection ID, role)`. For `Target=both`, the worker role arms `mustPauseForHuman` /
  `unrepliedHumanMessages` and fences mutations, while the QC role records delivery/event identity
  and reservation fence **without** worker-only pause/reply accounting, so the QC verdict remains
  callable. `qc` must not be counted by the worker's drain.
- Required tests: (a) concurrent reserved steer with `WaitForConfirmation=true` plus a mutating
  `PreToolUse`; assert the PreToolUse is denied while the steer is pending; then exercise both
  `APPLIED` (no duplicate hook text, one event/count) and `REJECTED` → hook fallback (one text
  delivery, one event/count). (b) For `Target=qc` and `Target=both`, assert worker mutations remain
  fenced while `sofa_qc_submit_verdict` remains callable and QC can end the round.

### 3.5 Avoiding duplicate delivery

- Reservation hides text from host hook drains; per-role `InterjectionDelivered` ledger
  (`types.go:456-458,559-660`) and GateController pending/deferred state (`gates.go:225-229`,
  `:1227-1254`) must consult the reservation/terminal state before returning or replaying text.
- Terminal states in 2.3 are the single source of truth: `APPLIED` never falls back; definite
  non-delivery releases exactly once; `QUEUED` stays plugin-owned and is excluded from hook drains;
  `UNKNOWN` is quarantined and surfaced, never auto-replayed.
- Existing idempotency (`Idempotent: decision.PreserveID`, `enqueueDecisionAnswer`
  `sofa_worker_executor.go:1666-1676`, `LocalNodeControlPlane` dedup `types.go:570-598`) is reused
  for retries/replays of the same message ID, but attempt-local dedup is not sufficient across nib
  failover: the authoritative server board-row `DeliveryDisposition` and worker-to-server fenced
  disposition report defined in 3.2 own per-`(message ID, role)` disposition and quarantine
  `UNKNOWN` on owner loss after a possible send.

### 3.6 Interaction with TurnGate, read-only quota, and `sofa_pause`

- Steering is not a tool call: it must not enter TurnGate slot correlation, read-only quota
  accounting, or tool-call sequence space (`nib/session/gen/turngate/service.go`,
  `verification/tla/generated/proofs.lock.json`). No TurnGate event-alphabet change is expected;
  if any timing change affects pre-tool interjection admission, update
  `nib/contracts/turngate/turn_gate_spec.go` and run `scripts/verify-tla.sh` without `--force` so
  the lock stays valid.
- Suppress native steer while pause is pending (`preToolPauseGateLocked` call at
  `gates.go:1530-1536`; `PauseNodeReq` in `node_types.go:531-546`) and while Codex is compacting
  (`steerTurn` `server.go:1754-1777`). If a reservation is already admitted, either wait until the
  pause completes or release it as a definite fallback without sending a steer frame; never inject
  into a turn about to abort/checkpoint.

### 3.7 Model-visible fallback boundaries (AGY ACP and SDK)

AGY has no native steer; non-urgent board messages rely on hook/turn-boundary injection. That
fallback must be **conditional on a model-visible delivery path**, because the host currently marks
a role consumed inside `LocalNodeControlPlane.DrainInterjectionsForRole` before the hook response is
observed (`internal/worker/runner/types.go:623-650`).

- **Allowed PreToolUse is not model-visible for AGY:**
  - ACP: `hook_bridge._dispatch_pre_tool_use` ignores the bridge response's standalone
    `additional_context` and returns `{"decision":"allow"}` (`hook_bridge.py:230-246`), even though
    `acp_backend.py:930-939` supplies it.
  - SDK: `_pre_tool_decide` (`backend.py:993-1036`) returns `HookResult(allow=True,
    message=additional_context, modified_args=...)`, but pinned `google-antigravity 0.1.24`
    `connections/local/hook_router.py:204-218` copies only `modified_args` on allow; the allow-path
    `message` is not serialized to the model.
  - Therefore, on an allowed PreToolUse in either AGY backend, the host MUST keep the message
    pending for the next turn-start or host-tool boundary: do not mark it delivered/consumed and do
    not hide it behind a reservation. Either skip PreToolUse interjection draining for AGY allowed
    paths or delay the `InterjectionDelivered` write until the response confirms model-visible
    carriage (a response-attributed hook consume). If neither is feasible in scope, fallback at
    allowed PreToolUse must be disabled for AGY.
- **Denial feedback may be model-visible only in INLINE mode.** `GateController` folds context into
  `deny_reason` (`nib/session/gates.go:1400-1405,1488-1493`); ACP forwards `reason`
  (`hook_bridge.py:243-245`) and SDK maps deny to `HookResult(allow=False, message=deny_reason)`
  (`backend.py:1016,1032`). AGY advertises `DENY_FEEDBACK_MODE_INLINE` in isolated-home mode and
  `DENY_FEEDBACK_MODE_BLIND` otherwise (`servicer.py:119-137`). A denied PreToolUse may consume the
  message once only when the advertised mode is INLINE (or another validated model-visible reason
  path exists); BLIND mode must keep it pending.
- **Valid model-visible fallback boundaries:** turn start (`DrainTurnInterjections`), host-tool
  result (`drainHostToolInterjections`, appended into the host tool result the model receives),
  inline denial feedback as above, or a validated AGY cancel-and-resume (`session/cancel` +
  new `session/prompt` in ACP; `response.cancel()` + new `Agent.chat` in SDK).
- **Acceptance cases (both AGY ACP and SDK):** (a) allowed read with a pending non-confirmation
  message leaves the message pending (not consumed) and delivers it at the next turn-start or
  host-tool boundary; (b) denied tool in INLINE mode may deliver once via denial feedback; (c)
  denied tool in BLIND mode does not consume it; (d) cancel-and-resume fallback validated per mode.

---

## 4. Recommended Phased Implementation Plan (Baby Steps)

1. **P1 — Protocol schema + codegen (no behavior change)**
   - `nib/proto/nib/harness/v2/harness.proto`: add `supports_mid_turn_steer = 13`,
     `HostTurnFrame.steer_turn = 6`, `SteerTurnRequest`, `SteerTurnStatus`, `SteerTurnAck`, and
     `PluginTurnFrame.steer_turn_ack = 7`.
   - Regenerate Go/Python/TypeScript stubs. Update `docs/harness-plugin-contract.md`
     compatibility notes. Test: generated code compiles; all existing capabilities default
     `false`; wire-decode regression fixture with the pre-change descriptor asserts
     `Payload == nil`/`ErrNilHostFrame` (`nib/sdk/go/forwarder.go:323-325`).

2. **P2 — SDK forwarders (Go/Python/TypeScript)**
   - Expose steer callback/hooks and `SendSteerAck`; correlate `steer_id`; provide a tolerant
     unknown-payload path for *new* SDKs only (does not alter old binaries).
   - Tests in `nib/sdk/go`, `nib/sdk/python`, `nib/sdk/typescript`: ack round-trip, duplicate
     `steer_id` returns cached terminal ack, unknown payload safely ignored by new SDK, capability
     gate prevents frame on false.

3. **P3 — Codex plugin native steer (first real harness)**
   - Route `SteerTurnRequest` from the active `RunTurn` host-frame loop (`server.go:568-580`) to
     the existing `session.steerTurn` (`server.go:1754-1777`), preserving the compaction fence and
     `ExpectedTurnID`.
   - **Ack mapping:** pinned `rust-v0.174.0` (`scripts/build-bundle.go:34`) returns `turn/steer` RPC
     success after enqueueing (`turn_input.rs:1-6,855-860,1165-1175`; app-server
     `turn_processor.rs:1256-1257,1338`), and abort clears queued input (`tasks/mod.rs:719-725`,
     `input_queue.rs:444-463`). Emit `QUEUED` on RPC success — **never `APPLIED`**. Emit `APPLIED`
     only after correlated evidence tied to the queued input that it entered model context; if the
     pinned app-server protocol provides no such correlation, either keep
     `supports_mid_turn_steer=false` or rely on host `TurnResult` → `UNKNOWN` rather than reporting
     `APPLIED`. On known abort clearing queued input, emit terminal `FAILED`/`SUPPRESSED`. Change
     `steerTurn` (`server.go:1754-1775`) to return a distinct `SUPPRESSED` result for compaction
     (`ErrCallSuppressed`) instead of `nil`.
   - Fix/handle timeout-after-write in `internal/appserver/client.go:315-343`: because a timeout
     deletes the pending id without retracting the request, either retain the pending entry until a
     late response/turn end or surface `UNKNOWN` to the host and never report definite rejection.
     Add applied-before-timeout and turn-abort-after-queue-acceptance tests.
   - Reuse `server_test.go:1061-1091,1922-1964`; add frame-level tests using the production-test
     fake at `internal/server/fakecodex_test.go:364-369` (do **not** rely on
     `scripts/testdata/fakecodex`, which has no `turn/steer` handler). Extend the fake so
     `turn/steer` enqueues without pretending model delivery, plus an abort-before-consumption case
     asserting the plugin never emits `APPLIED` for unconsumed text.

4. **P4 — Host runtime + WorkerRunner steering bridge (capability gated)**
   - Add `SteerTurn` to the active harness runtime/stream manager with per-`(steer_id, role)` state
     machine from 2.3; bounded ack wait maps timeout-after-write to `UNKNOWN`; `QUEUED` ownership;
     late-ack reconciliation until `TurnResult`; turn-end/abort finalization; no auto-fallback on
     `UNKNOWN`.
   - Split GateController admission from delivery (3.4): reserve atomically before sending and arm
     `mustPauseForHuman`/`unrepliedHumanMessages` plus single `EventHumanInterjection` for worker
     roles only, preserving the QC `SuppressHumanBoardGate` exemption (`runner.go:747-757,1005`;
     `gates.go:105-107,1280-1287`); filter reserved IDs from drains; idempotent accounting by
     `(ID, role)` on fallback.
   - Add delivery hint plumbing: `EnqueueInterjectionReq.Delivery` (`node_types.go:916-930`) on the
     legacy RunActor/NodeActor route and `ConversationEntry.Delivery` + `nibBoardAppendInput.Delivery`
     (`nib/session/diary.go:616-635`, `internal/server/nib_node_projection.go:779-836`) +
     `executor.Decision.Delivery` (`nib/worker/executor/spi.go:141-150`) through
     `deliverNibBoardInterjection` (`internal/server/nib_task_decision.go:37-54`) and
     `retryNibBoardDelivery` (`internal/server/nib_board_delivery.go:75-146`); active-runner push
     for nib `handleEnqueueDecision`; explicit `delivery=hook` override; durable server board-row
     `DeliveryDisposition` (written `SENT` before `/enqueue_decision`) + worker
     `LocalNodeControlPlane.StatePath` (`types.go:433-440`) + fenced worker→server disposition
     report so `UNKNOWN` quarantine survives lease rotation and failover.
   - Tests: applied-before-timeout; queued-before-hook; timeout-after-write `UNKNOWN` no fallback;
     concurrent reserved steer + mutating PreToolUse (3.4); QC `Target=qc`/`Target=both` keeps
     worker mutations fenced while `sofa_qc_submit_verdict` stays callable; race-free dedup between
     steer ack and PreToolUse/turn-start drain; `Target=both` per-role ledger; epoch/generation
     stale fencing; pause-pending suppression; nib-backed REST→worker steer; retry with rotated
     lease after definite pre-send failure; accepted-before-response-loss on a replacement lease
     stays `UNKNOWN` with no resend or fallback; explicit hook override.

5. **P5 — Claude plugin streaming-steer spike + implementation**
   - Focused integration spike against pinned `claude-agent-sdk 0.2.190`: use `connect()` with a
     long-lived `AsyncIterable` (`client.py:106-124`) and call `query(async_iterable)`
     (`:290-326`; note the `async for` at `:319` awaits iteration, so a concurrent receive loop is
     required), proving a second user message during an active turn reaches the model without
     ending the turn and interleaves correctly with `PreToolUse`/`PostToolUse` hooks and
     `interrupt()` (`:328-332`, streaming-mode only).
   - If proven: refactor `sdk_backend.py` to maintain a streaming input queue and map
     `SteerTurnRequest` → enqueued user message, ack `APPLIED`/`QUEUED`/definite failure. If not
     proven: advertise capability `false` and use existing `interrupt()` (`sdk_backend.py:1781-1786`)
     + `reset_after_abort()` (`:1787-1796`) behind host fallback policy.

6. **P6 — Copilot plugin evaluation + fallback wiring**
   - Spike pinned `copilot-sdk/go v1.0.19`: test integrated `SendAndWait` lifecycle plus `Session.Send`
     (`session.go:465`) with `MessageOptions.Mode` default `"enqueue"` / immediate steering
     (`types.go:2691-2708`, `rpc/zrpc.go:26579-26586`, `SendRequest.Mode` `:15048-15051`; observe
     `QueuePendingItemsResult.InFlightSteeringCount` vs `SteeringMessages` `:14056-14074` and
     pending steering `:14141-14144`). Verify whether immediate mode actually interjects the active
     `SendAndWait` turn before acking; if supported, add `Send` to `sdkSession` (`sdk_iface.go:41-48`)
     and map steer frames. Otherwise advertise `false` and use existing `AbortTurn`/`ResumeSession`
     fallback (`server.go:753-854`); do not claim native steer from SDK docs alone.

7. **P7 — AGY plugin (split by backend; model-visible fallback only)**
   - **P7a ACP (`AgyACPBackend`)**: keep `supports_mid_turn_steer=false` (native steer absent).
     `hook_bridge._dispatch_pre_tool_use` (`hook_bridge.py:230-246`) currently discards the
     `additional_context` supplied at `acp_backend.py:936`, so an allowed PreToolUse cannot carry
     board text. Implement 3.7: do not consume pending board messages on allowed PreToolUse —
     deliver at turn start or host-tool boundary, or via denial feedback only when INLINE mode and
     ACP forwards `reason` (`hook_bridge.py:243-245`; visibility per `servicer.py:119-137`). If ACP
     client support allows returning context on allow, propagate and verify model visibility first;
     "document the limitation and still consume on allow" is NOT acceptable. Fix the host consume
     timing (`types.go:623-650`) so a role is marked delivered only after model-visible carriage.
     Validate the ACP cancel-and-resume fallback (`abort_turn` `session/cancel` at
     `acp_backend.py:1556`, next `run_turn` `session/prompt` at `:1570`). PostToolUse response
     remains discarded in `hook_bridge.py:206-227`, consistent with `supports_post_tool_context=False`
     (`servicer.py:137`).
   - **P7b SDK (`GoogleAntigravityBackend`/`GoogleAntigravitySession`)**: keep capability `false`.
     The SDK backend already installs `@ag_hooks.pre_tool_call_decide`
     (`backend.py:935-942,993-1036`, `LocalAgentConfig` at `:1527`) and puts allow-path text in
     `HookResult.message`; however pinned `google-antigravity 0.1.24`
     `connections/local/hook_router.py:204-218` serializes only `modified_args` on allow and
     `reason` on deny (`HookResult(allow=False, message=deny_reason)` at `backend.py:1016,1032`).
     Thus an allowed PreToolUse must not consume pending text; use turn start/host-tool, deny reason
     only in INLINE mode (`servicer.py:119-137`), or validated cancellation via
     `response.cancel()` (`backend.py:1361`) + fresh `Agent.chat` (`:1247-1262`, `:1261`). Do not
     reuse ACP `abort_turn`/`session/cancel`. Update `HybridBackend` docs/tests so `mode=auto` with
     `GEMINI_API_KEY`/`GOOGLE_API_KEY` selects SDK explicitly (`backend.py:1787-1802`).
   - **P7 acceptance (both modes):** allowed PreToolUse leaves message pending until turn-start or
     host-tool; denied tool delivers once only in INLINE mode and not in BLIND; cancel-and-resume
     behavior validated per backend; never mark a role consumed on ACP/SDK allow-hook paths.

8. **P8 — End-to-end, observability, and docs**
   - Cross-plugin integration tests (real plugin processes + fake/real harness binaries): urgent
     steer during active turn is applied once; non-urgent path unchanged; old plugin with capability
     `false` never receives field 6 and uses **model-visible fallback boundaries only** (turn
     start, host-tool result, inline denial feedback where advertised, validated cancel-and-resume)
     — never an allowed PreToolUse that cannot carry text (AGY ACP/SDK); old released Codex binary
     cancel behavior covered by the capability-gate test; nib-backed REST→worker retry with
     accepted-before-response-loss quarantine and hook override; `UNKNOWN` surfaced without
     duplicate fallback.
   - Emit `EventHumanInterjection` once with delivery mode/status metadata; surface
     `steer_turn_ack` status (including `delivery_unknown`) in node logs/API.
   - Update `docs/harness-plugin-contract.md`, `docs/architecture-contract.md`, and `nib/sdk`
     templates. If any TurnGate timing/event changes are made, update
     `nib/contracts/turngate/turn_gate_spec.go` and run `scripts/verify-tla.sh` (no `--force`) so
     `verification/tla/generated/proofs.lock.json` stays valid.

### 4.1 Risks / open questions

- **Claude streaming-input semantics**: `query(AsyncIterable)` is documented (`client.py:290-326`)
  and awaits iteration at `:319`; mid-turn interleaving with hooks/`can_use_tool` and a long-lived
  iterable with a concurrent receive loop must be proven against `0.2.190` before advertising.
- **Copilot immediate lifecycle**: `SendModeImmediate` and `MessageOptions.Mode` are experimental
  (`rpc/zrpc.go:26579-26586`, `types.go:2691-2708`); an integrated `SendAndWait` + immediate `Send`
  spike is required.
- **AGY split / model-visible fallback**: ACP PreToolUse `additional_context` is dropped by the
  Python bridge (`hook_bridge.py:230-246`); the SDK backend installs its own hook
  (`backend.py:935-942,993-1036`) but pinned `google-antigravity 0.1.24`
  `connections/local/hook_router.py:204-218` serializes only `modified_args` on allow, so
  allow-path `HookResult.message` is not model-visible either; deny reason visibility depends on
  `DENY_FEEDBACK_MODE_INLINE`/`BLIND` (`servicer.py:119-137`). The host currently marks a role
  consumed before the hook response (`types.go:623-650`), so allowed PreToolUse must keep pending
  text for turn-start/host-tool/cancel-resume. Never claim ACP cancel-and-resume or allowed
  PreToolUse context as generic AGY support.
- **Codex acknowledgement**: pinned `rust-v0.174.0` `turn/steer` RPC success only enqueues
  (`turn_input.rs:1-6,855-860,1165-1175`; `turn_processor.rs:1256-1257,1338`); abort clears pending
  queued input (`tasks/mod.rs:719-725`, `input_queue.rs:444-463`). Codex must ack `QUEUED` on RPC
  success, never `APPLIED` without correlated model-context evidence; `steerTurn` must distinguish
  `ErrCallSuppressed` from success (`server.go:1754-1775`).
- **Nib failover ownership**: `Delivery` persistence alone does not survive a replacement lease;
  `worker_cmd.go:678-685` / `sofa_worker_executor.go:2126-2136` create an attempt-local
  `LocalNodeControlPlane` without `StatePath`, and `nib_board_delivery.go:75-146` resends the same
  entry. A durable server board-row `DeliveryDisposition` plus fenced worker report and worker
  durable state are mandatory to keep `UNKNOWN` quarantine across failover.
- **Duplicate/timeout delivery**: Codex `CallLocked` (`client.go:315-343`) does not retract a
  written request on timeout. Host must use `UNKNOWN` quarantine, never timeout-triggered hook
  fallback; at-most-once automatic application is the honest guarantee.
- **Pause/compaction**: native steer must respect `sofa_pause` (`gates.go:1530-1536`) and Codex
  compaction (`server.go:1754-1777`).
- **TurnGate formal lock**: no event-alphabet change is expected; re-run TLC only on affected specs
  and update the lock without `--force`.

---

## Open Design Notes from QC Round 3 (To Resolve Before Implementation)

The following four protocol-edge notes were identified during QC Round 3 and MUST be resolved in the implementation spec prior to coding:

1. **Separate steer-pending reservation accounting from replied-message counters (`QC-013`)**: Do not increment the existing `sofa_post_message` reply counter while a steer is still reserved/undelivered, so an unrelated `sofa_post_message` cannot clear the completion gate for an unseen steer.
2. **Durable fallback ownership across nib lease rotation (`QC-014`)**: When a native steer receives a definite rejection (`REJECTED`/`UNSUPPORTED`), record fallback delivery ownership durably in the board/task ledger before releasing fallback to a worker attempt, preventing duplicate delivery across lease rotation.
3. **Preserve `WaitForConfirmation` admission on AGY fallback (`QC-015`)**: Even when skipping AGY `PreToolUse` text draining (because ACP `PreToolUse` context is not model-visible), still arm the worker confirmation admission gate so no mutation can proceed before confirmation.
4. **Filter quarantined steers in legacy bootstrap timeline replay (`QC-016`)**: Apply the same quarantine filter in the legacy bootstrap timeline renderer so an unresolved/quarantined steer cannot be re-injected outside `GateController` drains.
