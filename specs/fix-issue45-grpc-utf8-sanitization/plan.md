# Implementation Plan: Sanitize invalid UTF-8 process output before gRPC RunTurn marshaling (Issue #45)

**Feature Directory**: `specs/fix-issue45-grpc-utf8-sanitization/`

## Approach

Three layered defenses, each independently testable:

1. **Capture boundary (`internal/sandbox/runtime`)** — the only place raw process bytes enter the
   host. A new pure file `utf8.go` owns `SanitizeProcessOutput` and the unexported
   `newExecResult` / `newGatekeeperFailure` normalizers. `PodmanEngine.ExecStream`,
   `HostEngine.ExecStream`, `PodmanEngine.runGatekeeper` / `execGatekeeper`, and
   `HostEngine.RunGatekeepers` build their results through them. `appendGatekeeperResult`
   sanitizes the truncated `OutputTail`.

2. **Prompt formatting (`internal/worker/runner`)** — `formatGatekeeperFailurePrompt` sanitizes
   every field it renders. This keeps a caller-supplied or plugin-supplied `GatekeeperFailure`
   (e.g. from an arbitration/merge path) from injecting invalid bytes into a rework prompt.

3. **gRPC client boundary (`internal/harness/runtime`)** — a new
   `sanitizeHostTurnFrame` walks the outgoing `HostTurnFrame` oneof and sanitizes
   `StartTurnRequest.{session_id,turn_id,prompt}`, `PreToolUseDecision.{hook_call_id,deny_reason,
   additional_context}`, `PostToolUseAck.hook_call_id`, and
   `InvokeHostToolResponse.{tool_call_id,text_result_for_llm,handler_error}`. It runs inside the
   existing `sendFrame` closure, so every frame of the bidirectional stream is covered by one
   choke point and mutation is safe (frames are send-only).

`internal/harness/runtime` already imports `internal/sandbox/runtime` (see `exec_runner.go`), so the
shared helper introduces no new dependency edge and no import cycle.

## UTF-16LE heuristic

`SanitizeProcessOutput` attempts a whole-string UTF-16LE decode only when the byte length is even
(or one trailing NUL terminator is present), at least half of the code units have a zero high byte
(ASCII-range text — a big-endian payload has zero *low* bytes and is rejected), and NUL code units
are a minority (padding only, never the body). `utf16.Decode` maps unpaired surrogates to `U+FFFD`,
so the decoded text is always valid UTF-8. Anything else falls back to `strings.ToValidUTF8` after
dropping trailing NUL padding, so plain text and UTF-8 output stay byte-identical.

## Files

- `internal/sandbox/runtime/utf8.go` (new): `SanitizeProcessOutput`, `decodeUTF16LE`,
  `newExecResult`, `newGatekeeperFailure`.
- `internal/sandbox/runtime/utf8_test.go` (new): Tier 1 helper + engine tests.
- `internal/sandbox/runtime/podman.go`: `ExecStream` returns `newExecResult(...)`;
  `runGatekeeper` / `execGatekeeper` return `newGatekeeperFailure(...)`.
- `internal/sandbox/runtime/host.go`: `ExecStream` returns `newExecResult(...)`;
  `RunGatekeepers` returns `newGatekeeperFailure(...)`.
- `internal/sandbox/runtime/spec.go`: `appendGatekeeperResult` sanitizes name + `OutputTail`.
- `internal/worker/runner/worker_runner.go`: `formatGatekeeperFailurePrompt` sanitizes rendered
  fields.
- `internal/worker/runner/export_test.go`: `FormatGatekeeperFailurePromptForTest` test hook.
- `internal/worker/runner/gatekeeper_prompt_utf8_test.go` (new): Tier 1 prompt tests.
- `internal/harness/runtime/utf8.go` (new): `sanitizeHostTurnFrame`.
- `internal/harness/runtime/client.go`: `sendFrame` sanitizes before `stream.Send`.
- `internal/harness/runtime/grpc_utf8_test.go` (new): Tier 1 `bufconn` gRPC round-trip proving the
  `RunTurn` prompt, host tool result and pre-tool-use decision marshal cleanly.

## Testing (Red → Green → Refactor)

1. Red: write `utf8_test.go`, `gatekeeper_prompt_utf8_test.go`, and `grpc_utf8_test.go`. They fail
   to compile until `SanitizeProcessOutput` / the test hook exist, and the gRPC test reproduces
   `grpc: error while marshaling: string field contains invalid UTF-8` once the helper exists but
   is not wired.
2. Green: add `utf8.go` helpers, wire the capture boundary, prompt formatter, and `sendFrame`.
3. Refactor: keep sanitization in the two chokepoints (`newExecResult` / `newGatekeeperFailure`,
   `sendFrame`), reuse `SanitizeProcessOutput` everywhere, and do not duplicate UTF-16 logic.

## Risks

- UTF-16LE detection could misread binary output containing many zero high bytes as text. The
  heuristic requires a zero *high* byte in at least half the code units and rejects payloads whose
  code units are mostly NUL, which excludes big-endian text and NUL runs.
- Sanitizing in `sendFrame` mutates frames. Frames are created immediately before `Send` and never
  read afterwards, so this is safe under the existing `sendMu`.
