# Implementation Plan: Slice 209 — Local UDS + gRPC Executor Plugin SPI

## Technical Context

- Language/toolchain: Go 1.27, protobuf (`google.golang.org/protobuf` v1.36.12),
  gRPC (`google.golang.org/grpc` v1.85.0), existing module
  `github.com/lonegunmanb/sofa`.
- Existing baseline: `nib/worker` already has the `executor.TaskExecutor` /
  `executor.Runtime` SPI, `BuiltinExecutor`, secret resolution (slice 208), and
  the per-attempt LLM proxy (slice 211). `ProcessRegistryActor` already treats
  `SupportedExecutors` as a hard placement dimension and reports
  `PlacementRejections.UnsupportedExecutor`.
- Parallel sibling isolation: `nib/actor/registry/**`, `nib/sched/**`,
  `nib/llmproxy/**`, and `nib/sandbox/runtime/**` are strictly read-only for
  this slice.

## Architecture

### 1. Protocol (`proto/nib/executor/v1/executor.proto` → `pkg/nibexecutor/v1`)

- `ExecutorPlugin`: `Handshake`, server-streaming `Execute`, `Cancel`, `Pause`.
  `ExecuteRequest` carries a structured `AssignedTask` (identity + `spec_json` +
  `decision_answer_json`) and `runtime_endpoint`.
- `RuntimeService`: reverse per-execution capability service:
  - `Describe` returns capability flags for `Sandboxes`, `LLMProxy`, `Sessions`,
    `Artifacts`, `Checkpoints`, `Events`, `Decisions`, and `Pause`, plus
    non-secret LLM proxy descriptors.
  - `SaveCheckpoint`, `EmitEvent`, streaming `PutArtifact`/`GetArtifact`,
    `AnswerDecision`, and server-streaming `WatchPause`.
- Endpoint encoding: `unix:///abs/path.sock` or `tcp://127.0.0.1:port`.
- Generate `.pb.go` files with `protoc 29.3` (`protoc-gen-go v1.36.12`,
  `protoc-gen-go-grpc v1.6.2`) and `module=github.com/lonegunmanb/sofa`.

### 2. Worker executor composition (`nib/worker/executor`)

- Add `ExecutorRegistry` (`SupportedExecutors`, `Lookup`, `Execute`) and
  optional `Closer` interfaces to the executor SPI.
- Add `CompositeExecutor` that unions `SupportedExecutors`, dispatches `Execute`
  to the owning source, and closes sources implementing `Closer`.
- Change `worker.Options.Executors` and `TaskWorker.executors` to
  `executor.ExecutorRegistry` (source-compatible with `*BuiltinExecutor`).
- Track the last advertised executor set in `TaskWorker`; the heartbeat tick
  probes `Heartbeat` before refreshing executors. A DEAD or unknown identity
  self-fences (rotating process ID and preserving authoritative taints) and
  re-registers only the live executor set; a live identity refreshes its
  executor set after the heartbeat succeeds.
- Close owned executors during `TaskWorker.Stop()`.

### 3. `ProcessExecutor` (`nib/worker/executor/process`)

- Files:
  - `endpoint.go`: endpoint formatting/parsing, UDS/TCP allocation, short-path
    fallback, and socket directory permissions/cleanup.
  - `plugin.go`: plugin process launch, sanitized child environment, gRPC dial
    with `WaitForReady`, bounded `Handshake`, crash monitor (`cmd.Wait`),
    kill/reap, and socket cleanup.
  - `process.go`: `Config`, `PluginConfig`, `ProcessExecutor` lifecycle
    (`New`, `Start`, `SupportedExecutors`, `Lookup`, `Execute`, `Close`) over a
    live plugin snapshot.
  - `runtime.go`: reverse `RuntimeService` server and capability projection.
  - `convert.go`: `AssignedTask` and `Outcome` protobuf conversions.
- Child environment uses an explicit allowlist plus `PluginConfig.Env` and
  `NIB_EXECUTOR_ENDPOINT`; host secret-bearing environment variables are never
  inherited.
- Each `Execute` invocation starts a dedicated reverse Runtime server on a
  unique host endpoint and passes it via `ExecuteRequest.runtime_endpoint`.
- Context cancellation triggers `Cancel`; `Runtime.PauseRequested()` closure
  triggers `Pause` (and `RuntimeService.WatchPause`).
- On child exit, close the gRPC connection, remove the socket, mark the plugin
  dead, and remove the instance from the live plugin list so its executors
  disappear immediately.
- Normalize every configured socket directory to an absolute path before
  creating the socket directory, allocating paths, or applying the Unix socket
  length fallback; this applies to both the forward plugin endpoint and the
  reverse Runtime endpoint.
- Keep cooperative Pause delivery pending until the plugin returns
  `Accepted=true` or the execution terminates. Retry rejected/errored Pause
  RPCs from a cancellable goroutine with bounded backoff (10ms..250ms) so the
  execution loop continues to process cancellation, plugin exits, and terminal
  stream events.

### 4. Worker CLI (`cmd/nib/worker_cmd.go`)

- Add repeatable `--executor-plugin` (plus `SOFA_WORKER_EXECUTOR_PLUGINS`
  comma-separated fallback), `--executor-socket-dir`, and
  `--executor-handshake-timeout` flags.
- Start configured `ProcessExecutor` instances before constructing the worker,
  log non-fatal plugin startup/handshake failures, and compose the builtin and
  process registries into `executor.CompositeExecutor`.
