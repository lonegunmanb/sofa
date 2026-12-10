# Feature Specification: Sanitize invalid UTF-8 process output before gRPC RunTurn marshaling (Issue #45)

**Feature Directory**: `specs/fix-issue45-grpc-utf8-sanitization/`

**Issue**: GitHub Issue #45 — `bug(session,runner,grpc): sanitize invalid UTF-8 (e.g. Windows wsl.exe UTF-16LE stderr) before gRPC RunTurn protobuf marshaling`

## Problem

Container exec output and gatekeeper output are captured as raw bytes and decoded with a plain
`string(...)` conversion. Nothing guarantees the bytes are valid UTF-8:

- a containerized tool can emit arbitrary binary on `stderr`;
- on Windows/WSL, `wsl.exe` and other Windows CLIs write diagnostics as **NUL-padded UTF-16LE**;
- `gatekeeperOutputTail` truncates captured output at a byte offset that can split a multi-byte
  rune.

Those strings flow host-side into prompts (`formatGatekeeperFailurePrompt`, gatekeeper pass
summaries) and host tool results, and are then marshaled into protobuf string fields of the
`RunTurn` bidirectional stream (`StartTurnRequest.prompt`, `PreToolUseDecision`,
`InvokeHostToolResponse`, ...). Protobuf rejects invalid UTF-8 on marshal, so the whole turn dies
with `grpc: error while marshaling: string field contains invalid UTF-8` instead of the agent
seeing the gatekeeper failure and repairing it.

## Scope

In scope:

- `internal/sandbox/runtime` — a pure `SanitizeProcessOutput` helper, applied at the capture
  boundary so `ExecResult.Stdout/Stderr`, `GatekeeperFailure` evidence and passed-gatekeeper
  output tails are always valid UTF-8 (and NUL-padded UTF-16LE WSL diagnostics are decoded).
- `internal/worker/runner` — defensive sanitization when formatting a `GatekeeperFailure` into the
  rework prompt.
- `internal/harness/runtime` — defensive sanitization of every free-text field of every host frame
  just before `RunTurn` `stream.Send`, so a bad byte can never break protobuf marshaling again.
- Tier 1 unit tests in all three packages.

Out of scope:

- No changes to `internal/session/**`, `internal/planner/**`, `internal/applyeval/**`,
  `internal/diverge/**` (owned by parallel workers #46/#47).
- No changes to the protobuf schema, the harness plugin protocol, or plugin implementations.
- No changes to suspended Stage 7 Track A (`082`–`093`) IM types.
- No HCL, planner, or DAG behavior changes.

## Requirements

- **FR-1** `SanitizeProcessOutput(s string) string` replaces every invalid UTF-8 byte run with
  `U+FFFD` (`strings.ToValidUTF8(s, "\uFFFD")`) so the result is always valid UTF-8.
- **FR-2** `SanitizeProcessOutput` additionally decodes a whole-string NUL-padded UTF-16LE payload
  (the `wsl.exe` diagnostic shape) into readable text, tolerating one trailing NUL terminator, and
  drops trailing NUL padding. Ambiguous big-endian/binary payloads are not decoded.
- **FR-3** `PodmanEngine.ExecStream` and `HostEngine.ExecStream` return sanitized `ExecResult`
  values on every return path (buffered, streaming, cancelled, spawn failure).
- **FR-4** Every `GatekeeperFailure` returned by `PodmanEngine.RunGatekeepers` /
  `ExecGatekeeper` and `HostEngine.RunGatekeepers` carries sanitized `Name`, `Command`,
  `DirtyFiles`, `Stdout`, and `Stderr`.
- **FR-5** Passed-gatekeeper `GatekeeperRunResult.OutputTail` is sanitized after the byte-offset
  truncation, so a severed rune becomes `U+FFFD` instead of invalid UTF-8.
- **FR-6** `formatGatekeeperFailurePrompt` sanitizes every free-text field it renders, independent
  of the engine boundary.
- **FR-7** `GRPCSession.RunTurn` sanitizes every free-text protobuf field of every outgoing
  `HostTurnFrame` (`StartTurnRequest`, `PreToolUseDecision`, `PostToolUseAck`,
  `InvokeHostToolResponse`) before `stream.Send`, so a `RunTurn` turn and its host tool results
  marshal cleanly.
- **FR-8** Valid UTF-8 / UTF-16LE-free output is preserved byte-for-byte (no behavior change).

## Success Criteria

- Tier 1 tests prove `ExecResult`, `GatekeeperFailure.Stderr`, the gatekeeper prompt, and a real
  in-memory gRPC `RunTurn` stream (including an `InvokeHostToolResponse` tool result and a
  `PreToolUseDecision` deny reason) all carry valid UTF-8 after being fed invalid UTF-8 or
  UTF-16LE bytes, and that `RunTurn` no longer fails with
  `grpc: error while marshaling: string field contains invalid UTF-8`.
- `go run ./scripts/check-go-quality.go` passes.
