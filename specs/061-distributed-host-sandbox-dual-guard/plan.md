# Implementation Plan: Slice 061 — Distributed Host Sandbox Dual Guard

**Feature Directory**: `specs/061-distributed-host-sandbox-dual-guard/`

**Blueprint**: `docs/stage6/061-distributed-host-sandbox-dual-guard.md`

## Strategy

Add one boolean capability that must be agreed on by both sides of the wire:

```
operator → sofa server --allow-host-sandbox   (or --dev, or SOFA_ALLOW_HOST_SANDBOX=true)
             │
             ├── server.Config.AllowHostSandbox ──► POST /api/v1/runs gate (422 / 201)
             │
             └── (dev only) daemon.Options.AllowHostSandbox / probe capability

operator → sofa worker --allow-host-sandbox
             ├── sysinfo.Probe(AllowHostSandbox) ──► attributes["runtime"] contains "host"
             ├── daemon.Options.AllowHostSandbox ──► start_node / merge / execute_action / poll_trap gates
             └── registry.RegisterProcessReq.AllowHostSandbox ──► ProcessRecord.AllowHostSandbox
                                                                    │
ClaimSlotReq.RequireHostSandbox ────────────────────────────────────┘ (host tasks only)
```

Because the capability travels through the process registry, scheduling needs no new
service: `selectLeastLoadedWorker` is the single choke point.

## Phase 0 — Specifications (this directory)

`spec.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md`.
Written before any production change per AGENTS.md §3 "No Spec, No Code".

## Phase 1 — RED tests

Ordered so every implementation task is preceded by its failing test:

1. `internal/server/server_test.go`
   - default distributed server (`DevMode: false`, `AllowHostSandbox: false`) → 422 and the
     exact INV-5 message, backend never called.
   - `AllowHostSandbox: true`, `DevMode: false` → 201.
   - `DevMode: true` → 201 (regression guard).
2. `internal/actor/registry/registry_test.go`
   - `RegisterProcess` round-trips `AllowHostSandbox` (create + refresh).
   - two workers (`false` less loaded, `true` busier) + `RequireHostSandbox: true` →
     grant goes to the `true` worker.
   - only `AllowHostSandbox: false` workers + `RequireHostSandbox: true` →
     `Granted: false` with a reason mentioning the host capability.
   - `RequireHostSandbox: false` still grants to the least-loaded worker regardless of the
     flag (no ordering regression).
3. `internal/worker/daemon/daemon_test.go`
   - `start_node` host sandbox: rejected for `(false,false)`, permitted for `(false,true)`
     and for `(true,false)`.
   - `run_merge_candidate` host sandbox: same matrix.
   - `execute_action` tool + host sandbox: same matrix.
   - `poll_trap` probe + host sandbox: same matrix.
4. `internal/cli/server_cmd_test.go`
   - `--dev` forces effective `AllowHostSandbox == true` on both `server.Config` and
     `daemon.Options`.
   - distributed `--allow-host-sandbox` sets it on `server.Config`.
   - distributed `SOFA_ALLOW_HOST_SANDBOX=true` sets it without the flag.
   - distributed default stays `false`.
5. `internal/cli/worker_cmd_test.go`
   - default worker: `daemon.Options.AllowHostSandbox == false` and registered
     `attributes["runtime"]` does not contain `host`.
   - `--allow-host-sandbox`: options `true` and `runtime` contains `host`.
   - `sofa server --dev` registration carries `AllowHostSandbox: true` (replaces the
     slice-062 placeholder assertion).

## Phase 2 — GREEN implementation

| File | Change |
| --- | --- |
| `internal/actor/registry/types.go` | `ProcessRecord.AllowHostSandbox`, `RegisterProcessReq.AllowHostSandbox`, `ClaimSlotReq.RequireHostSandbox` |
| `internal/actor/registry/actor.go` | persist the flag on create + refresh; thread `RequireHostSandbox` into a `selectLeastLoadedWorker` options value with the capability predicate and a dedicated not-granted reason |
| `internal/server/server.go` | `Config.AllowHostSandbox bool` |
| `internal/server/handlers.go` | gate becomes `!DevMode && !AllowHostSandbox` with the exact new message |
| `internal/actor/node/actor.go` | resolve `workerspec.BlockAddress(spec.Worker.Sandbox)` into `spec.Sandboxes`; set `RequireHostSandbox` + `RequiredArch: ""` |
| `internal/actor/merge/actor.go` | same from `ticket.Sandbox.Runtime` |
| `internal/worker/daemon/daemon.go` | `Options.AllowHostSandbox`, `hostSandboxAllowed()` helper, all four gates + two `AllowHost` options + two `RegisterProcessReq` literals |
| `internal/cli/server_cmd.go` | flag + env resolution helper, effective value through configs/daemon/server |
| `internal/cli/worker_cmd.go` | flag → `hostCapacityFlags` + `daemon.Options` |

## Phase 3 — Documentation

- `docs/hcl-contract.md`: dual gate, dev auto-true, capability advertisement,
  heterogeneous dispatch, new 422 text.
- `docs/architecture-contract.md` §4.1: the same, phrased as an architecture invariant.

## Phase 4 — Verification

```
gofmt -l .
go vet ./...
go test ./... -count=1
go run ./scripts/build-webui.go
```

`build-webui.go` must be a no-op because `web/` is untouched.

## Risk Controls

- **Backward compatibility**: dev mode is resolved to `true`, so no `--dev` behaviour can
  change. The distributed default remains `false` (fail closed).
- **No silent degradation**: the registry never falls back to a container-only worker.
  Callers already retry on `Granted: false` with the reason, so the queue behaves exactly
  like a capacity-exhausted cluster.
- **Mixed-arch clusters**: `RequiredArch: ""` only for host claims. A container-only node
  in the same plan still pins the linux container platform.
- **Unused-field drift**: an old worker that does not send `AllowHostSandbox` decodes as
  `false`, which is the safe default.
