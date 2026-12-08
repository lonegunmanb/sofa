# Plan: Slice 133 — Tool Out-of-Band Result IPC and Security Fencing

**Feature**: `specs/133-tool-result-ipc-and-security-fencing/`
**Spec**: [spec.md](./spec.md) · **Research**: [research.md](./research.md) ·
**Data model**: [data-model.md](./data-model.md) · **Contracts**: [contracts/](./contracts/) ·
**Tasks**: [tasks.md](./tasks.md)

## 1. Approach

Bottom-up, one package at a time, each step Red → Green:

1. **Pure primitives first** (`capped_buffer.go`, `ipc.go`). These carry the security invariants and
   are testable with a temp directory and no container.
2. **Engine capability** (`StreamingEngine`, `ExecStream`) second, because slice 134 needs it and
   because the capped buffer must exist before any engine can tee into it.
3. **Executor** third: option plumbing, reserved-key denial, per-call channel, dual-mode extraction.
4. **Topology last**: `session`, then `worker/runner`, then `action "tool"`, then
   `worker/daemon`, then `trap "probe"`. Each of those is a thin adapter over the executor and gets
   its own error-message assertions so a drift is caught at the boundary.

No layer reaches up: `internal/tool/runtime` never imports `internal/worker`, `internal/session` or
`internal/action`.

## 2. Security invariants and where each is enforced

| # | Invariant | Enforcement point |
|---|---|---|
| 1 | Channel is workspace-external (`/.sofa/tool-ipc`) | `SessionMountLayout.ToolIPCDir`, `NodeContainerSpec.{Work,QCToolIPCDir}`, `toolActionToolIPCDir` (always under `os.MkdirTemp`, never under `req.WorkDir`) |
| 2 | Work/QC role split | `workToolIPCDir` / `qcToolIPCDir` siblings, `NodeWorkToolIPCDir` / `NodeQCToolIPCDir` container paths |
| 3 | 128-bit unguessable call dir | `newToolIPCCallDirName` → `call-<hex(16 bytes)>` |
| 4 | `os.OpenRoot` + `O_NOFOLLOW\|O_NONBLOCK`, `Nlink == 1`, `4 MiB` `LimitReader` | `perCallResultChannel.ReadResult` (`ipc_unix.go` / `ipc_windows.go`) |
| 5 | `4 MiB + 1` `cappedBuffer` | `NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)` in `PodmanEngine`, `HostEngine`, `defaultActionContainerExec` |
| 6 | `(?i)^SOFA_TOOL_` env reservation | `IsReservedToolEnvKey` + `materializeExternalToolEnv`; action layer keeps its existing `SOFA_` prefix guard and never reads `EnvRefs` |
| 7 | Fail-closed dual mode | `Executor.resolveToolStdout`: channel-used wins, malformed/truncated is a hard error |
| 8 | Split-secret streaming redaction | delivered by slice 134 on top of `ExecutorOptions.Redactor` introduced here |

## 3. File-by-file plan

### Phase 1 — primitives

- `internal/sandbox/runtime/capped_buffer.go` + `capped_buffer_test.go`:
  `DefaultMaxCapturedStdioBytes`, `CappedBuffer` (bounded, `Truncated()` when `Len() > limit-1`),
  `EnsureCapturedStdioBuffer`, `NewSafeStreamWriter` (a dead live consumer must never kill a tool).
- `internal/tool/runtime/ipc.go`, `ipc_unix.go`, `ipc_windows.go` + tests: constants,
  `IsReservedToolEnvKey`, `openPerCallResultChannel`, `perCallResultChannel.{HostDir,TargetPath,Close,ReadResult}`,
  `ScrubToolIPCDir`, `RestrictHostToolIPCDir`, `restoreToolIPCDirPerms`.
  Tests: 128-bit name shape, perms per mode, symlink/FIFO/hardlink/oversize rejection, `used`
  semantics, scrub of a non-root-created `0o755` leftover.

### Phase 2 — engine

- `spec.go`: `StreamingEngine` interface, `WithExecOutputStreams`, `ExecOutputStreamsFromContext`.
- `podman.go` / `host.go` / `dispatch.go`: `Exec` delegates to `ExecStream(..., nil, nil)`; the
  streaming path tees `io.MultiWriter(cappedBuffer, NewSafeStreamWriter(stream))` and keeps
  `cmd.WaitDelay = 2 * time.Second`.
- Tests in `stream_exec_test.go`: live-chunk-before-exit, exit-code/cancellation parity, teeing into
  capture **and** live writers, buffered-runner fallback, bounded capture at the `+1` sentinel,
  dispatch routing, ctx round trip, dead-consumer tolerance.

### Phase 3 — executor

- `executor.go`: `ExecutorOptions.{HostToolIPCDir,ContainerToolIPCDir,MaxToolResultBytes,Redactor}`,
  per-call channel open/inject/close, `resolveToolStdout` dual mode, `scrubErrorText`,
  `attachToolOutputStreams` (consumed by 134).
- `compiler.go`: atomic write of the result path.
- `executor_ipc_stream_test.go`: reserved env rejection, out-of-band wins over stdout, cleanup,
  truncated stdout rejection, symlink/oversize payload rejection, trailing-line flush.

### Phase 4 — topology

- `internal/session` (`gates.go`, `runner.go`, `protocol_tools.go`) — observer wiring (see 134 for the
  emission assertions), plus QC event sink so `RunQCPhase` binds `OnEvent`.
- `internal/worker/runner`: `<execRoot>/tool-ipc/{work,qc}` at `0o711` in non-host mode,
  `ScrubToolIPCDir` before each phase (fail-closed), executor options, `MountLayout.ToolIPCDir`.
- `internal/action/runtime/tool_handler.go`: `ContainerRunRequest.ToolIPCDir`, per-call outer dir,
  `toolActionMergeToolResultPath` (only the reserved key survives), updated env assertions that prove
  exact isolation after stripping the reserved key.
- `internal/worker/daemon`: `OneShotContainerRunner` forwards `ToolIPCDir` and caps its buffers.
- `internal/trap/runtime`: two new classification markers.

## 4. Validation

```
gofmt -l internal cmd
go vet ./...
go test ./internal/sandbox/runtime/... ./internal/tool/runtime/... ./internal/action/runtime/... \
        ./internal/trap/runtime/... ./internal/worker/... ./internal/session/... -count=1
go vet -tags=integration ./internal/action/runtime/ ./internal/tool/runtime/
go run ./scripts/check-go-quality.go
```

## 5. Risks and mitigations

| Risk | Mitigation |
|---|---|
| `os.Root` API surface differs on the minimum supported Go | Verified against the pinned toolchain: `Mkdir`, `Chmod`, `Lstat`, `OpenRoot`, `OpenFile`, `Open`, `RemoveAll` all exist |
| A container tool writes the result as a non-root user | Outer `0o711`, call dir `0o777` in container mode |
| `EnvRefs` leaking through the out-of-band channel | Action layer never parses `EnvRefs`; the test asserts the reserved key is the only addition |
| `BuildRunArgs` fatal on an unset channel | `nodeContainerRoleMounts` filters empty sources |
| Overwriting an unrelated file | Payload is written into a fresh 128-bit directory, never by path substitution |
