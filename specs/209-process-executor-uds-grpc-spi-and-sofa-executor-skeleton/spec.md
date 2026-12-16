# Feature Specification: Slice 209 — Local UDS + gRPC Executor Plugin SPI, `ProcessExecutor`, and `cmd/sofa-executor` Skeleton

## Summary

Implement the Stage 13 section 3.2 minimal `ProcessExecutor` path so a standalone
`nib worker` (which must never import `sofa/internal/...`) can launch external
executor plugin binaries over a host-local endpoint, perform a real gRPC
`Handshake()`, advertise only the executors proven by that handshake, route
assigned tasks to the owning plugin, execute them over a server-streaming
`Execute` RPC, and expose the worker's `Runtime` capabilities to the plugin via
a reverse `RuntimeService` on another host-local endpoint. Add the
`cmd/sofa-executor` thin plugin binary skeleton that advertises
`sofa.worker.v1` and `sofa.merge.v1` until slice 212 wires the real business
executors.

## User Stories

### US1 — Local UDS + gRPC executor plugin protocol (`pkg/nibexecutor/v1`)

As a `nib` worker and external executor author, I share a versioned protobuf
contract for local plugin execution and host-mediated runtime capabilities.

**Acceptance criteria**:
- `proto/nib/executor/v1/executor.proto` defines `ExecutorPlugin` with
  `Handshake`, server-streaming `Execute`, `Cancel`, and `Pause`.
- `HandshakeResponse` reports the plugin identity, protocol version, and the
  exact `supported_executors` identifiers the plugin can serve right now.
- `ExecuteRequest` carries the `AssignedTask` (identity, fenced fields, and
  opaque JSON task spec) plus the reverse Runtime callback endpoint; the stream
  returns heartbeat, progress, or a terminal `Outcome`.
- `RuntimeService` is hosted by the `nib worker` over a per-execution local
  endpoint and exposes `Sandboxes`, `LLMProxy`, `Sessions`, `Artifacts`,
  `Checkpoints`, `Events`, `Decisions`, and pause capabilities.
- Raw resolved secret values never cross gRPC: `AssignedTask` contains only
  logical `SecretRef{Name, Source, Scope}` values inside `spec_json`, and the
  reverse Runtime contract deliberately omits any raw secret accessor. Only
  non-secret capability descriptors (for example the ephemeral LLM proxy UDS
  path and one-attempt virtual token from slice 211) may be returned.
- `pkg/nibexecutor/v1/*.pb.go` is generated from the proto with pinned
  `protoc`, `protoc-gen-go`, and `protoc-gen-go-grpc` versions.

### US2 — `ProcessExecutor` launch, real handshake, crash reaping, and reverse Runtime proxy

As a `nib worker` operator, I configure local executor plugin binaries and the
worker advertises only executors that actually completed a live handshake.

**Acceptance criteria**:
- `nib/worker/executor/process` provides a `ProcessExecutor` that launches each
  configured plugin binary with a host-allocated local endpoint (Unix domain
  socket on Unix; loopback TCP fallback on Windows or when a UDS path is too
  long), dials it with gRPC, and calls `Handshake()` under a bounded timeout.
- Configured socket directories (including relative `--executor-socket-dir`
  values) resolve to absolute paths before allocation and Unix socket path
  length checks, so both the plugin endpoint and reverse Runtime endpoint use
  the `unix:///absolute/path.sock` protocol form.
- `SupportedExecutors()` is derived exclusively from successful live handshakes;
  it is sorted, deduplicated, and never includes statically configured names.
- Startup failure, handshake error, handshake timeout, empty advertised list,
  or a child crash excludes the plugin's executors from `SupportedExecutors()`
  and kills/reaps the child process (no zombie process, no leftover socket).
  Unix tests verify PID disappearance plus zombie absence; Windows verifies
  termination with a bounded process-handle wait.
- A crash after a successful handshake removes that plugin's executors from
  routing; the worker heartbeat loop re-registers with the registry whenever the
  advertised executor set changes. The liveness Heartbeat runs before any
  executor-set refresh so a DEAD or unknown identity self-fences, preserves
  authoritative taints, rotates its process ID, and registers only the current
  live executor set.
