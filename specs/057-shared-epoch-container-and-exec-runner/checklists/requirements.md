# Requirements Checklist: Single Shared Epoch Node Container

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

## Specification quality

- [x] Every user story is independently testable and names its observable assertions.
- [x] Every frozen contract text is quoted verbatim (tamper message, blocking entrypoint).
- [x] Non-goals explicitly exclude the host-runtime path and the legacy per-session opener.
- [x] Failure/recovery cases cover start failure, port-discovery rollback, cancellation,
      reap failure and stop idempotence.
- [x] No new HCL block/attribute is introduced, so no schema migration is required.
- [x] No `golden` capability is re-implemented (DAG, mounts, HCL decoding untouched).

## Constitution alignment

- [x] **I. Spec-First**: `spec.md`, `plan.md`, `tasks.md` exist before production code.
- [x] **II. TDD**: every task list starts with a failing-test task.
- [x] **III. Contract fidelity**: `docs/stage6/057-*.md` followed verbatim; blueprint names
      (`StartNodeContainer`, `ReapProcesses`, `StopNodeContainer`, `ExistingContainerName`,
      frozen tamper text) reused unchanged.
- [x] **IV. Tier discipline**: Tier-1 tests use the existing `scriptedCmdRunner`/mock engine
      seams with zero processes; Tier-2 tests are `//go:build integration` and skip cleanly.
- [x] **V. No Git mutation**: the slice never runs `git add/commit/push/checkout/reset/clean`.
- [x] **VI. Teardown safety**: container, sidecar and volumes are released on every exit path.

## Traceability

| Requirement | Test |
|-------------|------|
| Dual-role mount args | `TestPodmanStartNodeContainerDualRoleMounts` |
| Long-lived detached entrypoint | `TestPodmanStartNodeContainerDualRoleMounts` |
| Linux socket mount vs non-Linux port | `TestPodmanStartNodeContainerLinuxSocketMount`, `TestPodmanStartNodeContainerPublishesPluginPort` |
| Single nesting sidecar | `TestPodmanStartNodeContainerSingleSidecar` |
| Idempotent stop | `TestPodmanStopNodeContainerIdempotent` |
| Reap kills non-PID-1 only | `TestPodmanReapProcessesKillsSpawnedProcesses` |
| Exec opener argv + config parity | `TestExecContainerOpenerArgsAndConfig` |
| Exec address translation | `TestExecContainerRunnerOsSpecificConfig` |
| One start/one stop per epoch | `TestWorkerRunnerSingleNodeContainerAcrossReworkRounds` |
| Cache persistence across rounds | `TestWorkerRunnerSingleNodeContainerAcrossReworkRounds` |
| Reap after every round | `TestWorkerRunnerSingleNodeContainerAcrossReworkRounds` |
| Container QC tamper text | `TestWorkerRunnerContainerQCTamperDetection` |
| Host runtime unchanged | existing `TestWorkerRunner*Host*` suites |
