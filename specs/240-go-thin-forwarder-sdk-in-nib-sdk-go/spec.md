# Slice 240 — Go Thin Forwarder SDK in `nib/sdk/go`

## Goal

Provide the standalone, transport-only Go SDK primitives that plugin authors use to
implement `nib.harness.v2.AgentHarness` plugins, with zero `sofa` / Dapr coupling and
zero in-flight tool gating or caching logic.

## Deliverables

- `nib/sdk/go/manifest.go`
  - `CapabilitiesBuilder` locking `GetCapabilitiesResponse.protocol_version = 2` and
    running a startup self-check on `BuiltinToolSpec` entries (non-empty list, non-empty
    unique names, no `TOOL_CATEGORY_UNSPECIFIED`).
  - `HostToolNamespace` resolving `OpenSessionRequest.host_tool_namespace` (default
    `nib_host`, never `"sofa"`), generating/stripping `mcp__<ns>__<tool>`, and
    anti-double-interception checks.
- `nib/sdk/go/pipe_queue.go`
  - Generic single-source FIFO `PipeChannel[T]`.
  - `PreFlushHook` type.
  - Cross-multi-pipe `DrainBarrier` guaranteeing
    `PreFlushHook -> drain all PipeChannel backlog -> FlushAck` strictly causal order.
- `nib/sdk/go/forwarder.go`
  - `TurnForwarder` with a single-write-lock send path, RPC-frame correlation routing
    (`hook_call_id` generated only for RPC frames; underlying `tool_call_id` preserved
    verbatim, including `""`, never fabricated), `ObservePreTool`, `ObservePostTool`,
    `InvokeHostTool`, `EmitEvent`, `EmitModelStepStarted`, `FinishTurn`, host frame
    dispatch, and automatic `FlushRequest -> FlushAck` orchestration.
- `nib/sdk/go/forwarder_test.go`
  - Causal flush-order regression with slow `PreFlushHook` plus extra enqueue during hook.
  - Empty `tool_call_id` passthrough and hook correlation.
  - Namespace, capabilities validation, pipe FIFO/barrier, negative/idempotency cases.

## Constraints

- `nib/sdk/go` is its own Go module (`github.com/lonegunmanb/nib/sdk/go`) importing only
  `harnessv2` and the standard library/protobuf deps; `go list -m all` must contain no
  `sofa` or `dapr` module.
- No hardcoded `"mcp__sofa__"` / `"sofa"` namespace literals; default is `"nib_host"`.
- No in-flight tool ledger, dual-observer cache, or local `read_only` blacklist.
- Every production function obeys `funlen <= 80` and `gocognit <= 30`.
