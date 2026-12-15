# Slice 209 Summary — Local UDS + gRPC Executor Plugin SPI, `ProcessExecutor`, and `cmd/sofa-executor` Skeleton

## Implementation

- `proto/nib/executor/v1/executor.proto` and generated
  `pkg/nibexecutor/v1/executor.pb.go`, `executor_grpc.pb.go` (pinned
  `protoc v5.29.3`, `protoc-gen-go v1.36.12`, `protoc-gen-go-grpc v1.6.2`):
  - `ExecutorPlugin`: `Handshake`, server-streaming `Execute`
    (heartbeat/progress events plus terminal `Outcome`), `Cancel`, and `Pause`.
  - Reverse `RuntimeService`: `Describe` (capability flags for
    Sandboxes/LLMProxy/Sessions/Artifacts/Checkpoints/Events/Decisions/Pause
    plus non-secret LLM proxy descriptors), `SaveCheckpoint`, `EmitEvent`,
    streaming `PutArtifact`/`GetArtifact`, `AnswerDecision`, and
    server-streaming `WatchPause`.
  - Endpoints use `unix:///abs/path.sock` or `tcp://127.0.0.1:port`; the host
    passes its endpoint through `NIB_EXECUTOR_ENDPOINT`.
  - The wire contract has no raw secret accessor: `AssignedTask` carries only
    `spec_json` with logical `SecretRef` entries.
- `nib/worker/executor/composite.go`: added `ExecutorRegistry`,
  `ExecutorCloser`, and `CompositeExecutor` (sorted, deduplicated union of
  live sources; first-source dispatch with `ErrUnknownExecutor` fallthrough;
  closes every source implementing `ExecutorCloser`).
- `nib/worker/types.go`, `nib/worker/worker.go`: `Options.Executors` and
  `TaskWorker.executors` now accept `executor.ExecutorRegistry` (source
  compatible with `*BuiltinExecutor`). `TaskWorker` records the last advertised
  executor set and refreshes it when `SupportedExecutors()` changes (for
  example after a plugin crash). Each heartbeat tick probes `Heartbeat` before
  refreshing so a DEAD or unknown identity self-fences, preserves authoritative
  taints, rotates its process ID, and registers only the current live executor
  set. `Start`/`Stop` close owned executor resources.
- `nib/worker/executor/process`:
  - `endpoint.go`: short `/tmp/nibexec-*` UDS paths with `0700` directories and
    `0600` sockets, loopback TCP fallback on Windows or over-long socket paths,
    and cleanup of socket files/directories. Configured socket directories,
    including relative values, resolve to absolute paths before allocation and
    path-length checks for both the plugin and reverse Runtime endpoints.
  - `plugin.go`: launches each plugin with `exec.CommandContext`, an explicit
    environment allowlist plus `NIB_EXECUTOR_ENDPOINT`, a single `cmd.Wait`
    reaper, gRPC dialing with `WaitForReady`, bounded `Handshake` with
    fail-fast crash classification, socket permission hardening, and
    SIGINT/kill/reap shutdown. Cooperative pause delivery remains pending and
    retries rejected/early `Pause` RPCs with bounded backoff (10ms..250ms) until
    accepted or the execution ends, while cancellation and terminal events keep
    being processed.
  - `process.go`: `Config`, `PluginConfig`, and `ProcessExecutor` lifecycle.
    `SupportedExecutors()` is derived exclusively from successful live
    handshakes; failed startup, handshake errors/timeouts, empty executor
    lists, invalid protocol versions, and post-handshake crashes exclude the
    plugin and reap its child process. One failing plugin does not prevent
    surviving plugins from serving.
  - `runtime.go`: starts a per-execution reverse `RuntimeService` on a fresh
    host-local endpoint and forwards checkpoints, events, artifact put/get
    (with streamed size/key/hash validation), decisions, and pause signals to
    the task `executor.Runtime`.
  - `convert.go`: `AssignedTask`/`Outcome` protobuf conversions and terminal
    outcome validation.
  - `Execute` maps host cancellation to the plugin `Cancel` RPC and
    `Runtime.PauseRequested()` closure to the pending/retried `Pause` flow.
