# Quickstart: Shared Epoch Node Container

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

## Verify the slice

```bash
gofmt -l .                       # must print nothing
go vet ./...
go test ./... -count=1
# optional, needs a container runtime
go test -tags=integration ./internal/worker/runner/... ./internal/sandbox/runtime/... -count=1
```

## Observe the behaviour

1. Run any workflow whose worker sandbox has `runtime = "podman"` (or `"docker"`):

   ```hcl
   sandbox "go_env" {
     image   = "golang:1.27"
     runtime = "podman"
   }
   ```

2. During the node execution exactly one container named
   `sofa-node-<run>-<node>-e<epoch>` exists:

   ```bash
   podman ps --filter name=sofa-node-
   ```

3. Only `exec` children run per round:

   ```bash
   podman exec sofa-node-... sh -c 'ls /tmp/build-cache'   # survives rework rounds
   ```

4. Force a rework round (fail a gatekeeper once) and confirm the toolchain cache is warm in
   round 2 (`go build` second run is fast) — the container was never restarted.

5. Break QC isolation on purpose (add a gatekeeper that writes `tampered.txt` into the
   workspace) and confirm the node fails with:

   ```
   worker runner: qc workspace tampered during read-only QC round 1: workspace: tampered.txt
   ```

6. After the node finishes (success or failure) no node container is left:

   ```bash
   podman ps -a --filter name=sofa-node-     # empty
   ```

## Key files

| File | Responsibility |
|------|----------------|
| `internal/sandbox/runtime/spec.go` | `NodeContainerSpec`, `NodeContainerHandle`, `RoleMounts`, `ExistingContainerName` |
| `internal/sandbox/runtime/podman.go` | `StartNodeContainer`, `ReapProcesses`, `StopNodeContainer`, `execGatekeeper` |
| `internal/harness/runtime/exec_runner.go` | `exec`-based `runner.Runner` + `NewExecContainerOpener` |
| `internal/worker/runner/worker_runner.go` | single start/stop per epoch, reaping, gatekeeper exec, container QC guard |
| `internal/worker/runner/host_qc.go` | container-mode snapshot baselines and frozen tamper text |
