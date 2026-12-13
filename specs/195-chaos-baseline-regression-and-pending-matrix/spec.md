# Feature Specification — Slice 195: chaos baseline regression gate and Pending matrix

## Summary

Record the real `4737adb` behaviour of the Stage 13 chaos topology when driven across the whole
failure matrix required by `docs/stage13/195-chaos-baseline-regression-and-pending-matrix.md`:

1. Scenarios the legacy stack already survives (dual-machine full-load admission, virtual-GPU
   card isolation, GPU card-loss degradation/recovery, basic `kill -9` takeover, network
   blackhole takeover, Redis/storage blip recovery) become a hard anti-regression gate that every
   later Stage 13 slice (B–H) must keep green.
2. Scenarios that depend on protocols not implemented at `4737adb` (dual-dimensional
   `g{Gen}-a{Attempt}` fencing, three-path `ClosedClaims`, `AckTaskTerminal` no-rerun, pre-armed
   Outbox/Reminder first-crash recovery, `DECISION_ANSWERED` two-key resume) are registered as
   explicit `Pending` subtests with their complete assertion bodies and a one-to-one transition
   slice (`202`, `203`, `204`, `207`) plus the Stage-H activation slice (`216`).
3. The fast-clock timing baseline is measured and emitted as a structured record so slice `216`
   can calibrate the final latency gate.

Nothing in the legacy scheduling logic is changed; this slice only records and gates behaviour.

## Goals

- `tests/chaos/baseline_regression_test.go` drives the live stack and asserts the passing gate.
- `tests/chaos/pending_scenarios_test.go` contains every not-yet-passing scenario as a
  `t.Skip("Pending …")` subtest whose body is a complete, executable assertion (no silent skip,
  no deletion, no commented-out scenario) and whose skip text names the transition slice and the
  Stage-H activation slice.
- A daemon-free matrix test proves the `Pending` registry is complete, unique, and every entry
  carries a non-empty transition slice.
- `tests/chaos/README.md` documents stack startup, fast-clock variables, the baseline group, the
  `Pending` list, and the scenario → transition-slice mapping table.
- Running with `SOFA_CHAOS_FAST_CLOCK=1` and the five bounded `NIB_*` fast-clock variables emits
  a `CHAOS_BASELINE_TIMING` record (failover detection, restart, claim latency).
- `go run ./scripts/check-go-quality.go` passes.

## Non-Goals

- No production code change in `nib/**`, `internal/**`, `cmd/**`, `pkg/**` or `contracts/**`.
- No new Actor, scheduler, protocol, or state-machine behaviour; no pre-emption of Stage D/F
  features (iron rule 3).
- No `FAKE_GPU` or any other production test backdoor. GPU degradation keeps using the real
  `nib/sysinfo` probe through the read-only `nvidia-smi` stub mount.
- No deletion or silent skipping of a scenario that is not yet green.

## Definitions

- **Baseline gate**: the set of scenarios that must pass 100% on `4737adb`. They are executed by
  normal `go test -tags=chaos ./tests/chaos`.
- **Pending scenario**: a fully written subtest that calls `t.Skip` because the required protocol
  lands later. The skip message must read `Pending: <behaviour> — transition slices <A>/<B>;
  activated by slice 216`.
- **Admission path**: `ProcessRegistryActor.ClaimSlot` / `ReleaseSlot` invoked over the standard
  Dapr actor HTTP contract (`/v1.0/actors/ProcessRegistryActor/global/method/{ClaimSlot,ReleaseSlot}`)
  from the host-published `cp-node` `daprd` port. This is exactly the admission path used by the
  legacy `NodeActor`, and it is observable without a Git/HCL workload mount (which the Stage-A
  topology deliberately does not have).
- **Worker view**: `GET /api/v1/workers`, the public projection of the registry (capacity,
  active leases, expanded device health, pending queue depth).

## User Stories

### US1 — Later slices cannot silently regress working topology behaviour

As an engineer landing Stage 13 slices B–H, I can run one tagged chaos suite and prove the
legacy-working behaviours are still intact.

Acceptance:
- Two simultaneous CPU claims land on two distinct worker app IDs while each worker's
  `max_concurrency` is `1`; a third claim is queued (`pending=true`, queue depth ≥ 1) and is
  granted after both leases are released.
- Two simultaneous GPU claims land on two distinct workers; each grant carries exactly one
  device ID, that ID is part of the granting worker's reported healthy device set, and the
  `allocated_devices[0].id` equals `device_ids[0]`.
- `/tmp/gpu-fault` plus a worker reboot makes that worker report zero healthy GPUs, no GPU lease
  is placed on it, and after removing the marker and rebooting it reports two healthy GPUs again
  and can accept a GPU lease.