- `cmd/nib/worker_cmd.go`: added repeatable `--executor-plugin` (with
  `SOFA_WORKER_EXECUTOR_PLUGINS` fallback), `--executor-socket-dir`, and
  `--executor-handshake-timeout`; starts plugin executors, logs non-fatal
  plugin startup failures, composes builtin and process registries, and closes
  executors on construction/stop error paths.
- `cmd/sofa-executor/main.go`: thin skeleton plugin that listens on
  `NIB_EXECUTOR_ENDPOINT` or `--listen`, advertises exactly
  `["sofa.merge.v1", "sofa.worker.v1"]`, rejects unknown executors with
  `InvalidArgument`, returns `Unimplemented` (referencing slice 212) for known
  but unwired handlers, tracks active executions for `Cancel`/`Pause`, and
  shuts down gracefully on SIGINT/SIGTERM.
- `tests/arch/testdata/nib_dependency_snapshot.json`: added
  `nib/worker/executor/process`, which imports only `nib/model`,
  `nib/worker/executor`, and `pkg/nibexecutor/v1`.

## Tests and Verification

- Added/updated tests:
  - `nib/worker/executor/process/endpoint_test.go` — UDS/TCP allocation,
    permissions, cleanup, allowlisted child environment, and relative socket
    directory resolution for both endpoint directions. UDS-asserting cases
    allocate a deliberately short `/tmp` temporary root independent of
    `TMPDIR`, guard filesystem checks behind a Unix endpoint assertion, and
    explicit long-path cases verify loopback TCP fallback for both allocation
    and listener setup.
  - `nib/worker/executor/process/helper_test.go` — re-exec helper plugin,
    optional pre-registration delay for early-pause coverage, and reaping
    assertions.
  - `nib/worker/executor/process/process_test.go` — real handshake routing,
    surviving plugins, startup/handshake/timeout/empty-list/version/crash
    exclusion, post-handshake crash routing removal, zombie/socket cleanup,
    reverse runtime round-trip and secret isolation, `Cancel`/`Pause`,
    early-pause-before-plugin-registration success, and the `cmd/sofa-executor`
    binary handshake + `Unimplemented` skeleton test with both absolute and
    relative `SocketDir` values. On Windows the built test binary uses the
    `.exe` suffix for both `go build -o` and `PluginConfig.Command`; the
    handshake and dispatch assertions are unchanged.
  - `nib/worker/executor/process/runtime_test.go` — reverse `RuntimeService`
    operations, unavailable capabilities, and artifact size mismatch.
  - `nib/worker/executor/process/heterogeneous_test.go` — two-worker
    `SupportedExecutors` routing with the real registry domain and
    `server.Dispatcher`: the `r42.demo.v1`-only worker yields
    `PlacementRejections.UnsupportedExecutor == 1` and no `start_task`; the
    plugin-backed worker handshakes `sofa.worker.v1`, receives the task, and
    completes it with a reverse-Runtime checkpoint/event round-trip. Also
    verifies marking a registered worker DEAD, closing its plugin, and
    observing a Heartbeat-probed self-fence plus a new registration whose
    `SupportedExecutors` contains only the surviving builtin executor.
  - `nib/worker/executor/composite_test.go` — aggregation, dispatch,
    fallthrough, and close behavior.
  - `nib/worker/executor_registry_test.go` — heartbeat re-registration after
    executor-set changes, liveness-before-refresh behavior for retired and
    unknown identities, and executor closure on stop/start failure.
  - `nib/worker/executor/process/process_windows_test.go` — bounded
    `OpenProcess` + `WaitForSingleObject` child-exit assertion; the Unix test
    retains the PID/liveness check.
  - `cmd/sofa-executor/main_test.go` — handshake, validation, skeleton
    dispatch, active execution tracking for Cancel/Pause, and endpoint
    validation.
- `go build ./cmd/nib ./cmd/sofa-executor` — passed.
- `go list -deps ./cmd/nib | grep '^github.com/lonegunmanb/sofa/internal'` —
  empty (zero `sofa/internal/...` dependencies).
- `go test ./nib/worker ./nib/worker/executor -count=1 -timeout 120s` — passed.
- `go test ./nib/worker/executor/process -run 'TestRelativeSocketDirResolvesToAbsoluteEndpoints|TestProcessExecutorMapsHostCancelAndPause|TestSofaExecutorBinaryHandshakeAndSkeletonDispatch|TestTaskWorkerFencesDeadIdentityWhenPluginDisappears' -count=1 -v -timeout 120s`
  — passed.
