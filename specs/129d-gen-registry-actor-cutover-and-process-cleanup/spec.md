# Spec: Slice 129d — `ProcessRegistryActor` converges onto `internal/actor/gen/registry` and `internal/actor/process` is deleted

**Feature**: `specs/129d-gen-registry-actor-cutover-and-process-cleanup/`
**Blueprint**: `docs/stage9/129d-gen-registry-actor-cutover-and-process-cleanup.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md`
**Depends on**: `129b` (rich `actorspec.DomainResp`, `ActorIDFunc`, monotonic outbox seq), `129c` (`gen/merge` cutover)

## 1. Problem statement

Slice `128` generated a throw-away experimental package `internal/actor/process` from a spec that
declared its own placeholder DTOs (`ClaimSlotRequest` / `ClaimSlotAck`). That package is imported by
**zero** production call sites, while production still runs the 1,359-line hand-written
`internal/actor/registry.ProcessRegistryActor`.

The repository therefore ships three things for one protocol: a model-only spec, a dead generated
package, and the real hand-written state machine. Nothing keeps the TLA+ model and the production
state machine in sync.

This slice closes the gap in the Track A direction already proven by `129c`:

* `contracts/actors/registry_spec.go` becomes the **production** source of truth: every `//sofa:rpc`
  binds the real Dapr method name and the real shared pointer DTO;
* `internal/actor/gen/registry` becomes the only `ProcessRegistryActor` the repository runs;
* the orphan `internal/actor/process` package disappears;
* the legacy `internal/actor/registry` package keeps owning the shared protocol DTOs and its own
  unit tests, untouched — so every external consumer sees **zero** wire or type changes.

## 2. Functional requirements

### FR-1 — Spec binds real production signatures (in place of placeholder DTOs)

`contracts/actors/registry_spec.go` declares `//sofa:actor name=ProcessRegistry type=ProcessRegistryActor
package=registry domain_type=RegistryDomain constructor=manual` and binds exactly the seven production
Dapr methods with the shared request/response types:

| Dapr method | request | response |
| --- | --- | --- |
| `RegisterProcess` | `*regtypes.RegisterProcessReq` | `*regtypes.RegisterProcessResp` |
| `Heartbeat` | `*regtypes.HeartbeatReq` | `*regtypes.HeartbeatResp` |
| `ReportSuspect` | `*regtypes.ReportSuspectReq` | `*regtypes.ReportSuspectResp` |
| `ClaimSlot` | `*regtypes.ClaimSlotReq` | `*regtypes.ClaimSlotResp` |
| `ReleaseSlot` | `*regtypes.ReleaseSlotReq` | `*regtypes.ReleaseSlotResp` |
| `ReportProbeResults` | `*regtypes.ReportProbeResultsReq` | `*regtypes.ReportProbeResultsResp` |
| `ListProcesses` | `*regtypes.ListProcessesReq` | `*regtypes.ListProcessesResp` |

plus the durable liveness reminder (`OnLivenessSweep` → `LivenessSweepRequest`/`LivenessSweepAck`) and a
read-only `Query_ListProcesses` projection. Rich responses are returned losslessly through
`actorspec.DomainResp[*regtypes.XResp]()`.

### FR-2 — Validation and errors live in the domain, never in `s.Require`

Nil-argument rejection, the DEAD re-registration sentinel
(`"… is DEAD and cannot be re-registered; rotate process_id"`) and every placement rejection are
returned as domain errors, which the generated turn propagates with **zero persistence**. `s.Require`
is only ever used for control-state invariants. `ListProcesses(ctx, nil)` stays legal.

### FR-3 — Pure decision core

`internal/actor/gen/registry/domain` owns the full placement engine (wontonsched multi-dimensional
scoring, GPU/MIG device ledger, affinity/constraint filtering, capacity accounting, the
anti-starvation pending claim queue and the `ActiveDrain` reservation) as 100% pure functions with
zero `hookspurity` findings. `internal/third_party/wontonsched` is not modified.

