# 243 — `nib/harness/verify` Phase-1 Static Protocol Auditor & Local Dual-Protocol Mock LLM SSE Server

## Goal

Build the foundational engine for black-box third-party `nib.harness.v2` plugin verification in
`nib/harness/verify`:

1. A phase-1 static protocol/lifecycle auditor (`static_audit.go`, `report.go`) that launches the
   plugin under test through the real v2 AutoMTLS gRPC go-plugin path, validates capabilities,
   tool manifest, fork capability error code, idle `FlushRequest -> FlushAck` behavior, and clean
   shutdown/exit with zero leaked child processes.
2. A local `127.0.0.1:0` scripted mock LLM SSE server (`mock_llm_server.go`) implementing both the
   OpenAI Responses/Chat Completions SSE protocol and the Anthropic Messages SSE protocol, with
   deterministic per-step scripted tool calls, concurrent multi-tool batches, streaming
   reasoning/text, and request capture for assertions.

No CLI command and no chaos scenarios are added in this slice (reserved for 244).

## Deliverables

- `nib/harness/verify/report.go`
  - `Report`, `CheckResult`, failure codes and remediation hints, text and JSON formatters.
- `nib/harness/verify/static_audit.go`
  - Cross-platform executable path resolution (including relative paths and Windows `.cmd`
    launchers), preserving the caller PATH/base environment, clean-exit detection, and the
    phase-1 checks.
- `nib/harness/verify/mock_llm_server.go`
  - Local dual-protocol SSE mock LLM server with scripted step responses and request recording.
- `nib/harness/verify/static_audit_test.go`
  - Compliant stub via `nib/sdk/go` and negative stubs covering every required failure code.
- `nib/harness/verify/mock_llm_server_test.go`
  - Wire-level SSE compatibility tests for all three endpoints, including concurrent multi-tool
    batches and multi-step continuation.

## Constraints

- No imports of `sofa/internal/...`, `sofa/cmd/...`, `sofa/tools/...`, HCL/DAG libraries, or
  external paid SDKs. The mock LLM server uses only the Go standard library; the static auditor
  reuses the existing go-plugin/gRPC dependencies already required by `nib/harness/runtime`.
- All production functions satisfy `funlen <= 80` and `gocognit <= 30`.
- Tests must not leave child processes behind (timeout cleanup must force-kill and reap).
- Stage 14 iron rules apply verbatim.
