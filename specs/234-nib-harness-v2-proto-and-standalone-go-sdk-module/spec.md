# Spec: 234 — nib Harness v2 proto and standalone Go SDK module

## Overview

Define the Nib Harness v2 protobuf contract (`nib/proto/nib/harness/v2/harness.proto`) and a standalone Go SDK module (`nib/sdk/go`) that lets external harness plugins serve the v2 `AgentHarness` gRPC service over `hashicorp/go-plugin` with RSA-4096 mTLS and container-compatible TCP handshakes. The module has zero dependency on `sofa`, Dapr, HCL, or cty.

## Requirements

- R1: `nib/proto/nib/harness/v2/harness.proto` defines package `nib.harness.v2`, `go_package = "github.com/lonegunmanb/nib/sdk/go/harnessv2;harnessv2"`, extending the v1 harness contract with stateless plugin/verified-turn gate fields:
  - `ToolCategory` enum (`META = 4`)
  - `BuiltinToolSpec`
  - `GetCapabilitiesResponse.builtin_tools = 12`
  - `OpenSessionRequest.host_tool_namespace = 23`
  - `HostToolSpec.requires_non_host_drain = 4`
  - `ObservationChannel` enum
  - `PreToolUseRequest` fields `channel = 7`, `subagent_id = 8`
  - `PostToolUseRequest` fields `channel = 9`, `subagent_id = 10`, `arguments_json = 11`
  - `SessionEventKind.MODEL_STEP_STARTED = 18`
  - `HostTurnFrame.flush_request = 5` + `FlushRequest{flush_id = 1}`
  - `PluginTurnFrame.flush_ack = 6` + `FlushAck{flush_id = 1}`
- R2: Generated Go stubs live in `nib/sdk/go/harnessv2` (package `harnessv2`).
- R3: `nib/sdk/go/go.mod` declares module `github.com/lonegunmanb/nib/sdk/go`, `go 1.27.3`, and requires only `google.golang.org/grpc`, `google.golang.org/protobuf`, `github.com/hashicorp/go-plugin`, `github.com/hashicorp/go-hclog`. Zero dependency on `github.com/lonegunmanb/sofa`, `dapr`, `hashicorp/hcl`, or `zclconf/go-cty`.
- R4: `nib/sdk/go/plugin.go` exports `Serve(impl harnessv2.AgentHarnessServer)` that:
  - Uses magic cookie key `NIB_HARNESS_PLUGIN`, value `nib-harness-v2`, protocol version `2`.
  - Generates an RSA-4096 server certificate and trusts the client cert from `PLUGIN_CLIENT_CERT` in TLS 1.3 with `RequireAndVerifyClientCert`.
  - Listens on a Unix socket in `PLUGIN_UNIX_SOCKET_DIR` (or temp dir) by default, and on container TCP (`0.0.0.0:<port>`) when `PLUGIN_UNIX_SOCKET_DIR` is absent and min/max port env vars are equal.
  - Emits the go-plugin handshake line `1|2|network|addr|grpc|<RawStdEncoding DER cert>` on stdout, then redirects stdout to stderr and scrubs plugin env (`PLUGIN_*` and cookie).
  - Registers `grpc.health.v1.Health` (`/plugin/''` SERVING), gRPC reflection, `plugin.GRPCController` (`/plugin.GRPCController/Shutdown`), and `harnessv2.AgentHarnessServer`.
  - Shuts down gracefully on signals and controller shutdown.
- R5: Root `go.mod` requires `github.com/lonegunmanb/nib/sdk/go v0.0.0` with `replace => ./nib/sdk/go`.
- R6: `scripts/check-go-quality.go` includes the `nib/sdk/go` submodule in gofmt/vet/golangci-lint/test checks and incremental trigger selection.

## Non-Goals

- No `sofa` runtime wiring changes to use the v2 SDK.
- No changes to the existing v1 `proto/sofa/harness/v1/harness.proto` or its generated stubs.
- No new Actor/TLA+ models.

## Scope Amendment

Six pre-existing baseline gate repairs outside blueprint §2's file list are explicitly authorized by `SCOPE_AMENDMENT.md` in this directory (`QC-003`): gofmt-only changes in `nib/actor/gen/task/actor.go` and `nib/session/watchdog_issue129_test.go`, stale `//nolint:nilerr` cleanup in `nib/actor/relay/bus.go`, wrapper setup handling in `internal/git/branch_delete_test.go`, asynchronous `session_closed` waiting in `nib/worker/sidecar_qc_round2_test.go`, and prior-slice baseline refresh in `tests/arch/testdata/nib_dependency_snapshot.json`. They are behavior-neutral with respect to the v2 proto/SDK and are required only so the mandatory full quality gate can pass on the frozen baseline.

## Acceptance Criteria

- Generated v2 stubs compile inside the standalone module.
- `go list -m all` in `nib/sdk/go` contains none of `sofa`, `dapr`, `hcl`, `cty`.
- Integration-style tests prove real `go-plugin.NewClient` AutoMTLS handshakes work over both Unix socket and container TCP modes, including RSA-4096 cert checks, env scrubbing, and negative/failure cases.
- The Unix socket integration path exercises an explicit `PLUGIN_UNIX_SOCKET_DIR`, asserts the negotiated `unix` address, and passes real go-plugin clients at the stock go-plugin path-limit boundaries for a 76-byte `TMPDIR` and a directory sized to fill Linux/macOS `sockaddr_un` (90 bytes on Linux).
- Root `go test`, `golangci-lint`, `nibboundary`, and `scripts/check-go-quality.go` pass for touched packages.
