# Tasks: Slice 133 — Tool Out-of-Band Result IPC and Security Fencing

**Feature**: `specs/133-tool-result-ipc-and-security-fencing/`
**Legend**: `TDD` = test written and observed failing before the implementation task that follows it.

## Phase 1 — Bounded capture primitive

- [x] **T001** (TDD) `internal/sandbox/runtime/capped_buffer_test.go`: `CappedBuffer` truncates at the
  limit, reports `Len()`, `Bytes()`, `String()` and `Truncated()`; `EnsureCapturedStdioBuffer` wraps a
  plain writer; `NewSafeStreamWriter` swallows a failing consumer while still reporting `len(p)`.
- [x] **T002** Implement `internal/sandbox/runtime/capped_buffer.go`:
  `DefaultMaxCapturedStdioBytes = 4 << 20`, `NewCappedBuffer`, `CappedBuffer.{Write,String,Bytes,Len,Truncated}`,
  `EnsureCapturedStdioBuffer`, `NewSafeStreamWriter`. (FR-009)

## Phase 2 — Out-of-band channel primitives

- [x] **T003** (TDD) `internal/tool/runtime/ipc_internal_test.go`: constants and
  `IsReservedToolEnvKey` are case-insensitive; `openPerCallResultChannel` yields a `call-<32 hex>`
  name (128-bit), `0o777` call dir in container mode and `0o700` in host mode; an empty host root
  returns `(nil, nil)` in container mode and a private root in host mode; `TargetPath()` prefers the
  container path; `ReadResult` reports `(nil,false,nil)` for an absent file.
- [x] **T004** (TDD) `ipc_special_unix_test.go`: a symlink payload is rejected with `ELOOP`; a hard
  link (`Nlink != 1`) is rejected. `ipc_timeout_unix_test.go`: a FIFO payload fails immediately
  instead of blocking (`O_NONBLOCK`). (FR-004)
- [x] **T005** (TDD) `TestScrubToolIPCDirRemovesEveryLeftover`: a `0o755` call directory created by a
  non-root user is permission-restored and removed; a missing root is not an error. (FR-011)
- [x] **T006** Implement `internal/tool/runtime/ipc.go` + `ipc_unix.go` + `ipc_windows.go`:
  constants, `IsReservedToolEnvKey`, `openPerCallResultChannel`, `perCallResultChannel.{HostDir,TargetPath,Close,ReadResult}`,
  `restoreToolIPCDirPerms`, `ScrubToolIPCDir`, `RestrictHostToolIPCDir`, `newToolIPCCallDirName`.
  (FR-001..FR-005, FR-011)

## Phase 3 — Streaming engine capability

- [x] **T007** (TDD) `internal/sandbox/runtime/stream_exec_test.go`:
  `TestHostEngineExecStreamForwardsLiveChunks` (a chunk is observable before the command exits),
  `TestHostEngineExecStreamPropagatesExitCodeAndCancellation`,
  `TestPodmanEngineExecStreamTeesIntoCaptureAndLiveWriters`,
  `TestPodmanEngineExecStreamFallsBackToBufferedRunner`,
  `TestPodmanEngineExecStreamCapturesBoundedOutput` (the `+1` sentinel survives),
  `TestDispatchEngineExecStreamRoutesByContainerName`,
  `TestExecOutputStreamsContextRoundTrip`, `TestSafeStreamWriterSwallowsFailingWriter`.
- [x] **T008** Implement `StreamingEngine`, `WithExecOutputStreams`,
  `ExecOutputStreamsFromContext` in `internal/sandbox/runtime/spec.go`. (FR-009)
- [x] **T009** Implement `ExecStream` on `PodmanEngine`, `HostEngine` and `DispatchEngine`; `Exec`
  delegates with nil writers; both paths cap capture at `DefaultMaxCapturedStdioBytes + 1` and keep
  `cmd.WaitDelay = 2 * time.Second`. (FR-009)

## Phase 4 — Executor

- [x] **T010** (TDD) `internal/tool/runtime/executor_ipc_stream_test.go`: reserved-key rejection
  (three subtests), out-of-band payload wins over stdout and the call dir is cleaned up, over-cap
  stdout without a channel is rejected, a symlink payload is rejected, an oversize payload is
  rejected, a timeout still flushes the trailing partial line.
