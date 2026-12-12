# Feature Specification — Slice 186: Move `nib/worker/daemon`

## Summary

Move the already-decoupled worker daemon from `internal/worker/daemon` to
`nib/worker/daemon` so external consumers can instantiate the distributed worker
substrate and inject their own `nib/worker/executor.NodeExecutor`,
`ActionExecutor`, and `TrapPoller` implementations.

This is a structural-only slice. The daemon keeps the same heartbeat/backoff,
lease renewal, dynamic-taint preservation, `selfFenceAndRotate`, zero-credential
`PresignedHTTPBlobStore` assembly, `SidecarManager` behavior, and Dapr service
invocation wire shapes. `NodeActor`, `RunActor`, `MergeActor`, and `web/**` are
out of scope and MUST NOT be changed.

## Requirements

- **FR-001**: The complete worker daemon implementation, Dapr clients, and sidecar
  manager live under `github.com/lonegunmanb/sofa/nib/worker/daemon`.
- **FR-002**: Every import in `nib/worker/daemon` (including tests) resolves to
  `nib/...`, module dependencies, or the standard library. No `sofa/internal`,
  `sofa/cmd`, or `sofa/tools` import is permitted.
- **FR-003**: `internal/worker/daemon` remains as a transitional facade containing
  real type aliases (`type X = nibdaemon.X`) and forwards only.
- **FR-004**: Dapr RPC names and request/response JSON fields remain byte-for-byte
  compatible for `start_node`, `pause_node`, `abort_node`, `execute_action`,
  `poll_trap`, merge RPCs, and `sidecar_{ask,get,reset}`.
- **FR-005**: Heartbeat cadence, retry/backoff, slot release ordering, dynamic taint
  inheritance, self-fencing, sidecar `opMu` serialization, and presigned BlobStore
  checks stay semantically unchanged.
- **FR-006**: `nib/worker/daemon` exposes constructors and option types needed for
  an external module to instantiate the daemon with custom executor SPI values.
- **FR-007**: `go run ./scripts/check-go-quality.go` passes, including
  `nibboundary ./nib/...`.

## Non-Goals

- No behavior changes or new daemon features.
- No changes to `web/**`.
- No changes to `NodeActor`, `RunActor`, or `MergeActor` business semantics.
- No cleanup of transitional aliases (reserved for slice 191).

## Acceptance Scenarios

1. **External construction**: a test outside `internal/` imports `nib/worker/daemon`,
   supplies fake executor SPI implementations, builds `Options`, calls `New`, and
   registers the Dapr handlers successfully.
2. **Wire stability**: existing daemon wire-shape and sidecar tests pass from the
   moved package without changing JSON keys or RPC method names.
3. **Legacy callers**: existing `internal` callers continue to compile through the
   facade aliases and forwards.
4. **Boundary proof**: `go list -deps ./nib/worker/daemon` contains no forbidden
   `github.com/lonegunmanb/sofa/internal|cmd|tools` package.
5. **Quality gate**: the repository quality script reports zero failures.