- `go test -race ./nib/worker ./nib/worker/executor/process -run 'TestHeartbeatProbesLivenessBeforeExecutorRefresh|TestTaskWorkerFencesDeadIdentityWhenPluginDisappears|TestProcessExecutorMapsHostCancelAndPause|TestRelativeSocketDirResolvesToAbsoluteEndpoints' -count=1`
  — passed.
- `GOOS=windows GOARCH=amd64 go test -c -o /tmp/process_windows.test.exe ./nib/worker/executor/process`
  — compiled successfully; actual Windows runtime execution is not available
  in this Linux sandbox.
- `TMPDIR=<52-byte path> go test ./nib/worker/executor/process -run '^(TestRelativeSocketDirResolvesToAbsoluteEndpoints|TestAllocateEndpointFallsBackToLoopbackTCPForLongSocketDir|TestListenLocalFallsBackToLoopbackTCPForLongSocketDir)$' -count=1 -v`
  — passed; the same relative-directory regression failed before the rework.
- `TMPDIR=<80-byte path> go test ./nib/worker/executor/process -run '^(TestAllocateEndpointUsesShortUDSPathAndRemovesSocketDir|TestListenLocalRuntimeEndpointSetsModeAndCleansUp|TestSofaExecutorBinaryHandshakeAndSkeletonDispatch)$' -count=1 -v`
  — passed, including both real `cmd/sofa-executor` absolute and relative
  socket-directory handshakes over UDS.
- `go test ./nib/worker/executor/process -count=1` — passed (`34.290s`).
- `go run ./cmd/nibboundary ./nib/...` — passed.
- `golangci-lint run ./nib/worker/... ./cmd/sofa-executor/... ./cmd/nib/... ./pkg/nibexecutor/...`
  — `0 issues`.
- `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update -count=1`
  — passed; snapshot diff contains only the new `nib/worker/executor/process`
  entry.
- `go run ./scripts/check-go-quality.go` — exited 0 (`gofmt`, `go vet ./...`,
  `nibboundary ./nib/...`, `golangci-lint` with `funlen <= 80`, `gocognit <= 30`,
  `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, and `nolintlint`
  reporting `0 issues` for the root and both plugin modules, and full
  `go test ./... -count=1 -p 1` passing all packages, including
  `nib/worker/executor/process` in 32.1s).

## QC Round 2 Rework (QC-005, QC-006)

- QC-005: `TestSofaExecutorBinaryHandshakeAndSkeletonDispatch` now appends
  `.exe` on Windows before `go build -o` and passes that exact path to
  `PluginConfig.Command`; the real handshake and `Unimplemented` dispatch
  assertions remain intact.
- QC-006: UDS-required tests now create short temporary roots under `/tmp`
  rather than inheriting a potentially long `TMPDIR`; the default-path endpoint
  tests scope `TMPDIR` to that short root. Relative socket-dir, permissions,
  cleanup, and binary handshake tests assert Unix endpoints before touching
  filesystem paths, while explicit long-path tests verify loopback TCP fallback
  for both `allocateEndpoint` and `listenLocal`.
- Verification after rework: focused 52-byte and 80-byte `TMPDIR` suites passed,
  the full process package passed, the Windows/amd64 process test binary
  cross-compiled, `go run ./cmd/nibboundary ./nib/...` passed, and
  `go run ./scripts/check-go-quality.go` exited 0.

## Notes

- `cmd/sofa-executor` intentionally returns gRPC `Unimplemented` for
  `sofa.worker.v1` and `sofa.merge.v1` until slice 212 wires the real business
  handlers.
- No complexity `//nolint` suppressions, no production test backdoors, and no
  `sofa/internal`, HCL, `golden`, `cty`, or Git dependencies were added.
- Forbidden parallel-sibling directories (`nib/actor/registry/**`,
  `nib/sched/**`, `nib/llmproxy/**`, `nib/sandbox/runtime/**`) were not
  modified.
- Windows-specific test execution requires a Windows host; the Windows test
  package was verified by `GOOS=windows GOARCH=amd64 go test -c`.
- Slice 209 has no `//go:build formal` or `//go:build chaos` external-container
  tests, so no Docker/Podman/TLC host-side container verification is required.
