# Tasks — Slice 195

## Phase 1: Spec-first

- [x] T001 Write `spec.md` with the baseline gate, Pending policy and acceptance criteria.
- [x] T002 Write `plan.md` with the admission-path rationale, compose correction and helper shape.
- [x] T003 Write `tasks.md` and bind every task to a file under `tests/chaos/**`.

## Phase 2: Harness prerequisites

- [x] T004 (test-first) Author the daemon-free matrix test proving the Pending registry is complete and every entry names its transition slice, before the registry exists.
- [x] T005 Add the `pendingScenario` registry and `pendingSkip` helper so the matrix test and every Pending skip message share one source of truth.
- [x] T006 Route `cp-node` `daprd` to the internal Dapr callback listener `50050` so `/v1.0/actors/*` is reachable.
- [x] T007 Pass the five bounded `NIB_*` fast-clock variables through Compose to all three node containers.

## Phase 3: Baseline anti-regression gate (live)

- [x] T008 Add shared chaos helpers: Dapr actor POST, typed claim/release, workers-view decode, `app_id`-scoped wait, settle, restart-service, bounded cleanup.
- [x] T009 `TestBaselineDualMachineFullLoadScheduling`: two concurrent claims land on distinct workers, a third queues, releases drain the queue.
- [x] T010 `TestBaselineVirtualGPUCardIsolation`: two GPU claims on distinct workers, one device each, device belongs to that worker's healthy set.
- [x] T011 `TestBaselineGPUCardLossDegradation`: `/tmp/gpu-fault` + reboot reports zero healthy GPUs, no placement, then two healthy GPUs after recovery.
- [x] T012 `TestBaselineKill9Takeover`: `kill -9` purges the lease, replacement runs on the survivor, restarted worker is healthy and schedulable again.
- [x] T013 `TestBaselineBlackholeTakeover`: `toxi_w1_dapr`/`toxi_w2_dapr` disable produces DEAD + takeover; re-enable re-registers.
- [x] T014 `TestBaselineRedisBlipRecovery`: `toxi_redis` disable/enable leaves `/healthz` up and claims recover.

## Phase 4: Pending scenarios (live, skipped with full bodies)

- [x] T015 `TestPendingStaleAttemptLateWriteIsolation` — transition slices 202/203 → 216.
- [x] T016 `TestPendingClosedClaimsThreePathClose` — freed / reservation-cancel / pre-close all close the claim — transition slice 202 → 216.
- [x] T017 `TestPendingOutOfOrderClaimRelease` — delayed claim after close never resurrects a lease — transition slice 202 → 216.
- [x] T018 `TestPendingAckTaskTerminalPreventsRerun` — terminal receipt survives a control-plane crash, ACK is idempotent, re-submit never reruns — transition slices 203/207 → 216.
- [x] T019 `TestPendingOutboxFirstCrashRecovery` — repeated crash-kill windows never duplicate execution — transition slices 203/207 → 216.
- [x] T020 `TestPendingOutboxSurvivesRedisFlash` — no duplicate terminal after a `toxi_redis` flash — transition slice 207 → 216.
- [x] T021 `TestPendingDecisionDoubleKeyResume` — wrong decision id or non-increasing control version is rejected; the exact pair queues — transition slice 204 → 216.

## Phase 5: Timing baseline

- [x] T022 `TestBaselineFailoverTiming` gated by `SOFA_CHAOS_FAST_CLOCK=1`; emits `CHAOS_BASELINE_TIMING failover=<d> restart=<d>` and asserts a regression ceiling.

## Phase 6: Documentation and verification

- [x] T023 Write `tests/chaos/README.md` (startup, fast clock, baseline group, Pending matrix, host-side note).
- [x] T024 Run `gofmt`, `go vet ./...`, `go test ./... -count=1`, `go test -tags=chaos -c ./tests/chaos` and `go run ./scripts/check-go-quality.go`.
- [x] T025 Write `/.sofa/artifacts/summary.md` with evidence and the honest host-side container status.
