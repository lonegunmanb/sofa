# Implementation Plan — Slice 195

## Approach

| File | Responsibility |
| :--- | :--- |
| `tests/chaos/baseline_regression_test.go` | `//go:build chaos` live anti-regression gate: dual-machine full-load admission, GPU isolation, GPU card-loss degradation, `kill -9` takeover, blackhole takeover, Redis blip recovery, fast-clock timing record |
| `tests/chaos/pending_scenarios_test.go` | `//go:build chaos` fully written `Pending` scenarios (stale attempt, three-path `ClosedClaims`, out-of-order Claim/Release, `AckTaskTerminal`, Outbox first-crash, Outbox over Redis flash, two-key resume) + daemon-free matrix completeness test |
| `tests/chaos/README.md` | Startup, fast-clock variables, baseline group, Pending list, scenario → transition-slice table |
| `tests/chaos/compose.yaml` | Route `cp-node` `daprd` to the internal callback listener `50050`; pass the five `NIB_*` fast-clock variables through (empty → production default) |
| `specs/195-*/` | Spec-first artifacts (this plan, `spec.md`, `tasks.md`) |

## Key Design Decisions

1. **Drive the real admission path, not a synthesised scheduler.** The Stage-A topology has no
   Git remote or HCL workload mount, so a run cannot be executed end to end. `ClaimSlot` /
   `ReleaseSlot` over the Dapr actor HTTP contract is the exact admission engine the legacy
   `NodeActor` uses; it exercises real placement, concurrency gating, device assignment, queueing
   and lease purge on `DEAD`. `GET /api/v1/workers` is the observable projection.
2. **Fix the `cp-node` app channel.** `sofa server` serves Dapr actor/pub-sub callbacks on its
   internal listener (`127.0.0.1:50050` in distributed mode) while the public router explicitly
   answers `404` for `/v1.0/actors/*`. `daprd --app-port` must therefore be `50050`, in the same
   container namespace. This is a harness correction inside `tests/chaos/**`, not a production
   change.
3. **Fast clock is opt-in and bounded.** `NIB_REGISTRY_*` and `NIB_OUTBOX_RETRY_BASE` are passed
   through by Compose; unset variables expand to `""` and `nib` falls back to the `4737adb`
   defaults. `SOFA_CHAOS_FAST_CLOCK=1` only gates the timing subtest on the host.
4. **Restart before asserting GPU loss.** `devicehealth.OverlayHealth` is deliberately
   conservative: a degraded probe only flips cards it can still identify. The stub's fault row
   uses a distinct UUID, so a fresh worker boot is the real, observable degradation path.
5. **`app_id` identity.** A restarted worker registers a new process UUID; the old record stays
   `HEALTHY` until the liveness sweep. Helpers wait for exactly one healthy row per `app_id`
   before asserting capacity/devices, and assert leases by `app_id`/`lease_key`.
6. **Pending is executable.** Every Pending body contains the real assertions and the skip text
   names `transition slices 202/203/204/207; activated by slice 216`. A daemon-free matrix test
   proves no scenario is missing, duplicated, or unbound.

## Test Helper Shape

| Helper | Purpose |
| :--- | :--- |
| `daprActorPost` | One Dapr actor HTTP call with raw status/body |
| `mustActorRPC` | 2xx-required decode wrapper |
| `claimChaosSlot` / `releaseChaosSlot` | Typed `registry` DTOs |
| `fetchChaosWorkers` | Decode `GET /api/v1/workers` |
| `waitForAppCondition` | `app_id`-scoped poll returning the matching rows |
| `settleChaosCluster` | One healthy row per app, zero leases, zero pending |
| `restartChaosService` | `kill -9 1` then Compose `up` with retry |
| `releaseOnCleanup` | Bounded `t.Cleanup` release of every created key |

## Constitution Check

- **I / II Spec-first + TDD**: spec, plan and tasks exist before code; the daemon-free matrix
  test is written first (red) and the live suite compiles before host execution.
- **III Pure core / real boundaries**: assertions use the real Dapr/Compose/Toxiproxy boundaries;
  no production interface is mocked.
- **IV Runtime enforcement**: concurrency caps, device ownership, DEAD lease purge and
  `ClosedClaims` rejection are asserted, never prompt-trusted.
- **VI Surgical sizing**: only `tests/chaos/**` and `specs/195-*/**` change; no production code.
- **Iron rule 3 / 4**: no Stage-D/F logic is pre-empted; GPU work uses the real probe + stub
  mount, no `FAKE_GPU` branch.

## Complexity Tracking

No production `funlen`/`gocognit` impact (no production file touched). Test helpers are kept
small and table-free where a single flow suffices; `.golangci.yml` excludes `funlen`/`gocognit`
for `_test.go`, but `gofmt`, `go vet ./...` and compilation under `-tags=chaos` still apply.

## Verification

- `gofmt -l tests/chaos specs/195-*`
- `go vet ./...`
- `go test ./... -count=1` (untagged: hermetic)
- `go test -tags=chaos -c -o /tmp/chaos195.test ./tests/chaos`
- `go run ./scripts/check-go-quality.go`
- Host-side live run (needs Docker/Podman): `go test -tags=chaos ./tests/chaos -run 'TestBaseline' -v`

## Risks & Mitigations

- **No container daemon in the Podman sandbox.** The live suite is compile-verified; the
  daemon-free matrix test runs; host-side execution status is recorded in the summary.
- **DEAD detection latency.** Defaults are `15s` suspect + `3 × 3s` probes; waits are generous
  (3–6 minutes) and the fast-clock run shrinks them.
- **Stale healthy records after restart.** Waiting for exactly one healthy row per app makes
  assertions deterministic instead of racing the sweep.
- **Flaky Redis reconnect.** The claim is retried until granted inside a bounded context.
- **Shared stub UUIDs.** Isolation is asserted per worker against its own reported set.
