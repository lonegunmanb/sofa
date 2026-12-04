# Quickstart: Verifying Distributed Dapr Environment Propagation

## 1. Unit tests (Tier 1)

```bash
go test ./internal/cli/ -run 'TestDistributedServerExports' -count=1 -v
```

Expected: both tests pass. Each starts a loopback gRPC listener, runs
`sofa server --dapr-grpc-port <port>` through `cli.Run` with a cancellable context, asserts the
process environment carries the resolved `DAPR_GRPC_PORT` (and `DAPR_API_TOKEN` when supplied
via `Options.LookupEnv`), then cancels and asserts the original environment is restored/unset.

## 2. Full CLI suite

```bash
go test ./internal/cli/... -count=1
```

## 3. Repository gates

```bash
gofmt -l .          # must print nothing
go vet ./...        # must pass
go test ./... -count=1
```

The full suite passes. A stale `--init` assertion in
`internal/sandbox/runtime.TestBuildRunArgsMatrixAndGuards` (left behind by commit `0ef520d`) was
corrected so `go run ./scripts/check-go-quality.go` exits 0.

## 4. Manual distributed smoke test (real sidecar)

```bash
# Terminal A: start daprd with a non-default gRPC port
daprd --app-id sofa-server --dapr-grpc-port 50099 --dapr-http-port 3509 \
      --app-port 50050 --resources-path ./dapr/components

# Terminal B: start the distributed server on the same port
DAPR_API_TOKEN=<sidecar-token> \
  sofa server --dapr-grpc-port 50099 --api-token <sofa-token> \
              --internal-listen 127.0.0.1:50050 --blob-dir /tmp/sofa-blobs
```

Observe: no repeated 5s stalls on `127.0.0.1:50001` during Actor activation; `sofa server`
log lines appear immediately instead of after per-actor dial timeouts.

## 5. Worker smoke test

```bash
sofa worker --dapr-grpc-port 50099 --listen 127.0.0.1:50051
```

The worker exports `DAPR_GRPC_PORT=50099` for its lifetime, so its internal SDK client (if
invoked) resolves the same sidecar.