- The registry registration therefore reports only builtin registrations and
  live process handshakes.

### 5. `cmd/sofa-executor` skeleton

- Listens on `NIB_EXECUTOR_ENDPOINT` (or `--listen`) over UDS/TCP.
- Serves `ExecutorPlugin` with handshake advertising
  `sofa.merge.v1` and `sofa.worker.v1`.
- `Execute` validates the requested executor, looks up an optional registered
  handler, and returns gRPC `Unimplemented` when no slice-212 handler is wired.
- `Cancel`/`Pause` are handled over an active-execution map; graceful signal
  shutdown stops the server.

### 6. Tests (`nib/worker/executor/process/*_test.go`)

- Protocol/ProcessExecutor tests using the test binary re-exec helper plugin:
  - Real handshake yields sorted `SupportedExecutors` and routes an execution
    through the stream to a terminal `Outcome`.
  - Handshake failure, handshake timeout, and startup failure exclude executors
    and leave no zombie/reaped child or socket.
  - Child crash after handshake removes executors and reaps the process.
  - Reverse Runtime round-trip covers `Describe`, `SaveCheckpoint`, `EmitEvent`,
    `PutArtifact`/`GetArtifact`, `AnswerDecision`, `WatchPause`/`Pause`, and
    asserts no raw secrets are in `Describe` or `AssignedTask`.
  - Worker integration verifies heartbeat re-registration after executor loss
    and `Stop()` reaps plugin children, including a retired identity combined
    with plugin loss that must rotate and register only surviving executors,
    plus retired/unknown-ID liveness-before-refresh unit coverage.
  - Endpoint coverage includes relative socket directories for both forward and
    reverse endpoints, and the real `cmd/sofa-executor` binary handshake test
    runs with both absolute and relative `SocketDir` values.
  - Cooperative pause coverage includes an early pause requested before the
    helper plugin registers the active execution, asserting eventual pause
    acceptance and successful terminal outcome.
  - Platform-specific process reaping verification uses the Unix zombie/PID
    check and a bounded Windows process-handle wait (`OpenProcess` +
    `WaitForSingleObject`).
  - Heterogeneous scheduling test uses the real `nib/actor/registry/domain`
    placement engine + `nib/server.Dispatcher` with two workers
    (`r42.demo.v1` only vs handshake-backed `sofa.worker.v1`), asserting
    `Rejections.UnsupportedExecutor` increments, `start_task` reaches only the
    capable worker, and the plugin completes the task.
- `cmd/sofa-executor` test builds the binary, launches it through
  `ProcessExecutor`, asserts the exact handshake executors, and asserts the
  skeleton `Execute` returns `Unimplemented`.

## File Change List

- Create `proto/nib/executor/v1/executor.proto`
- Create `pkg/nibexecutor/v1/executor.pb.go`, `executor_grpc.pb.go`
- Create `nib/worker/executor/composite.go` (`ExecutorRegistry`, `ExecutorCloser`,
  `CompositeExecutor`) and `composite_test.go`
- Create `nib/worker/executor/process/{endpoint,plugin,process,runtime,convert}.go`
- Create `nib/worker/executor/process/*_test.go`
- Modify `nib/worker/{types,worker}.go` and add `nib/worker/executor_registry_test.go`
- Modify `cmd/nib/worker_cmd.go`
- Create `cmd/sofa-executor/main.go` and `cmd/sofa-executor/main_test.go`
- Update `tests/arch/testdata/nib_dependency_snapshot.json`
- Create `specs/209-process-executor-uds-grpc-spi-and-sofa-executor-skeleton/{spec,plan,tasks,summary}.md`
- Create `/.sofa/artifacts/summary.md`

## Risk Mitigation

- **Zombie processes**: every `cmd.Start` pairs with a single `cmd.Wait`
  goroutine; stop paths send SIGINT, wait up to `ShutdownTimeout`, then kill and
  wait for the reap channel before returning.
- **UDS path length**: allocate short `/tmp/nibexec-*` paths by default and fall
  back to loopback TCP if a configured socket directory would exceed the Unix
  socket path limit. Relative socket directories are made absolute before
  allocation and length evaluation.
- **Secret leakage**: explicit child env allowlist; no `Secrets` method on
  reverse RuntimeService; `Describe` exposes only ephemeral LLM proxy capability
  metadata.
- **Stale routing and fencing**: routing is rebuilt from alive, handshaken
  plugin instances on every add/exit; worker heartbeat probes liveness before
  refreshing the advertised executor set so retired or unknown identities
  self-fence instead of repeatedly re-registering a dead ID.
- **Early pause ordering**: cooperative pause is retried with bounded backoff
  until accepted or execution end, preventing an early Pause that arrives
  before plugin execution registration from being silently dropped.
- **Lint complexity gates**: split endpoint, handshake, stream, runtime, and
  worker refresh helpers into small functions to keep `funlen <= 80` and
  `gocognit <= 30` without `//nolint` suppression.

## Verification

1. `go test ./nib/worker/executor/... ./nib/worker/... -count=1`
2. `go build ./cmd/nib ./cmd/sofa-executor`
3. `go list -deps ./cmd/nib | grep -v '^$' | grep 'github.com/lonegunmanb/sofa/internal'` (must be empty)
4. `go run ./cmd/nibboundary ./nib/...`
5. `go run ./scripts/check-go-quality.go`
