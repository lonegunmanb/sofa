# Slice 204 Summary - Cross-Actor Formal Composition and Negative Controls

## Delivered

- Added `contracts/actors/task_registry_compose.go` declaring
  `TaskRegistryCluster` (`task_registry` pattern, `TaskActor` x
  `ProcessRegistryActor`, `Workers={w1,w2}`, `Claims={c1,c2}`, `ClaimSlot` and
  `ReleaseSlot` RPC wires, no logical clock).
- Added `contracts/actors/controller_task_compose.go` and the compose-only
  `contracts/actors/controller_participant.go` anchor declaring
  `ControllerTask` (`controller_task` pattern, `Controller` x `TaskActor`,
  `Tasks={t1,t2}`, `MaxTime=8`, `MaxExecutions=2`, `SubmitDeadline=2`,
  `ResultHorizon=7`, logical clock `Now`, `SubmitTask`/`AckTerminal` RPC wires
  and the consuming `TASK_TO_CONTROLLER` outbox).
- Generated `verification/tla/generated/TaskRegistryCluster.{tla,cfg}` and
  `ControllerTask.{tla,cfg}` through `sofa-spec-gen` and locked their verified
  SHA-256 fingerprints and state counts in `proofs.lock.json` with a real TLC
  run (`TaskRegistryCluster`: 6084 distinct states; `ControllerTask`: 13970
  distinct states).
- Added `verification/tla/negative_control_stage13_test.go` (`//go:build
  formal`) with the late-`ClaimSlot`-replay and lost-`TerminalReceipt` controls.
- Updated `.github/workflows/formal-actor-specs.yml` to run the complete
  9-model `--check-lock` set (adding `claim_gc_spec.go`, `task_spec.go`, both
  new compose declarations, and `merge_claim_timing_spec.go` so
  `CheckNoStaleRecords` sees the full ledger) and to execute
  `./verification/tla/...` formal tests.

## Verification Evidence

- `SOFA_TLC_RUNNER=java bash scripts/verify-tla.sh` (no `--force`): exit 0.
  `sofa-spec-gen --verify --check-lock` reported `check-lock: 9 model(s) match`
  and `verify: 0 model(s) verified, 9 skipped`; the full
  `internal/specgen` formal suite passed in 50.078s, with the unchanged
  `Publication` positive model skipped via the matching lock entry.
- CI `--check-lock` 9-model invocation after the workflow fix: exit 0, all 9
  models match, zero drift.
- Targeted host-Java TLC re-check of the committed positive models: no error,
  with `TaskRegistryCluster` finding 6084 distinct states (temporal properties
  checked) and `ControllerTask` finding 13970 distinct states, exactly matching
  `proofs.lock.json`.
- `SOFA_TLC_RUNNER=java go test -tags=formal ./verification/tla/... -run TestFormal -count=1 -v`:
  PASS in 2.790s.
  - `TestFormal_Stage13ClosedClaimsReleaseNegativeControl`: TLC exit 12,
    `ClusterInv_ClosedNeverReopened` refuted, distinct states 1719 (and the
    lease-only consequence refuted at 2512 states) with the late
    `NetworkReplayClaim` -> `RegistryReserveClaim` trace.
  - `TestFormal_Stage13LostTerminalReceiptNegativeControl`: TLC exit 12,
    `ClusterInv_NoDuplicateExecutionOnReauthorization` refuted at 3755 distinct
    states with `ControllerLoseTerminalReceipt` ->
    `ControllerReauthorizeSubmit` -> at least two `TaskStartExecution` actions.
- `go test -tags=formal -c -o /tmp/verification-tla-formal.test ./verification/tla/...`:
  exit 0 (6.0 MiB formal test binary).
- Generated model audit: `TaskRegistryCluster` is clock-free with
  `ClusterInv_UniqueLease`, `ClusterInv_ClosedNeverReopened`,
  `ClusterInv_ReleaseConsistent` and `ClusterLive_NoLeaseAfterCancel`;
  `ControllerTask` has 16 verified `Next` actions, `TypeOK`,
  `ClusterInv_NoResurrectionAfterCancel` and
  `ClusterInv_NoDuplicateExecutionOnReauthorization`, with
  `ControllerFaultySpec`/`ControllerLoseTerminalReceipt` kept outside the
  verified `Next`.
- `go run ./cmd/hookspurity ./nib/...`: exit 0.
- `go run ./scripts/check-go-quality.go`: exit 0 (gofmt, `go vet ./...`,
  `nibboundary ./nib/...`, `golangci-lint` 0 issues for root and plugin
  modules, full `go test ./... -count=1 -p 1`).

## Host/Container Verification Status

- The pinned `tools/tla/tla2tools.jar` (sha256
  `d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`) was run
  with host OpenJDK 21 (`SOFA_TLC_RUNNER=java`) per the operator instruction to
  avoid re-running the ~22-minute unchanged `Publication` model. Containerized
  Podman/Docker TLC was not re-executed in this epoch; the CI workflow remains
  configured for containerized TLC in the host CI environment.

## Scope Discipline

- No production Go code, generator templates, `nib/specgen`, `internal/tlcrunner`,
  quality-gate scripts, or parallel sibling slices were modified.
- No test backdoors were added; the two negative controls live exclusively
  under the `formal` build tag.
