# Feature Specification: Distributed `sofa server` / `sofa worker` Dapr Environment Propagation

**Feature Branch**: `issue-14-distributed-dapr-env-propagation`
**Created**: 2026-12-04
**Status**: Implemented
**Issue**: GitHub Issue #14

## Problem Statement

`internal/cli/server_cmd.go` resolves the external Dapr sidecar gRPC port for distributed mode
(`--dapr-grpc-port`, falling back to `DAPR_GRPC_PORT`) and passes it explicitly to
`connectExternalDaprClient`. The dev path additionally calls
`setProcessEnv(map[string]string{"DAPR_GRPC_PORT": ..., "DAPR_API_TOKEN": ...})` before
`srv.StartInternal(ctx)`, because `dapr/go-sdk`'s Actor runtime internally calls the
**no-argument** `dapr.NewClient()` when it activates an Actor container. That helper reads
`DAPR_GRPC_PORT` / `DAPR_API_TOKEN` from the process environment and otherwise blocks dialing
`127.0.0.1:50001` for the client timeout on every Actor activation.

The distributed path (`runDistributedServer`) and `sofa worker` never export the resolved
values, so a distributed deployment configured via `--dapr-grpc-port` (or via
`Options.LookupEnv`, which is *not* the process environment) leaves the internal Actor callback
service dialing the default port and stalling. The resolved port/token must be visible in the
process environment for the lifetime of the daemon and restored afterwards.

## Actors

- **Operator**: runs `sofa server` (distributed) or `sofa worker` against an external `daprd`;
  may supply `DAPR_GRPC_PORT` / `DAPR_API_TOKEN` as real process env or through the injected
  `Options.LookupEnv` (tests, embedding hosts).
- **Actor runtime internals**: `dapr/go-sdk` actor container activation calls the parameterless
  `dapr.NewClient()` and therefore only observes process-level environment variables.
- **Auditor**: needs a deterministic, reversible mutation contract so an embedding host is not
  polluted after shutdown.

## User Stories

### US-1 — Distributed `sofa server` exports the resolved Dapr gRPC port (P0)

As an operator running a distributed `sofa server` with `--dapr-grpc-port <port>`, I want the
process environment to carry `DAPR_GRPC_PORT=<port>` while the server runs, so that internal
`dapr.NewClient()` Actor activation dials the real sidecar instead of blocking on
`127.0.0.1:50001`.

**Acceptance scenarios**

1. While `sofa server --dapr-grpc-port <port>` is running, `os.Getenv("DAPR_GRPC_PORT")`
   equals `<port>`.
2. When no `DAPR_GRPC_PORT` existed in the original process environment, cancelling the server
   unsets it again.
3. When a `DAPR_GRPC_PORT` existed before startup, cancelling restores the original value
   verbatim.

### US-2 — Distributed `sofa server` exports a supplied `DAPR_API_TOKEN` (P0)

As an operator whose sidecar is started with an API token supplied via `Options.LookupEnv`
(test harness, embedding host, or a non-exported configuration source), I want the token
propagated into the process environment while running, so that actor container activation
authenticates successfully.

**Acceptance scenarios**

1. With `Options.LookupEnv` returning `DAPR_API_TOKEN=token-x`, `os.Getenv("DAPR_API_TOKEN")`
   equals `token-x` while the distributed server runs.
2. On shutdown the original presence/value is restored (or the key is unset when it was
   originally absent).
3. An absent/blank token is never exported as an empty override, so an ambient token is not
   clobbered with `""`.

### US-3 — `sofa worker` applies the same propagation contract (P1)

As an operator running `sofa worker`, I want the resolved `DAPR_GRPC_PORT` / `DAPR_API_TOKEN`
exported before the external client is connected, so standalone workers behave identically to
standalone servers and to distributed servers.

**Acceptance scenarios**

1. A non-empty resolved gRPC port is exported for the duration of the worker process.
2. A non-empty resolved API token is exported for the duration of the worker process.
3. Both are restored on exit; blank values are skipped.

## Requirements *(mandatory)*

- **FR-001**: `runDistributedServer` MUST apply a process-environment override for the resolved
  `DAPR_GRPC_PORT` and, when non-empty, `DAPR_API_TOKEN` before `connectExternalDaprClient` and
  `srv.StartInternal(ctx)`, and MUST restore the previous environment on return (including all
  error paths).
- **FR-002**: `distributedServerConfig` MUST carry the resolved `DAPR_API_TOKEN`, resolved in
  the `RunE` via `envOrDefault(lookup, "DAPR_API_TOKEN", "")`.
- **FR-003**: `sofa worker` MUST apply the same override before `connectExternalDaprClient` and
  restore it on return.
- **FR-004**: The override MUST skip blank values so an ambient setting is never overwritten
  with an empty string.
- **FR-005**: Dev-mode behavior (`sofa server --dev`) MUST remain unchanged.
- **FR-006**: `setProcessEnv` documentation MUST describe both dev and distributed/worker use.

## Success Criteria

- **SC-001**: `gofmt -l .` is empty.
- **SC-002**: `go vet ./...` passes.
- **SC-003**: `go test ./internal/cli/... -count=1` passes, including the two new distributed
  propagation tests.
- **SC-004**: `go test ./... -count=1` passes.

> **Baseline note**: commit `0ef520d` ("omit `--init` for detached shared node containers")
> left `internal/sandbox/runtime.TestBuildRunArgsMatrixAndGuards` asserting `--init` for its
> `Detached: true` case, which blocked the `go_quality` gate. The gate-blocking fix updated that
> assertion to `NotContains` and added a non-detached foreground case that still requires
> `--init`, restoring `go run ./scripts/check-go-quality.go` to exit 0.