### FR-4 — Outer actor boundary

`internal/actor/gen/registry/actor.go` provides:

* `NewProcessRegistryActor(Options)` with the legacy-compatible option surface;
* `SetStateManager(sm)` binding `daprhost.NewActorStateManager` when a `ClientProvider` exists;
* `ReminderCall(name, raw, dueTime, period)` → `DispatchReminder` (liveness sweep + expired
  `ActiveDrain` cleanup) followed by an outbox flush that re-publishes unacknowledged
  `REGISTRY_TO_OWNER` `OnWorkerDead` notifications;
* `TransformOutgoing` that refreshes the outgoing `WorkerDeadNotification` payload from the freshest
  state, and a `Fallback.DeliverOutbox` that delivers through `DeadNotifier` or a direct Dapr actor
  call when no `RelayPublisher` is configured (so `run`/`node`/`daemon` in-memory and cross-package
  integration tests drain death notices without a relay bus);
* backward-compatible synchronous `Prober` support: when `Options.ProbeDispatcher == nil &&
  Options.Prober != nil`, the probe runs outside `turnMu` and feeds `ReportProbeResults` with the
  matching probe nonce.

### FR-5 — Orphan package removal

`internal/actor/process/` is deleted. No production or test code imports it. Generated-package
discovery stays unambiguous.

### FR-6 — All six cross-package hosts hard-wired

| Host | call sites |
| --- | --- |
| `internal/cli/server_cmd.go` | server wiring |
| `internal/server/server_integration_test.go` | both registry factories |
| `internal/actor/run/run_integration_test.go` | both factories |
| `internal/actor/node/node_integration_test.go` | one factory |
| `internal/worker/daemon/daemon_integration_test.go` | one factory |
| `internal/actor/gen/merge/merge_integration_test.go` | one factory |

Each switch changes only the import and the constructor call; request/response types stay on
`internal/actor/registry`. The legacy `internal/actor/registry/*_test.go` and
`internal/actor/merge/merge_integration_test.go` are left untouched.

### FR-7 — CI gate alignment

`.github/workflows/formal-actor-specs.yml` watches `internal/actor/gen/**` (was
`internal/actor/process/**`) on both `push.paths` and `pull_request.paths`, so any change to a
generated actor or its `domain/` package forces the `hookspurity` and delta-TLC gates.

### FR-8 — Committed formal artifacts

`verification/tla/generated/ProcessRegistry.{tla,cfg}` and `MergeRegistryCluster.{tla,cfg}` are
regenerated from the specs and `proofs.lock.json` is restamped from the regenerated artifacts. The
ledger keeps `distinct_states: 0` — the repository-wide "not yet proven on this host" convention also
used by `Merge` and `MergeRegistryCluster` — until the containerised TLC gate in
`.github/workflows/formal-actor-specs.yml` proves the model. Generated `*.gen.go`, `*.tla` and `*.cfg`
files are never hand-edited.

## 3. Non-goals

* No change to any wire DTO, constant or error sentinel in `internal/actor/registry`.
* No change to `internal/actor/merge` sources.
* Track E (`143`–`151`) taints/tolerations evolve on top of this slice; out of scope here.

## 4. Acceptance gates

```bash
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/gen/registry
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check
go run ./cmd/hookspurity ./internal/actor/...
go vet ./...
go test -race ./internal/actor/gen/registry/... ./internal/actor/registry/... -count=1
go test -tags with_tla ./internal/actor/gen/registry/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

## 5. Measurable outcomes

1. `internal/actor/process` does not exist; `grep -rn "internal/actor/process"` returns nothing.
2. Regeneration is a no-op: `--check` reports zero drift.
3. `ProcessRegistry` TLC run reports no invariant or liveness violation.
4. Every cross-package host constructs the generated actor while still compiling against the legacy
   DTO package.
5. `go test ./...` is green with zero external dependencies.