- `kill -9 1` on a worker produces a `DEAD` record with no surviving lease for the killed lease
  key; a replacement claim lands on the surviving worker; after restart the worker becomes
  `HEALTHY` again and can accept a lease.
- A Toxiproxy blackhole on the victim's `daprd` proxy produces the same takeover; restoring the
  proxy lets the worker re-register (`HEALTHY`) after self-fencing to a fresh process id.
- A `toxi_redis` blip leaves `/healthz` serving and a retried claim is granted after recovery.

### US2 — The unfinished protocol work is tracked, not hidden

As the Stage-H owner, I can list every `Pending` scenario, read its complete assertion body, and
see exactly which slice turns it green.

Acceptance:
- Every `Pending` test starts with `t.Skip` naming the transition slice(s) and `216`.
- The matrix test fails if a scenario is added, removed, duplicated, or left without a
  transition slice.
- `tests/chaos/README.md` carries the same mapping table.

### US3 — Stage H can calibrate the fast-clock latency gate

As the engineer performing slice `216`, I can run the suite with the documented fast-clock
environment and read a machine-emitted timing record.

Acceptance:
- Without `SOFA_CHAOS_FAST_CLOCK=1` the timing test is skipped (still registered).
- With it set, the test kills a worker, waits for `DEAD`, restarts it, waits for `HEALTHY`, and
  emits `CHAOS_BASELINE_TIMING failover=<d> restart=<d>`.
- The measured failover detection is asserted below a generous regression ceiling so a broken
  fast-clock wiring fails loudly instead of silently recording garbage.

## Functional Requirements

- **FR-1** The baseline suite MUST drive a live Compose stack through `composeutil.Detect` and
  MUST never require a container daemon in the default (untagged) `go test ./...` run.
- **FR-2** Baseline assertions MUST identify workers by `app_id` (`worker-1`/`worker-2`), not by
  the per-process UUID, because a restarted worker rotates its process id.
- **FR-3** Every lease created by a test MUST be released in `t.Cleanup`, including queued
  claims, so a failed test cannot poison later tests.
- **FR-4** `Pending` scenario bodies MUST use the frozen public contracts named in their
  transition slices (`SubmitTask`, `GetTask`, `ResumeTask`, `AckTaskTerminal`,
  `ReportCheckpoint`, `ReportTerminal`, `ClaimSlot`, `ReleaseSlot`) and assert both the rejection
  and the preserved state.
- **FR-5** The matrix test MUST run without a container daemon under `-tags=chaos`.
- **FR-6** `tests/chaos/compose.yaml` MUST route the `cp-node` `daprd` app channel to the
  internal Dapr callback listener (`50050`), because the public router answers `404` for
  `/v1.0/actors/*`; without it no actor traffic can be exercised.
- **FR-7** `tests/chaos/compose.yaml` MUST pass the five bounded `NIB_*` fast-clock variables
  through to the containers, expanding to empty when unset so production defaults apply.
- **FR-8** No production package may be modified; the only non-spec changes are under
  `tests/chaos/**`.

## Key Entities

| Entity | Meaning in this slice |
| :--- | :--- |
| `registry.ClaimSlotReq/Resp` | Admission request/response used by the baseline gate |
| `registry.ReleaseSlotReq/Resp` | Release/queue-cancel used by cleanup and ClosedClaims scenarios |
| `chaosWorkersPayload` | Local decode of `GET /api/v1/workers` |
| `chaosWorkerRow` | One worker projection: status, capacity, leases, devices |
| `pendingScenario` | Name + transition slices + reason for one Pending entry |
| `CHAOS_BASELINE_TIMING` | Structured timing log line consumed by slice 216 |

## Edge Cases

- A restarted worker keeps its old `HEALTHY` record until the liveness sweep marks it `DEAD`;
  tests wait for exactly one healthy record before asserting devices/capacity.
- Worker containers share the stub's virtual UUID strings; isolation is asserted per worker
  (one lease → one device from that worker's own healthy set), never by global UUID uniqueness.
- `devicehealth.OverlayHealth` intentionally preserves cached cards across a degraded probe, so
  GPU loss is asserted after a fresh worker boot (the real probe path), not by hot overlay.
- `ReleaseSlot` on an unknown key currently returns `released=false` and does **not** close the
  claim; the ClosedClaims scenario therefore fails today and is correctly `Pending`.
- Redis is both the actor state store and the pub/sub backend, so `toxi_redis` disable is a true
  storage+event blip.

## Success Criteria

- Untagged `go test ./...` stays green and never touches a container daemon.
- `go test -tags=chaos -c ./tests/chaos` compiles the full live suite.
- On a host with a container daemon, `go test -tags=chaos ./tests/chaos -run 'TestBaseline' -v`
  passes every baseline scenario on `4737adb`.
- `go run ./scripts/check-go-quality.go` passes.
