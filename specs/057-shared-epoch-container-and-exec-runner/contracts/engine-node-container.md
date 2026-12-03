# Contract: Sandbox `Engine` node-container surface

**Package**: `internal/sandbox/runtime`

## Interface delta

```go
type Engine interface {
	DetectPlatform(ctx context.Context) (Platform, error)
	Exec(ctx context.Context, containerName string, spec ExecSpec) (ExecResult, error)
	RunGatekeepers(ctx context.Context, spec GatekeeperRunSpec, gatekeepers []workerspec.GatekeeperConfig) (*GatekeeperFailure, error)

	// StartNodeContainer starts the single long-lived node container for one (node, epoch)
	// execution. It is called at most once per execution and never for host-runtime workers.
	StartNodeContainer(ctx context.Context, spec NodeContainerSpec) (NodeContainerHandle, error)
	// ReapProcesses SIGKILLs every process inside the container except PID 1 and the reap
	// command itself (own PID and its ancestor chain).
	ReapProcesses(ctx context.Context, containerName string) error
	// StopNodeContainer removes the container and releases its optional sidecar and
	// temporary volumes. Absent containers are not an error.
	StopNodeContainer(ctx context.Context, containerName string) error
}
```

## Preconditions

- `StartNodeContainer` requires `spec.ContainerName != ""` and `spec.Sandbox.Image != ""`.
- `spec.PublishPluginPort` is only meaningful on non-Linux hosts; Linux uses the
  `PluginSocketDir` bind mount.
- `ReapProcesses`/`StopNodeContainer` accept any non-empty container name; a blank name is
  a no-op (`nil`) on the host engine and an error on the container engine.

## Postconditions

- `StartNodeContainer` returns a handle whose `HostPluginPort` is `> 0` whenever
  `PublishPluginPort` is set and the host is not Linux.
- `StartNodeContainer` leaves no container behind when it returns an error (rollback via
  the existing `RemoveContainer` path).
- `StopNodeContainer` is idempotent and releases the nesting sidecar, its socket volume and
  its tmp volume exactly like `RemoveContainer`.
- `ReapProcesses` never signals PID 1 and never signals its own PID or ancestors;
  `ReapProcesses` never removes the container.

## `GatekeeperRunSpec` delta

```go
type GatekeeperRunSpec struct {
	// ... existing fields ...

	// ExistingContainerName, when non-empty, makes RunGatekeepers execute every gatekeeper
	// command with Engine.Exec inside the already-running node container instead of
	// creating one short-lived container per gatekeeper round.
	ExistingContainerName string
}
```
