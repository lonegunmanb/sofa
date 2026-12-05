# Quickstart: Slice 065

## Run the slice's tests

```bash
go test ./internal/sandbox/runtime/... -run 'Device|CDI' -count=1
go test ./internal/worker/runner/... -run 'Device' -count=1
go test ./internal/worker/daemon/... -run 'Device' -count=1
go test ./internal/actor/node/... -run 'Device' -count=1
```

Full gates:

```bash
gofmt -l .
go vet ./...
go vet -tags integration ./internal/sandbox/... ./internal/worker/... ./internal/actor/...
go test ./internal/sandbox/... ./internal/worker/... ./internal/actor/... -count=1
go test ./... -count=1
```

## Observe the behaviour by hand

### Container: two allocated GPUs

```go
layout := sandboxruntime.SessionMountLayout{
    Sandbox: sandboxspec.SandboxConfig{Image: "ghcr.io/acme/work:1"},
    AllocatedDevices: []sandboxspec.AllocatedDevice{
        {Vendor: "nvidia", Type: "gpu", ID: "0"},
        {Vendor: "nvidia", Type: "gpu", ID: "1"},
    },
}
args, err := sandboxruntime.BuildRunArgs(layout, "sidecar")
// ... --device nvidia.com/gpu=0 --device nvidia.com/gpu=1 <image>
```

An `ID` of `0;rm -rf /` makes the builder return an error and emit no `--device` flag.

### Host: Linux isolation

```go
sandboxruntime.HostDeviceEnv(nil, "linux")
// map[CUDA_VISIBLE_DEVICES:]  -> a CPU-only node sees no card

sandboxruntime.WithHostDeviceEnv(
    []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=0,1,2,3"},
    []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "2"}},
    "linux",
)
// ["PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=2"]
```

### End to end

`ClaimSlotResp.AllocatedDevices` → `StartNodeRequest` → `NodeExecutionRequest` →
`NodeContainerSpec` / `SessionMountLayout` / `GatekeeperRunSpec` → engine. Nothing is allocated
unless the scheduler (058/059/066) fills the claim; with an empty claim every layer stays `nil`
and produces today's exact args and env.