- `ProcessExecutor.Execute` starts a per-execution reverse `RuntimeService`
  server on a host UDS/TCP endpoint, passes the endpoint to the plugin, forwards
  checkpoints, events, artifact put/get, decisions, and pause signals to the
  task's `executor.Runtime`, converts the streamed terminal `Outcome`, and maps
  host cancellation/pause to `Cancel`/`Pause` RPCs. A pause requested before
  the plugin registers the active execution remains pending until the plugin
  accepts it or the execution ends, retrying with bounded backoff while host
  cancellation and terminal events continue to be processed.
- The worker `Options.Executors` accepts a composite registry that aggregates
  `BuiltinExecutor` and `ProcessExecutor` sources; `TaskWorker.Stop()` closes
  owned executor resources and reaps plugin child processes.

### US3 — `cmd/sofa-executor` thin plugin skeleton

As the `sofa` repository owner, I can build a thin standalone executor plugin
binary that participates in the new protocol without leaking `sofa/internal`
into `nib`.

**Acceptance criteria**:
- `go build ./cmd/sofa-executor` and `go build ./cmd/nib` succeed;
  `go list -deps ./cmd/nib` contains zero `github.com/lonegunmanb/sofa/internal/...`.
- `cmd/sofa-executor` listens on `NIB_EXECUTOR_ENDPOINT` (or `--listen`),
  serves `ExecutorPlugin`, and its handshake advertises exactly
  `["sofa.merge.v1", "sofa.worker.v1"]`.
- `Execute` is an explicit dispatch skeleton: unknown executors are rejected and
  unimplemented handlers return gRPC `Unimplemented` with a clear message until
  slice 212 registers the real `sofa.worker.v1` / `sofa.merge.v1` handlers.
- `Cancel` and `Pause` are wired to active execution tracking, and graceful
  signal shutdown stops the gRPC server.

### US4 — Heterogeneous two-worker `SupportedExecutors` routing integration test

As a Stage 13 reviewer, I can observe that two heterogeneous workers are routed
strictly by their handshake-derived `SupportedExecutors`.

**Acceptance criteria**:
- A worker that registered only `r42.demo.v1` never receives a
  `sofa.worker.v1` task.
- A placement attempt for `sofa.worker.v1` when only the `r42.demo.v1` worker is
  available reports `PlacementRejections.UnsupportedExecutor` incremented.
- When a second worker completes a real plugin handshake for `sofa.worker.v1`,
  the dispatcher claims a slot on that worker, sends `start_task` only to it,
  and the ProcessExecutor-backed plugin completes the task, including a
  reverse-Runtime checkpoint/event round-trip.

### US5 — Quality gates, boundaries, and isolation

As a Stage 13 gatekeeper, I can verify the slice passes all gates without
touching parallel sibling scopes.

**Acceptance criteria**:
- `go run ./cmd/nibboundary ./nib/...` and `go run ./scripts/check-go-quality.go`
  pass, including `gofmt`, `go vet ./...`, `golangci-lint` with
  `funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`,
  `bodyclose`, `durationcheck`, and `nolintlint`, plus `go test ./... -count=1`.
- No files under `nib/actor/registry/**`, `nib/sched/**`, `nib/llmproxy/**`, or
  `nib/sandbox/runtime/**` are modified.
- No production test backdoors (for example `FAKE_GPU`) are introduced, and no
  `sofa/internal`, HCL, `golden`, `cty`, or Git dependencies enter `nib/`.

## Non-Goals

- No cross-language container-level `OCIExecutor`.
- No concrete `sofa.worker.v1` or `sofa.merge.v1` business execution logic
  (slice 212 owns that and replaces the skeleton dispatch).
- No changes to `ProcessRegistryActor` scheduling, `nib/sched`, `nib/llmproxy`,
  or `nib/sandbox/runtime`.
- No re-implementation of secret resolution (slice 208) or the host LLM proxy
  gateway (slice 211).

## Key Entities

- `ExecutorPlugin` gRPC service (`Handshake`, `Execute`, `Cancel`, `Pause`).
- Reverse `RuntimeService` gRPC service (`Describe`, `SaveCheckpoint`,
  `EmitEvent`, `PutArtifact`, `GetArtifact`, `AnswerDecision`, `WatchPause`).
- `nib/worker/executor/process.ProcessExecutor` and its plugin instances.
- `nib/worker/executor.CompositeExecutor` and `ExecutorRegistry`/`Closer` SPIs.
- `cmd/sofa-executor` skeleton server and endpoint contract
  (`NIB_EXECUTOR_ENDPOINT`).
