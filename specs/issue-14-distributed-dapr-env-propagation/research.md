# Research: Distributed Dapr Environment Propagation

## Finding 1 — `dapr/go-sdk` actor activation ignores an explicitly constructed client

`internal/cli/server_cmd.go` passes `server.NewDaprBackend(cpClientProvider)` and explicit
clients everywhere it can, but `dapr/go-sdk`'s `actor` runtime starts Actor container
activation through the package-level `dapr.NewClient()`. In
`github.com/dapr/go-sdk@v1.16.0/client/client.go:291`, `NewClient()` resolves, in order:

1. `DAPR_GRPC_ENDPOINT` (address form),
2. `DAPR_GRPC_PORT`,
3. the literal default `50001`.

There is no injection hook, so the only way to make internal activation dial a non-default
sidecar is to mutate the process environment for the lifetime of the daemon. `--dapr-grpc-port`
only affects our own `connectExternalDaprClient`.

## Finding 2 — dev mode already implements the pattern

`runDevServer` after `mgr.Start(ctx)` calls:

```go
restoreDaprEnv := setProcessEnv(map[string]string{
    "DAPR_GRPC_PORT": strconv.Itoa(mgr.GRPCPort()),
    "DAPR_API_TOKEN": mgr.DaprAPIToken(),
})
defer restoreDaprEnv()
```

`setProcessEnv` (internal/cli/server_cmd.go) snapshots presence/value with `os.LookupEnv`,
`os.Setenv`s each override, and returns a closure restoring the snapshot. Distributed mode and
`sofa worker` simply never applied it.

## Finding 3 — `NewClientWithAddressContext` blocks on dial

`daprclient.NewClientWithPort` delegates to `NewClientWithAddressContext`, which uses
`grpc.WithBlock()` with a timeout (`clientDefaultTimeoutSeconds`, 5s). Therefore a test that
exercises the full distributed startup path must run a real gRPC listener on the chosen port;
otherwise `connectExternalDaprClient` fails before the env window opens. The RED/GREEN tests
therefore start an empty `grpc.NewServer()` on `127.0.0.1:0`, which satisfies the dial and
returns `Unimplemented` for actor RPCs (only a warning is logged by `RecoverActiveRuns`).

## Finding 4 — `Options.LookupEnv` is not the process environment

`lookupEnvFunc(opts)` returns `opts.LookupEnv` verbatim when non-nil. Tests and embedding hosts
supply values that never reach `os.Getenv`, so resolving `DAPR_GRPC_PORT` through
`envOrDefault(lookup, ...)` (worker) or `--dapr-grpc-port` guarantees the value must be
explicitly exported before the internal SDK client is constructed.

## RED evidence (captured before production change)

```
$ go test ./internal/cli/ -run 'TestDistributedServerExports' -count=1 -v
=== RUN   TestDistributedServerExportsDaprGRPCPortWhileRunning
dapr client initializing for: 127.0.0.1:40335
    server_cmd_test.go:282: distributed server did not export DAPR_GRPC_PORT="40335" (got ""): warning: RecoverActiveRuns on startup failed: error invoking binding OperatorActor/global: rpc error: code = Unimplemented desc = unknown service dapr.proto.runtime.v1.Dapr
--- FAIL: TestDistributedServerExportsDaprGRPCPortWhileRunning (10.00s)
=== RUN   TestDistributedServerExportsDaprAPITokenFromLookupEnv
dapr client initializing for: 127.0.0.1:45451
    server_cmd_test.go:311: distributed server did not export DAPR_GRPC_PORT="45451" (got ""): warning: RecoverActiveRuns on startup failed: error invoking binding OperatorActor/global: rpc error: code = Unimplemented desc = unknown service dapr.proto.runtime.v1.Dapr
--- FAIL: TestDistributedServerExportsDaprAPITokenFromLookupEnv (10.01s)
FAIL	github.com/lonegunmanb/sofa/internal/cli	20.028s
```

Both failures are the intended reason: the distributed server reaches its running state (the
`RecoverActiveRuns` warning proves `StartPublic` was reached) while
`os.LookupEnv("DAPR_GRPC_PORT")` / `os.LookupEnv("DAPR_API_TOKEN")` remain untouched.

## Alternatives rejected

- **Injecting the client into the actor runtime**: `dapr/go-sdk` exposes no seam; forking it
  would violate the "use upstream capabilities" rule.
- **Passing `--dapr-grpc-port` only to our client**: does not fix internal activation; the
  observed stall remains.
- **Mutating env without restore**: pollutes the embedding process and would break tests that
  run daemons in-process (as the CLI does).

## RED evidence — `sofa worker` (QC-001 repair)

The worker tests were validated by temporarily removing the override from
`internal/cli/worker_cmd.go` and re-running them against the loopback Dapr stub:

```
$ go test ./internal/cli/ -run 'TestWorkerExportsResolvedDaprEnvWhileRunning|TestWorkerBlankTokenPreservesAmbientDaprEnv' -count=1
--- FAIL: TestWorkerExportsResolvedDaprEnvWhileRunning (10.01s)
    worker_cmd_test.go:250: worker did not export map[DAPR_API_TOKEN:worker-lookup-token DAPR_GRPC_PORT:41379]: sofa worker: zero-credential mode …
        sofa worker listening on 127.0.0.1:42093 (process_id=…, app_id=sofa-worker-…, max_concurrency=10)
--- FAIL: TestWorkerBlankTokenPreservesAmbientDaprEnv (10.01s)
    worker_cmd_test.go:293: worker did not export map[DAPR_API_TOKEN:ambient-token DAPR_GRPC_PORT:36575]: …
```

Both fail for exactly the intended reason: the worker reaches its running state
(`sofa worker listening on …`, proving `WorkerDaemon.Start` succeeded) while the process
environment keeps the pre-run values. Restoring the override makes both pass.

### Dapr stub contract for worker tests

- `dapr/go-sdk` v1.16.0 dials with `grpc.WithBlock()`, so the worker tests need a **real
  loopback gRPC listener**, not a closed port; `startWorkerDaprStub` registers a
  `runtimepb.DaprServer` on `127.0.0.1:0`.
- `WorkerDaemon.Start` invokes `registry.RegistryActor/RegisterProcess`; the SDK actor stub
  JSON-unmarshals `InvokeActorResponse.Data` into the reply struct. Returning empty `Data`
  surfaces `daemon: initial register process: unexpected end of JSON input` and aborts the
  worker before the environment can be observed, so the stub replies `{}`.
- The error/restoration path instead points at a released loopback port (closed listener),
  which deterministically fails the blocking dial after the SDK timeout (5s).
