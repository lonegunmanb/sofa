# Implementation Plan: `issue-14-distributed-dapr-env-propagation`

## Constitution Check

| Principle | Compliance |
|-----------|------------|
| I. Spec-First Delivery | Spec, plan, data model, contract, research, quickstart and TDD tasks authored before code. |
| II. Strict TDD | Two RED tests written and verified failing (`TestDistributedServerExports*`), then minimal GREEN change, then a duplication-only refactor. |
| III. Pure Core & Real-Dependency Boundaries | Pure CLI wiring change; tests exercise the real `dapr/go-sdk` dial path against a real loopback gRPC listener; no mocks of daemon internals. |
| IV. Runtime Enforcement | The fix *enables* runtime enforcement: the upstream SDK Actor activation now reaches the real sidecar instead of silently stalling; no prompt-level trust involved. |
| V. Single-Node & Distributed Parity | Distributed mode gains exactly the behavior dev mode already has; worker shares one helper. |
| VI. Research-First & Surgical Sizing | Upstream `dapr/go-sdk` source inspected (see `research.md`); scope is three files in `internal/cli` plus spec docs. No `golden` capability is re-implemented. |

## Scope

`internal/cli/{server_cmd.go,worker_cmd.go,server_cmd_test.go}`,
`specs/issue-14-distributed-dapr-env-propagation/**`,
`specs/030-cli-server-worker-apply/spec.md`.

Out of scope: `internal/server`, `internal/plan`, `internal/actor`, `web/`.

## Per-file change list

### `internal/cli/server_cmd.go`

1. Add `DaprAPIToken string` to `distributedServerConfig`.
2. In the `server` `RunE`, resolve `resolvedDaprAPIToken := envOrDefault(lookup, "DAPR_API_TOKEN", "")`
   and pass `DaprAPIToken: resolvedDaprAPIToken`.
3. Add helper `daprProcessEnvOverrides(grpcPort, apiToken string) map[string]string`, returning
   only non-blank entries.
4. In `runDistributedServer`, after the BlobStore is opened and before
   `connectExternalDaprClient`:

   ```go
   restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(cfg.DaprGRPCPort, cfg.DaprAPIToken))
   defer restoreDaprEnv()
   ```

5. Update the `setProcessEnv` doc comment to cover dev + distributed + worker modes.

### `internal/cli/worker_cmd.go`

1. Resolve `resolvedDaprAPIToken := envOrDefault(lookup, "DAPR_API_TOKEN", "")`.
2. Before `connectExternalDaprClient(resolvedGRPCPort)`:

   ```go
   restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(resolvedGRPCPort, resolvedDaprAPIToken))
   defer restoreDaprEnv()
   ```

### `internal/cli/server_cmd_test.go`

1. `TestDistributedServerExportsDaprGRPCPortWhileRunning` — real gRPC listener on a loopback
   ephemeral port; run `cli.Run(ctx, server --dapr-grpc-port ...)` in a goroutine; poll for
   `os.Getenv("DAPR_GRPC_PORT") == port`; cancel; assert restore/unset.
2. `TestDistributedServerExportsDaprAPITokenFromLookupEnv` — `Options.LookupEnv` supplies
   `DAPR_API_TOKEN`; assert exported while running and restored/unset after cancellation.
3. Shared non-parallel test helper for the loopback listener, env snapshot/restore, and poll.

### `specs/030-cli-server-worker-apply/spec.md`

Append one or two sentences to FR-002 / FR-003 referencing the distributed env-propagation
requirement.

## Failure modes considered

| Failure mode | Handling |
|--------------|----------|
| Ambient `DAPR_GRPC_PORT` pre-set | `setProcessEnv` snapshots and restores it. |
| Blank token from `LookupEnv` | Filtered out; ambient token untouched. |
| `connectExternalDaprClient` error | `defer restoreDaprEnv()` already registered. |
| Context cancellation | Normal return path restores env. |
| Dev mode regression | Dev path untouched; existing `--dev` tests still pass. |

## Verification

```
gofmt -l .
go vet ./...
go test ./internal/cli/... -count=1
go test ./... -count=1
```

## Complexity Tracking

No exceptions; no violations. The change is a 10-line wiring addition plus one helper.
