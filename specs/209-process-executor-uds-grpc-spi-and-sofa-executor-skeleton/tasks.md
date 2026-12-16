# Tasks: Slice 209

## Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` for Slice 209.

## Protocol and Generation

- [x] T002 Write failing protocol/contract tests and define
  `proto/nib/executor/v1/executor.proto` (`ExecutorPlugin` + reverse
  `RuntimeService`).
- [x] T003 Generate `pkg/nibexecutor/v1/executor.pb.go` and
  `pkg/nibexecutor/v1/executor_grpc.pb.go` with pinned `protoc` and Go plugins.

## Executor Registration and Worker Integration

- [x] T004 Add `ExecutorRegistry`/`Closer` and `CompositeExecutor` in
  `nib/worker/executor`, with unit tests for aggregation, dispatch, and close.
- [x] T005 Update `TaskWorker` to accept `ExecutorRegistry`, track advertised
  executors, re-register on executor-set changes, and close owned executors in
  `Stop()`.

## ProcessExecutor Implementation

- [x] T006 Write failing tests for endpoint handling, plugin launch, real
  handshake, failure/timeout exclusion, crash reaping, and no-zombie cleanup.
- [x] T007 Implement `nib/worker/executor/process` endpoint/launch/handshake and
  process lifecycle (`endpoint.go`, `plugin.go`, `process.go`).
- [x] T008 Write failing tests for reverse `RuntimeService` capability
  description, checkpoint, event, artifact put/get, decision, pause, and
  secret-free payload assertions.
- [x] T009 Implement the per-execution reverse `RuntimeService` server and
  protobuf conversions (`runtime.go`, `convert.go`), and wire `Execute` stream,
  `Cancel`, and `Pause`.

## CLI and Skeleton Binary

- [x] T010 Wire `--executor-plugin`, `SOFA_WORKER_EXECUTOR_PLUGINS`,
  `--executor-socket-dir`, and `--executor-handshake-timeout` in
  `cmd/nib/worker_cmd.go`, composing builtin + process registries.
- [x] T011 Create `cmd/sofa-executor/main.go` skeleton with handshake declaring
  `sofa.worker.v1` and `sofa.merge.v1`, dispatch skeleton, Cancel/Pause, and
  graceful shutdown; test it through `ProcessExecutor`.

## Heterogeneous Scheduling Integration

- [x] T012 Write and pass the two-worker heterogeneous `SupportedExecutors`
  scheduling test using the real registry placement engine and `Dispatcher`,
  asserting `PlacementRejections.UnsupportedExecutor` increments, `start_task`
  reaches only the capable worker, and the plugin completes the task.

## Verification and Artifacts

- [x] T013 Update `tests/arch/testdata/nib_dependency_snapshot.json` for the new
  `nib/worker/executor/process` package and verify no forbidden dependencies.
- [x] T014 Run `go build ./cmd/nib ./cmd/sofa-executor`, verify
  `go list -deps ./cmd/nib` has zero `sofa/internal`, run focused tests,
  `go run ./cmd/nibboundary ./nib/...`, and
  `go run ./scripts/check-go-quality.go`.
- [x] T015 Write the factual change and verification summary to
  `specs/209-process-executor-uds-grpc-spi-and-sofa-executor-skeleton/summary.md`
  and `/.sofa/artifacts/summary.md`.

## QC Rework

- [x] T016 Replace the empty Windows `assertProcessGone` with a bounded
  process-handle termination assertion while retaining the Unix PID/zombie
  check; cross-compile the Windows test package.
- [x] T017 Probe liveness before executor-set refresh in `heartbeatOnce` so DEAD
  and unknown identities self-fence with authoritative taints and register only
  live executors; add real-domain + real-plugin loss coverage plus retired and
  unknown identity unit tests.
- [x] T018 Resolve relative socket directories to absolute paths before
  allocation/length checks for both forward and reverse endpoints; cover a
  relative directory in unit tests and the real `cmd/sofa-executor` binary
  handshake/dispatch test.
- [x] T019 Retry rejected/early cooperative Pause with bounded backoff while
  continuing to process cancellation and terminal events; add a helper-plugin
  test where pause is requested before plugin execution registration.
- [x] T020 Name the built `cmd/sofa-executor` test binary with a `.exe` suffix on
  Windows for both `go build -o` and `PluginConfig.Command`, preserving the real
  handshake and skeleton dispatch assertions; cross-compile the Windows test
  package.
- [x] T021 Give UDS-asserting endpoint and binary handshake tests a deliberate
  short `/tmp` temporary root independent of `TMPDIR`, guard filesystem
  assertions behind Unix endpoint checks, and add explicit loopback TCP
  fallback coverage for long paths; rerun the affected tests under 52- and
  80-byte `TMPDIR` values.
