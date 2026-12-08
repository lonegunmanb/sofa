# Spec: Slice 133 — Tool Out-of-Band Result IPC and Security Fencing

**Feature**: `specs/133-tool-result-ipc-and-security-fencing/`
**Blueprint**: `docs/stage9/133-tool-result-ipc-and-security-fencing.md`
**Design**: `docs/stage9/tool-out-of-band-ipc-and-stream-separation-design.md` §2, §3
**Depends on**: slice `132` (four-harness install parity). **Enables**: slice `134`.

## 1. Problem statement

Custom tools (`go_tool` / `external_tool`) returned their structured result on `stdout`. That design
couples machine-readable payload with human-readable log stream, which forces three bad choices:

1. Any `stdout` noise from a runtime or a wrapped CLI corrupts the payload;
2. The whole result must be buffered before it can be parsed, so a runaway tool can OOM the worker;
3. There is no place for a secret-scrubbed live log stream, because `stdout` is the payload.

Slice 133 moves the payload to a workspace-external, per-call, unguessable channel
(`SOFA_TOOL_RESULT_PATH`) and fences it with eight defense-in-depth invariants. `stdout`/`stderr`
become a pure log stream, which slice 134 can then stream live.

## 2. User stories

- **US1 — Noise-immune results**: as a workflow author a `go_tool` that prints progress chatter to
  `stdout` still returns its structured result, because the result travels on the out-of-band channel.
- **US2 — No result smuggling in the work tree**: as a reviewer I can assert a tool can never write
  its result inside `/workspace`, so `.git` stays clean and a QC diff never sees tool internals.
- **US3 — Fail-closed**: as an operator a tool that writes neither the channel nor a well-formed
  payload is a *failure*, never a silently-accepted empty result.
- **US4 — Bounded memory**: as a worker owner a tool that prints gigabytes only ever costs
  `4 MiB + 1` of capture per stream.
- **US5 — Reserved namespace**: as a security reviewer a workflow author can never declare
  `SOFA_TOOL_RESULT_PATH` themselves; a colliding `env` key is a permanent error.

## 3. Functional requirements

- **FR-001** `internal/tool/runtime/ipc.go` defines `ToolResultPathEnv = "SOFA_TOOL_RESULT_PATH"`,
  `ReservedToolEnvPrefix = "SOFA_TOOL_"`, `DefaultMaxToolResultBytes = 4 << 20`,
  `ContainerToolIPCDir = "/.sofa/tool-ipc"`, `ContainerToolIPCMountPerm = 0o711`,
  `HostToolIPCRootPerm = 0o700`.
- **FR-002** `IsReservedToolEnvKey(key)` is case-insensitive over the `SOFA_TOOL_` prefix.
- **FR-003** `openPerCallResultChannel(hostToolIPCDir, containerToolIPCDir, hostMode, maxResultBytes)`
  creates one `call-<128-bit hex>` directory under the host root (mode `0o777` for a container call,
  `0o700` for a host call) and returns a `perCallResultChannel` whose `TargetPath()` is the value
  exported as `SOFA_TOOL_RESULT_PATH` (container path when `ContainerToolIPCDir` is set, else the
  host path). An empty host root returns `(nil, nil)` in container mode and a private throw-away root
  in host mode.
- **FR-004** `perCallResultChannel.ReadResult()` opens `result.json` with `os.OpenRoot` +
  `O_NOFOLLOW|O_NONBLOCK`, requires `Nlink == 1`, rejects symlinks (`ELOOP`), FIFOs and hard links,
  caps the read with `io.LimitReader(maxResultBytes)` and reports `used=false` only for
  `fs.ErrNotExist`.
- **FR-005** Every result-path error marks the channel as used, so a tool can never hide a
  malformed/oversized/escaping payload by also being silent on `stdout`.
- **FR-006** `ExecutorOptions` gains `HostToolIPCDir`, `ContainerToolIPCDir`,
  `MaxToolResultBytes` and `Redactor`; `Executor.Invoke` opens one channel per call, injects the
  single reserved key, and closes/removes the call directory when the call returns.
- **FR-007** `materializeExternalToolEnv` rejects a workflow-declared key matching
  `(?i)^SOFA_TOOL_` with `tool environment key %q is reserved by sofa runtime`.
- **FR-008** Dual mode, fail-closed: when the channel was used the payload is authoritative; a
  malformed payload fails with `%s_tool %s invalid out-of-band result: %v`; when the channel was not
  used the legacy `stdout` JSON path still applies but stdout over
  `DefaultMaxCapturedStdioBytes` fails with
  `%s_tool %s stdout exceeds maximum captured size of %d bytes without SOFA_TOOL_RESULT_PATH`.
- **FR-009** `internal/sandbox/runtime/capped_buffer.go` introduces
  `DefaultMaxCapturedStdioBytes = 4 << 20`, `NewCappedBuffer(limit)`, `EnsureCapturedStdioBuffer`
  and `NewSafeStreamWriter`; `PodmanEngine.Exec`, `HostEngine.Exec` and
  `OneShotContainerRunner`'s `defaultActionContainerExec` use `NewCappedBuffer(4 MiB + 1)` so the
  `+1` sentinel byte proves truncation.
- **FR-010** `SessionMountLayout.ToolIPCDir` and `NodeContainerSpec.{WorkToolIPCDir,QCToolIPCDir}`
  mount the channel outside the workspace; `nodeContainerRoleMounts` filters an empty source so an
  unset channel never breaks `BuildRunArgs`.
- **FR-011** `ScrubToolIPCDir(hostDir, hostMode)` restores per-call directory permissions and removes
  every leftover before an attempt starts; `RestrictHostToolIPCDir(dir)` applies the Windows
  `PROTECTED_DACL` in host mode only.
- **FR-012** `action "tool"` creates its own outer `0o700` temp dir plus an inner `ipc` dir
  (`0o700` host / `0o711` container), injects only `SOFA_TOOL_RESULT_PATH` into the already-cloned
  action env, forwards `ToolIPCDir` on `ContainerRunRequest`, and never reads `req.EnvRefs`.
- **FR-013** `probeToolOutputViolationMarkers` gains `"invalid out-of-band result: "` and
  `"stdout exceeds maximum captured size"`, so a malformed probe payload classifies as
  `ErrProbeOutput` rather than an invocation failure.
- **FR-014** The compiler writes `SOFA_TOOL_RESULT_PATH` atomically: `CreateTemp` → `Chmod 0o644` →
  encode → `Close` → `Rename` onto `result.json`.

## 4. Non-functional requirements

- **NFR-001** Zero changes to `internal/actor/*`.
- **NFR-002** Zero signature changes to `ContainerExecFunc`, `ToolExecFactory`,
  `ContainerRunResult` and `ToolExecFactory`.
- **NFR-003** No new dependency; `os.Root` is standard library.
- **NFR-004** Tier 1 tests only for the security invariants; the real-container escape matrix stays
  behind `//go:build integration`.

## 5. Out of scope

Live log streaming (slice 134), any change to `internal/server`, `internal/cli` and `web/`.
