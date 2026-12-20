# nib AgentHarness Plugin Contract (`nib.harness.v2`)

Authoritative guide for building, verifying, and publishing `nib` AgentHarness plugins.
The wire protocol is defined by `nib/proto/nib/harness/v2/harness.proto`
(`package nib.harness.v2`) and has **zero** dependency on `sofa`. Any host and any plugin
repository (Go, Python, TypeScript, …) implement the same contract.

## 1. Architecture

The host owns sequencing, quota, read-only enforcement, and durability. The plugin is a
**stateless forwarder**: it translates its underlying agent CLI/SDK into the
`nib.harness.v2` RPCs and forwards raw observations. The host feeds those into
`nib/session/gen/turngate`, a pure state machine generated from
`nib/contracts/turngate/turn_gate_spec.go` and machine-checked by TLC
(`verification/tla/generated/TurnGate.tla`, cached in
`verification/tla/generated/proofs.lock.json`). A plugin following the three iron laws
inherits those formally verified timing guarantees for free.

## 2. Community plugin author: three iron laws

1. **No hidden bookkeeping, caching, or local allow/deny.** Never keep an in-flight tool
   ledger, dual-observer cache, or local `read_only` blacklist in the plugin. Report every
   observation from every channel (`HOOK`, `STREAM`, `PERMISSION`) verbatim with its channel
   label. The host `TurnGate` is the single brain; the plugin never decides.
2. **Never fabricate IDs or hardcode host names.** Pass the underlying native
   `tool_call_id` exactly as received; when none exists pass `""` (never invent
   `hook-tc-*` IDs). Send sanitized `arguments_json` consistently from both hooks and the
   event stream. Read `OpenSessionRequest.host_tool_namespace` (default `"nib_host"`) to
   bridge host tools as `mcp__<namespace>__<tool>` — never hardcode `"mcp__sofa__"`,
   `[mcp_servers.sofa]`, or sofa tool-name lists. Depend only on `nib/sdk/*` /
   `nib-harness-sdk`; never depend on the `sofa` module.
3. **One ordered pipe per source and an honest `FlushRequest` → `FlushAck`.** Messages read
   from one source (for example one stdout pipe) must be forwarded in order through a
   single SDK `PipeChannel` / `AsyncPipeQueue`; never spawn a goroutine/task per line. On
   `FlushRequest{flush_id}` drain every pipe (run a stdout round-trip barrier first for a
   persistent CLI subprocess), then reply `FlushAck{flush_id}` with the same ID.

## 3. Wire protocol (`nib.harness.v2`)

Transport: `hashicorp/go-plugin` gRPC with mandatory **AutoMTLS (RSA-4096)**. Handshake:
`MagicCookieKey = "NIB_HARNESS_PLUGIN"`, `MagicCookieValue = "nib-harness-v2"`,
`ProtocolVersion = 2`, plugin map key `"agent_harness"`. The gRPC health service `"plugin"`
must report serving. Plugins must scrub `NIB_HARNESS_PLUGIN` and all `PLUGIN_*` environment
variables after handshake and redirect stdout to stderr so child processes never inherit
handshake state.

Seven RPCs:

