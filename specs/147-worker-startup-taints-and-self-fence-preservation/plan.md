# Plan: Slice 147 — Worker startup taints and `selfFenceAndRotate` preservation

Blueprint: `docs/stage9/147-worker-startup-taints-and-self-fence-preservation.md`

## Approach

Two independent seams, each pinned by tests before implementation:

1. **CLI parsing seam** (`internal/cli`): a pure `ResolveWorkerTaints` function, mirroring the
   existing `ResolveWorkerAdvertiseIP` / `ResolveStallTimeout` precedent (explicit flag beats env,
   validation before side effects, `*usageError` for exit code `2`).
2. **Daemon state seam** (`internal/worker/daemon`): an in-memory `currentTaints` field guarded by
   the existing `d.mu`, refreshed only from `HeartbeatResp` and cloned into every
   `RegisterProcessReq`.

No `ProcessRegistryActor`, server, MCP, or web change is required: slice `145` already echoes the
authoritative snapshot through `HeartbeatResp.{Taints,TaintsKnown}` and stores
`RegisterProcessReq.Taints`.

## Files

| Action | Path | Change |
| :---: | :--- | :--- |
| Modify | `internal/worker/daemon/daemon.go` | `Options.InitialTaints`, `WorkerDaemon.currentTaints`, first-register taints, heartbeat sync, rotation inheritance |
| Modify | `internal/worker/daemon/daemon_test.go` | restart-vs-rotation taint tests (taint-aware in-memory registry) |
| Modify | `internal/cli/worker_cmd.go` | `--taint`, `EnvWorkerTaints`, `ResolveWorkerTaints`, `InitialTaints` wiring |
| Modify | `internal/cli/worker_cmd_test.go` | resolver matrix, fail-closed cases, worker wiring |
| Modify | `internal/cli/server_cmd.go` | `--taint` on `server`; `--dev` passthrough, non-dev usage error |

## Design notes

### CLI

```go
const EnvWorkerTaints = "SOFA_WORKER_TAINTS"

func ResolveWorkerTaints(flagValues []string, flagChanged bool, lookup func(string) (string, bool)) ([]string, error)
```

- `flagChanged`: `len(flagValues) == 0` is a usage error; each value is split on `,`; **any** empty
  trimmed segment is a usage error (an unset shell variable must not silently boot untainted);
  segments are fed to `spec.NormalizeTaintSet`.
- `!flagChanged`: read `SOFA_WORKER_TAINTS`; absent or blank returns `(nil, nil)`; otherwise the
  same strict split + normalize path.
- `--taint` is registered with `StringSliceVar` (repeatable and comma-separated). The resolver
  still splits per entry so the environment path shares one implementation.
- `sofa worker` resolves immediately after the advertise-IP gate, i.e. before the BlobStore,
  `state-dir`, Dapr environment export and gRPC connect.
- `sofa server`: `--taint` is registered but rejected with `*usageError` unless `--dev`; in `--dev`
  the value is resolved with the same precedence and carried on `devServerConfig.InitialTaints`.

### Daemon

- `Options.InitialTaints []string`; `New` stores `slices.Clone` in `currentTaints`.
- `Start` snapshots `currentTaints` under `d.mu` alongside `processID`/`appID` and sends
  `Taints: slices.Clone(currentTaints)`.
- `heartbeatLoop`:

  ```go
  if resp != nil && resp.TaintsKnown {
      d.mu.Lock()
      d.currentTaints = slices.Clone(resp.Taints)
      d.mu.Unlock()
  }
  if resp != nil && (resp.FenceRequired || resp.Status == registry.StatusDead) {
      d.selfFenceAndRotate(ctx, pid)
  }
  ```

  Ordering matters: the DEAD/FenceRequired response is exactly the one that carries the latest
  authoritative taints, so it must be synced before rotating.
- `selfFenceAndRotate` copies `inheritedTaints := slices.Clone(d.currentTaints)` while holding
  `d.mu` and sends it as `Taints` on the `newPID` registration.
- `TaintsKnown == false` never clears the set, so a timed-out first re-registration cannot lose
  operator-applied taints. Because it is only memory, a genuine process restart naturally starts
  from `InitialTaints` again.

## Test strategy (Tier 1 only)

- `internal/cli`: table-driven `ResolveWorkerTaints` cases plus command-level tests using the
  existing `captureDaemonOptions` seam for `sofa worker --taint` and `sofa server --dev --taint`,
  and the non-dev rejection path.
- `internal/worker/daemon`: a small `taintAwareRegistry` fake that reproduces the
  `ProcessRegistryActor` contract slice 145 pins (new process adopts `req.Taints`, a live process
  refresh preserves them, `UpdateTaints` mutates, `Heartbeat` echoes `Taints`/`TaintsKnown`,
  unknown `process_id` reports `TaintsKnown == false`, DEAD reports `FenceRequired`). It asserts
  exactly what the daemon sends to the control plane without a Dapr runtime:
  1. dynamic taint + genuine restart → new daemon registers `[]`;
  2. `UpdateTaints` then DEAD heartbeat → rotated `newPID` registers `["upgrading"]`;
  3. `TaintsKnown == false` first heartbeat after rotation → `currentTaints` preserved and the
     retried registration still carries the taints;
  4. boot taint cleared at runtime → rotated registration is `[]`.

## Verification

```
gofmt -s -w internal/worker/daemon internal/cli
go vet ./...
go test ./internal/worker/daemon/... ./internal/cli/... -count=1
go run ./scripts/check-go-quality.go
```