- [x] **T011** Add `ExecutorOptions.{HostToolIPCDir,ContainerToolIPCDir,MaxToolResultBytes,Redactor}`
  and the matching `Executor` fields; open/close one channel per `Invoke`. (FR-006)
- [x] **T012** Reject `(?i)^SOFA_TOOL_` keys in `materializeExternalToolEnv` with the frozen message,
  while keeping the reserved-key check active whenever `Env`/`EnvRefs` are present. (FR-007)
- [x] **T013** Implement `resolveToolStdout` dual mode and `scrubErrorText`; apply extraction in both
  the `go` and `external` branches plus `NewPodmanContainerExec`. (FR-008)
- [x] **T014** `internal/tool/runtime/compiler.go`: publish the payload atomically
  (`CreateTemp` → `Chmod 0o644` → encode → `Close` → `Rename`). (FR-014)

## Phase 5 — Topology wiring

- [x] **T015** `internal/tool/runtime/stream.go`: streamer primitives consumed by the executor
  (`WithToolOutputObserver`, `ToolOutputChunk`, `attachToolOutputStreams` call site). (see slice 134)
- [x] **T016** `internal/session`: `GateController.EmitToolOutput`, QC `OnEvent` sink so
  `RunQCPhase` binds the event forwarder, observer injection in `buildCustomAndMCPTools` and
  `WrapCustomTerminateHandler`.
- [x] **T017** `internal/worker/runner`: `<execRoot>/tool-ipc/{work,qc}`, `execRootDirs` membership,
  `0o711` in non-host mode, `ScrubToolIPCDir` before each phase (fail-closed), executor
  `HostToolIPCDir`/`ContainerToolIPCDir`/`Redactor`, `MountLayout.ToolIPCDir` for the work, QC and
  negotiation layouts. (FR-010, FR-011)
- [x] **T018** `internal/worker/runner/node_container.go`: `WorkToolIPCDir`/`QCToolIPCDir` on the
  start params and on `NodeContainerSpec`; `nodeContainerRoleMounts` filters empty sources. (FR-010)
- [x] **T019** (TDD) `internal/action/runtime/tool_handler_test.go`: update the three env assertions to
  prove `SOFA_TOOL_RESULT_PATH` is injected and the remaining env is byte-identical
  (`toolActionStripResultPath`).
- [x] **T020** `internal/action/runtime/tool_handler.go`: `ContainerRunRequest.ToolIPCDir`,
  `toolActionToolIPCDir` (outer `0o700` under `os.MkdirTemp`, inner `ipc` at `0o700` host / `0o711`
  container + `PROTECTED_DACL`), `toolActionMergeToolResultPath` forwarding only the reserved key,
  `containerExec` signature gains `toolIPCDir`. Never reads `req.EnvRefs`. (FR-012)
- [x] **T021** `internal/worker/daemon`: `OneShotContainerRunner.RunOnce` forwards
  `ToolIPCDir: req.ToolIPCDir` into `SessionMountLayout`; `defaultActionContainerExec` uses
  `NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)`. (FR-009)
- [x] **T022** (TDD) `internal/trap/runtime/probe_handler_test.go`: the probe env assertion strips the
  reserved key (`probeTestStripResultPath`) and asserts the rest verbatim.
- [x] **T023** `internal/trap/runtime/probe_handler.go`: `probeToolOutputViolationMarkers` +=
  `"invalid out-of-band result: "` and `"stdout exceeds maximum captured size"`. (FR-013)
- [x] **T024** `internal/action/runtime/action_integration_test.go`: the integration runner's
  `SessionMountLayout` carries `ToolIPCDir: req.ToolIPCDir`; `go vet -tags=integration` is clean.
- [x] **T025** Verify no change reached `internal/actor/*`, `internal/server/*`, `internal/cli/*`,
  `web/*` or `internal/worker/runner/types.go`.

## Verification

- [x] **T026** `gofmt -l internal cmd` reports nothing.
- [x] **T027** `go vet ./...` is clean.
- [x] **T028** `go test ./... -count=1` is green.
- [x] **T029** `go run ./scripts/check-go-quality.go` exits `0`.