| RPC | Purpose |
| :--- | :--- |
| `GetCapabilities` | Harness name/version, `protocol_version = 2`, provider types, feature flags, declarative `BuiltinToolSpec` manifest. |
| `OpenSession` | Create or resume (`resume_session_id`) a session; accept `host_tool_namespace` and `host_tools`; reject unsupported `fork_from_session_id` with `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (HTTP 422). |
| `RunTurn` | Bidirectional stream: `HostTurnFrame` in, `PluginTurnFrame` out (at most one active turn per session). |
| `AbortTurn` | Out-of-band immediate abort of the active turn (watchdog / pause). |
| `ResumeSession` | Reconnect a resumed session after abort and in-flight drain. |
| `ReadMCPResource` | Read a declared resource from an attached MCP server. |
| `CloseSession` | Release all session resources cleanly. |

Key messages:

- `BuiltinToolSpec{name, category, path_arg_keys, expects_stream_start}`: every builtin tool
  declares a concrete `ToolCategory` (`READ`, `WRITE`, `EXEC`, `META`). Set
  `expects_stream_start = true` only when the underlying serial stream reliably emits both
  `TOOL_EXECUTION_START` and main-session `MODEL_STEP_STARTED`.
- `HostToolSpec{name, description, parameters_json_schema, requires_non_host_drain}`: host
  tools are exposed as `mcp__<host_tool_namespace>__<tool>`; `requires_non_host_drain`
  marks terminal/checkpoint/pause/decision tools that wait for in-flight non-host tools.
- `PreToolUseRequest` and `PostToolUseRequest` share `hook_call_id` (RPC routing only),
  native `tool_call_id` (verbatim, `""` if absent), tool name, sanitized `arguments_json`,
  `command_preview`, `channel` (`HOOK`/`STREAM`/`PERMISSION`), and `subagent_id`.
  `PreToolUseRequest` carries `tool_category`; `PostToolUseRequest` carries `succeeded`,
  `exit_code`, and `has_exit_code` (its `arguments_json` is already the sanitized form).
- `SessionEventKind` includes `MODEL_STEP_STARTED`, emitted only for the root/main session
  at step start (never for subagents, usage events, or step end).
- `HostTurnFrame` / `PluginTurnFrame` multiplex events, hook observations, host-tool
  invocations, turn results, and `FlushRequest` / `FlushAck`.
- Errors use structured `ErrorDetail{category, http_status_code, message}` with standard
  `ErrorCategory` values; never rely on free-form string matching.

## 4. SDK templates (`nib/sdk/*`)

Three SDKs are the supported foundations. They have independent manifests (standalone Go
`go.mod`, Python wheel `nib-harness-sdk`, TypeScript package `@nib/harness-sdk`) and never
import `sofa`. Each template below is a runnable minimal v2 forwarder: it implements the
lifecycle RPCs, rejects unsupported forks with structured `UNSUPPORTED_CAPABILITY` (422),
consumes duplex `RunTurn` frames, and flushes registered pipes before echoing `FlushAck`.
Copying and building a template passes `nib harness verify --skip-llm-chaos`; wiring your real
model CLI/SDK into the turn handler is required for phase-2 mock-LLM chaos checks.

### 4.1 Go (`nib/sdk/go`)

`go.mod` requires `github.com/lonegunmanb/nib/sdk/go` (never `sofa`). `sdk.Serve` performs
the AutoMTLS handshake and serves gRPC; use `sdk.CapabilitiesBuilder`,
`sdk.NewTurnForwarder`, `sdk.NewPipeChannel`, and `sdk.RegisterFramePipe`.

This template is a runnable minimal v2 forwarder: it declares capabilities, rejects
unsupported forks with `UNSUPPORTED_CAPABILITY` (HTTP 422), implements every lifecycle RPC,
consumes the inbound `RunTurn` stream, and drains a registered ordered pipe before echoing
`FlushAck`. It echoes the prompt, so phase-1 static audit passes with `--skip-llm-chaos`;
replace the `StartTurn` body with your CLI/SDK translation and provider wiring to exercise
phase-2 mock-LLM chaos.

```go
package main

import (
	"context"
	"fmt"
	"io"
	"time"

	sdk "github.com/lonegunmanb/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
)

type harness struct{ harnessv2.UnimplementedAgentHarnessServer }

func (h *harness) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return sdk.CapabilitiesBuilder{
		HarnessName: "my-harness", HarnessVersion: "0.1.0",
		SupportedProviderTypes: []string{"openai"},
		BuiltinTools: []*harnessv2.BuiltinToolSpec{{
			Name: "read_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ,
			PathArgKeys: []string{"path"},
		}},
	}.Build()
}

func (h *harness) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	if req.GetForkFromSessionId() != "" {
		return &harnessv2.OpenSessionResponse{Error: &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 422,
			Message:        "my-harness does not support session fork",
		}}, nil
	}
	return &harnessv2.OpenSessionResponse{
		SessionId: req.GetSessionId(),
		Resumed:   req.GetResumeSessionId() != "",
	}, nil
}

func (h *harness) RunTurn(stream harnessv2.AgentHarness_RunTurnServer) error {
	fwd := sdk.NewTurnForwarder(stream)
	defer fwd.Close()

	frames := sdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()
	if err := fwd.RegisterFramePipe(frames); err != nil {
		return err
	}

	for {
		frame, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if start := frame.GetStartTurn(); start != nil {
			event := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: &harnessv2.SessionEvent{
				EventId:           fmt.Sprintf("model-step-%s", start.GetTurnId()),
				TimestampUnixNano: time.Now().UnixNano(),
				Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED,
			}}}
			result := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_TurnResult{TurnResult: &harnessv2.TurnResult{
				TurnId:       start.GetTurnId(),
				FinalContent: start.GetPrompt(),
			}}}
			if err := frames.Push(event); err != nil {
				return err
			}
			if err := frames.Push(result); err != nil {
				return err
			}
			continue
		}
		if err := fwd.HandleHostFrame(stream.Context(), frame); err != nil {
			return err
		}
	}
}

func (h *harness) AbortTurn(context.Context, *harnessv2.AbortTurnRequest) (*harnessv2.AbortTurnResponse, error) {
	return &harnessv2.AbortTurnResponse{}, nil
}

func (h *harness) ResumeSession(context.Context, *harnessv2.ResumeSessionRequest) (*harnessv2.ResumeSessionResponse, error) {
	return &harnessv2.ResumeSessionResponse{}, nil
}

func (h *harness) ReadMCPResource(context.Context, *harnessv2.ReadMCPResourceRequest) (*harnessv2.ReadMCPResourceResponse, error) {
	return &harnessv2.ReadMCPResourceResponse{Error: &harnessv2.ErrorDetail{
		Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
		HttpStatusCode: 422,
		Message:        "my-harness declares no MCP resources",
	}}, nil
}

func (h *harness) CloseSession(context.Context, *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	return &harnessv2.CloseSessionResponse{}, nil
}

func main() { sdk.Serve(&harness{}) }
```

### 4.2 Python (`nib-harness-sdk`)

Depend on the standalone wheel `nib-harness-sdk`; use `prepare_handshake`,
`scrub_plugin_env`, `start_grpc_server`, `BaseHarnessServicer`, `build_capabilities`,
`BuiltinTool`, `HostToolNamespace`, `AsyncTurnForwarder`, and `AsyncPipeQueue`.

This template is the runnable minimal v2 protocol forwarder for Python: it rejects unsupported
forks with `UNSUPPORTED_CAPABILITY` (HTTP 422), implements every lifecycle RPC, consumes
`HostTurnFrame`s (including `FlushRequest`), and drains a registered `AsyncPipeQueue` before
sending `FlushAck`. It echoes the prompt; wire your CLI/SDK and provider translation into
`on_start_turn` for phase-2 chaos scenarios.

```python
import asyncio

from nib_harness_sdk import (
    AsyncTurnForwarder,
    BaseHarnessServicer,
    BuiltinTool,
    HostToolNamespace,
    build_capabilities,
    configure_stderr_logging,
    harness_pb2,
    make_session_event,
    prepare_handshake,
    scrub_plugin_env,
    start_grpc_server,
)


class MyHarness(BaseHarnessServicer):
    def __init__(self) -> None:
        super().__init__(build_capabilities(
            harness_name="my-harness",
            harness_version="0.1.0",
            supported_provider_types=["openai"],
            builtin_tools=[BuiltinTool("read_file", "READ", path_arg_keys=("path",))],
        ))
        self._namespaces: dict[str, HostToolNamespace] = {}

    async def OpenSession(self, request, context):
        if request.fork_from_session_id:
            return harness_pb2.OpenSessionResponse(
                error=harness_pb2.ErrorDetail(
                    category=harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
                    http_status_code=422,
                    message="my-harness does not support session fork",
                )
            )
        session_id = request.session_id or request.resume_session_id
        self._namespaces[session_id] = HostToolNamespace(request.host_tool_namespace)
        return harness_pb2.OpenSessionResponse(
            session_id=session_id,
            resumed=bool(request.resume_session_id),
        )

    async def RunTurn(self, request_iterator, context):
        forwarder: AsyncTurnForwarder

        async def on_start_turn(start: harness_pb2.StartTurnRequest) -> None:
            namespace = self._namespaces.get(start.session_id, HostToolNamespace(""))
            forwarder.host_tool_namespace = namespace.namespace
            await frames.push(harness_pb2.PluginTurnFrame(
                event=make_session_event(
                    kind=harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED,
                )
            ))
            await frames.push(harness_pb2.PluginTurnFrame(
                turn_result=harness_pb2.TurnResult(
                    turn_id=start.turn_id,
                    final_content=start.prompt,
                )
            ))

        forwarder = AsyncTurnForwarder(on_start_turn=on_start_turn)
        frames = forwarder.create_pipe_queue(name="turn-frames")
        try:
            async for frame in forwarder.run_turn_stream(request_iterator):
                yield frame
        finally:
            await forwarder.close()

    async def AbortTurn(self, request, context):
        return harness_pb2.AbortTurnResponse()

    async def ResumeSession(self, request, context):
        return harness_pb2.ResumeSessionResponse()

    async def ReadMCPResource(self, request, context):
        return harness_pb2.ReadMCPResourceResponse(
            error=harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
                http_status_code=422,
                message="my-harness declares no MCP resources",
            )
        )

    async def CloseSession(self, request, context):
        self._namespaces.pop(request.session_id, None)
        return harness_pb2.CloseSessionResponse()


async def main() -> None:
    configure_stderr_logging()
    prepared = prepare_handshake()
    scrub_plugin_env()
    server, _, _ = await start_grpc_server(servicer=MyHarness(), prepared=prepared)
    await server.wait_for_termination()


if __name__ == "__main__":
    asyncio.run(main())
```

### 4.3 TypeScript (`@nib/harness-sdk`)

Depend only on `@nib/harness-sdk`. Use `buildCapabilities`, `ToolCategory`, `serve`,
`TurnForwarder`, and `normalizeHostToolNamespace` (plus `isHostTool` / `qualifyHostToolName`
when translating host-tool calls).

This template is the runnable minimal v2 protocol forwarder for TypeScript: it rejects
unsupported forks with `UNSUPPORTED_CAPABILITY` (HTTP 422), implements every lifecycle RPC,
consumes the duplex `RunTurn` host frames, and drains pending writes before echoing
`FlushAck`. It echoes the prompt; replace `onStartTurn` with your CLI/SDK and provider
translation to handle phase-2 chaos.

```ts
import {
  type AgentHarnessImplementation,
  buildCapabilities,
  type ForwarderFrame,
  normalizeHostToolNamespace,
  serve,
  ToolCategory,
  TurnAbortedError,
  TurnForwarder,
} from "@nib/harness-sdk";

function str(value: unknown): string {
  return typeof value === "string" ? value : "";
}

const sessionNamespaces = new Map<string, string>();

const impl: AgentHarnessImplementation = {
  GetCapabilities() {
    return buildCapabilities({
      harnessName: "my-harness",
      harnessVersion: "0.1.0",
      supportedProviderTypes: ["openai"],
      builtinTools: [{ name: "read_file", category: ToolCategory.Read, pathArgKeys: ["path"] }],
    });
  },

  OpenSession(request: Record<string, unknown>) {
    if (str(request.forkFromSessionId) !== "") {
      return {
        sessionId: "",
        resumed: false,
        error: { category: 8, httpStatusCode: 422, message: "my-harness does not support session fork" },
      };
    }
    const sessionId = str(request.sessionId) || str(request.resumeSessionId);
    sessionNamespaces.set(sessionId, normalizeHostToolNamespace(str(request.hostToolNamespace)));
    return { sessionId, resumed: str(request.resumeSessionId) !== "" };
  },

  RunTurn(call: unknown): void {
    const stream = call as {
      write: (frame: ForwarderFrame) => void;
      end?: () => void;
      on: (event: string, listener: (...args: unknown[]) => void) => void;
      writableEnded?: boolean;
      destroyed?: boolean;
    };
    let streamFinished = false;
    let sawHostData = false;
    let turnActive = false;
    const forwarder = new TurnForwarder({
      writer: (frame) => {
        if (!stream.writableEnded && !stream.destroyed) {
          stream.write(frame);
        }
      },
      onError: (err) => {
        if (!(err instanceof TurnAbortedError)) {
          console.error(err instanceof Error ? err.message : String(err));
        }
      },
    });
    const closeForwarderAndEnd = () => {
      if (streamFinished) {
        return;
      }
      streamFinished = true;
      void forwarder.close().catch(() => undefined).then(() => {
        if (!stream.writableEnded && !stream.destroyed) {
          stream.end?.();
        }
      });
    };
    forwarder.setStartTurnHandler(async (start) => {
      const turnId = str(start.turnId);
      turnActive = true;
      try {
        forwarder.setHostToolNamespace(sessionNamespaces.get(str(start.sessionId)));
        await forwarder.emitModelStepStarted();
        await forwarder.finishTurn({ turnId, finalContent: str(start.prompt) });
      } finally {
        turnActive = false;
      }
      await forwarder.drain().catch(() => undefined);
      closeForwarderAndEnd();
    });
    stream.on("data", (frame: unknown) => {
      sawHostData = true;
      void forwarder.handleHostFrame(frame as Record<string, unknown>).catch((err) => {
        if (!(err instanceof TurnAbortedError)) {
          console.error(err instanceof Error ? err.message : String(err));
        }
      });
    });
    stream.on("end", () => {
      if (!sawHostData && !turnActive) {
        closeForwarderAndEnd();
      }
    });
    stream.on("cancelled", () => {
      forwarder.abortPending(new TurnAbortedError());
      void forwarder.close().catch(() => undefined);
    });
    stream.on("error", () => {
      forwarder.abortPending(new TurnAbortedError());
      void forwarder.close().catch(() => undefined);
    });
  },

  AbortTurn() { return {}; },
  ResumeSession() { return {}; },
  CloseSession(request: Record<string, unknown>) {
    sessionNamespaces.delete(str(request.sessionId));
    return {};
  },
  ReadMCPResource() {
    return {
      contents: [],
      error: { category: 8, httpStatusCode: 422, message: "my-harness declares no MCP resources" },
    };
  },
};

serve(impl).catch((err) => {
  console.error(err);
  process.exit(1);
});
```

Reference implementation: `nib/sdk/typescript/examples/echo-harness.ts`, built to
`nib/sdk/typescript/bin/nib-harness-echo` with POSIX and Windows `.cmd` launchers.

## 5. Verify locally: `nib harness verify`

```bash
go run ./cmd/nib harness verify /path/to/your-plugin
# same command from the sofa CLI:
go run ./cmd/sofa plugin verify /path/to/your-plugin
```

Flags: `--provider-type openai|anthropic` (default `openai`),
`--wire-api chat_completions|responses|messages`, `--skip-llm-chaos` (static audit only),
`--json` (machine-readable result).

- **Phase 1 — static audit:** launches through `go-plugin`, validates handshake,
  `GetCapabilities` (`protocol_version = 2`, non-empty/unique/categorized `builtin_tools`),
  unsupported-fork rejection, `OpenSession`, `FlushRequest`/`FlushAck` matching,
  `CloseSession`, and clean exit.
- **Phase 2 — mock-LLM chaos scenarios:** `dual_readonly_batch`,
  `failed_then_barrier_flush`, `readonly_escalation`, and `slow_tool_abort`, covering
  concurrent anonymous hooks, pre-check failure with barrier flush, read-only escalation
  denies, and abort with orphan-process cleanup.

Exit code `0` only when both phases pass, `1` otherwise. The echo templates in section 4
pass phase 1 with `--skip-llm-chaos`; they are protocol skeletons, so phase 2 requires
replacing the echo turn body with your real model CLI/SDK and provider wiring. Build your plugin offline first
(`GOPROXY=off`, `UV_OFFLINE=1`, `npm ci --offline`); verify itself starts a local mock LLM
server and never downloads dependencies. When a minimal container lacks a toolchain or
prebuilt bundle, tests must report an explicit skip naming the missing asset instead of
silently passing.

## 6. Standalone repository & release standards

- **Module independence:** Go plugin `go.mod` requires only
  `github.com/lonegunmanb/nib/sdk/go` plus your own SDK deps — never
  `github.com/lonegunmanb/sofa`. Python depends on `nib-harness-sdk`; TypeScript on
  `@nib/harness-sdk`.
- **Protocol version:** declare `protocol_version = 2` and target `nib.harness.v2`; v1 is
  removed (`[NIB003]`).
- **Layout:** build to `<plugin_dir>/<plugin-name>/<os>_<arch>/` containing the executable
  launcher (`0755`, no symlinks) and any bundled runtime payload (for example
  `bin/<cli>`). On Windows also ship a `.cmd` wrapper next to the launcher.
- **Distribution:** semantic versioning; per-OS/arch archives with SHA-256 checksums (and
  optional build attestations). Hosts install from a local plugin directory or via
  tflint-style `source` + `version` release lookup.
- **Pre-release checks:** run `nib harness verify` on every target bundle and keep
  `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression` green.

## 7. Repository boundary rules

- `nib/**` (including tests) must never import `sofa/internal/...`, `sofa/cmd/...`,
  `sofa/tools/...`, HCL/DAG libraries (`[NIB001]`/`[NIB002]`), or any non-`nib` `sofa`
  package such as `sofa/pkg/...` (`[NIB003]`), enforced by
  `go run ./cmd/nibboundary ./nib/...`.
- Official plugins (`plugins/sofa-harness-{codex,claude,copilot,agy}`) are independent
  modules/packages with zero `sofa` coupling, verified by
  `nib/harness/verify/all_plugins_verify_test.go`.
- Formal `TurnGate` verification uses `bash scripts/verify-tla.sh` in incremental
  `--check-lock` mode via `proofs.lock.json`; never pass `--force` by default.
