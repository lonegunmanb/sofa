# Slice 195 — chaos baseline regression gate and Pending matrix

## Delivered

- `tests/chaos/baseline_regression_test.go` (`//go:build chaos`): the Stage-A anti-regression
  hard gate.
  - `TestBaselineDualMachineFullLoadScheduling` — two simultaneous claims land on distinct
    workers (`max_concurrency=1`), a third is queued, and releasing both drains the queue.
  - `TestBaselineVirtualGPUCardIsolation` — two GPU claims land on distinct workers, one device
    each, from that worker's own reported healthy inventory.
  - `TestBaselineGPUCardLossDegradation` — `/tmp/gpu-fault` + fresh worker probe reports zero
    healthy GPUs, no GPU placement occurs, then removing the marker restores two healthy GPUs
    and a successful GPU lease.
  - `TestBaselineKill9Takeover` — `kill -9 1` purges the lease on `DEAD`, the replacement runs on
    the survivor, and the restarted worker becomes healthy and schedulable again.
  - `TestBaselineBlackholeTakeover` — `toxi_w1_dapr`/`toxi_w2_dapr` disable produces the same
    `DEAD` + purge + takeover; restoring the proxy re-registers the worker after self-fencing.
  - `TestBaselineRedisBlipRecovery` — `toxi_redis` disable/enable keeps `/healthz` serving and a
    retried claim succeeds after recovery.
  - `TestBaselineZZStackResetForSiblingSuites` — `compose down --volumes` + `up` after the
    restart-heavy gate so slice 194's app-id helpers never read a 24h-retained `DEAD` record first.
  - `TestBaselineFailoverTiming` — gated by `SOFA_CHAOS_FAST_CLOCK=1`; emits
    `CHAOS_BASELINE_TIMING failover=<d> restart=<d> heartbeat=… suspect=… probe=… dead_threshold=…`
    and asserts a 30 s regression ceiling for slice-216 calibration.
- `tests/chaos/pending_scenarios_test.go` (`//go:build chaos`): seven fully written `Pending`
  scenarios plus a daemon-free completeness test.
  | Pending test | Transition slices |
  | :--- | :--- |
  | `TestPendingStaleAttemptLateWriteIsolation` | 202/203 |
  | `TestPendingClosedClaimsThreePathClose` | 202 |
  | `TestPendingOutOfOrderClaimRelease` | 202 |
  | `TestPendingAckTaskTerminalPreventsRerun` | 203/207 |
  | `TestPendingOutboxFirstCrashRecovery` | 203/207 |
  | `TestPendingOutboxSurvivesRedisFlash` | 207 |
  | `TestPendingDecisionDoubleKeyResume` | 204 |
  Every skip text reads `Pending: … — transition slices <A>/<B>; activated by slice 216`.
  `TestPendingScenarioMatrixIsFullyBound` fails on any missing, duplicated or unbound entry.
- `tests/chaos/README.md`: startup, endpoint overrides, fast-clock table/commands, baseline gate,
  Pending matrix, timing-baseline instructions, host-side verification note.
- `specs/195-chaos-baseline-regression-and-pending-matrix/{spec.md,plan.md,tasks.md}` — all tasks
  ticked `[x]`.

## Harness corrections (tests/chaos only, no production change)

- `cp-node` `daprd --app-port` changed `8080 → 50050`. Distributed `sofa server` serves Dapr
  actor/pub-sub callbacks on its internal loopback listener (default `127.0.0.1:50050`); the
  public router answers `404` for `/v1.0/actors/*`, so the old app-port could not carry actor
  traffic. The actor admission path (`ProcessRegistryActor.ClaimSlot/ReleaseSlot`) is the
  scheduling engine the legacy `NodeActor` uses and is now reachable from the host via the
  published `cp-node` `daprd` HTTP port (`13500`).
- Passed `NIB_REGISTRY_HEARTBEAT_INTERVAL`, `NIB_REGISTRY_SUSPECT_TIMEOUT`,
  `NIB_REGISTRY_PROBE_INTERVAL`, `NIB_REGISTRY_DEAD_THRESHOLD` and `NIB_OUTBOX_RETRY_BASE` through
  Compose to `cp-node`/`worker-1`/`worker-2`. Unset host variables expand to empty, so containers
  keep the exact `4737adb` production defaults; exporting the five values enables the bounded
  fast clock.

## Verification evidence

| Command | Result |
| :--- | :--- |
| `gofmt -l tests/chaos` | clean |
| `go vet ./...` | pass (part of quality gate) |
| `go vet -tags=chaos ./tests/chaos/...` | pass |
| `go test ./tests/chaos -count=1` | `ok` (daemon-free topology/fixtures/composeutil) |
| `go test -tags=chaos ./tests/chaos -run TestPendingScenarioMatrixIsFullyBound -count=1 -v` | `PASS` |
| `go test -tags=chaos -c -o /tmp/chaos195.test ./tests/chaos` | compiles; re-verified after the final `TestBaselineZZStackResetForSiblingSuites` addition |
| `go run ./scripts/check-go-quality.go` | exit 0: gofmt, `go vet ./...`, `nibboundary ./nib/...`, `golangci-lint` (`funlen<=80`, `gocognit<=30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`) and `go test ./... -count=1 -p 1` all green |

## Host-side container verification status

**Not executed inside this sandbox.** No Docker/Podman daemon is available here, so the
`//go:build chaos` live scenarios were compile-verified only and the daemon-free matrix test was
executed. Run on a host with a container daemon:

```bash
SOFA_CHAOS_IMAGE=<image with daprd + sofa> \
  go test -tags=chaos ./tests/chaos -count=1 -v -run 'TestBaseline'

# fast-clock calibration for slice 216
export NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms \
       NIB_REGISTRY_PROBE_INTERVAL=400ms NIB_REGISTRY_DEAD_THRESHOLD=2 \
       NIB_OUTBOX_RETRY_BASE=200ms SOFA_CHAOS_FAST_CLOCK=1
go test -tags=chaos ./tests/chaos -count=1 -v -run TestBaselineFailoverTiming
```

Consequently the `CHAOS_BASELINE_TIMING` numeric baseline is not yet recorded; the test emits it
on the host run and slice 216 must freeze the calibrated threshold from that evidence.

## Scope / isolation

Changed paths: `tests/chaos/baseline_regression_test.go`, `tests/chaos/pending_scenarios_test.go`,
`tests/chaos/README.md`, `tests/chaos/compose.yaml`, and
`specs/195-chaos-baseline-regression-and-pending-matrix/**`. No `nib/**`, `internal/**`, `cmd/**`,
`pkg/**` or `contracts/**` file was touched; no production test backdoor was added.
