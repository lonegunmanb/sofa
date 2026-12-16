# Slice 227 Implementation Plan

## Constraints

- All production changes stay in the Codex plugin packages listed in the blueprint.
- Every new/modified production Go function stays within `funlen <= 80` and `gocognit <= 30`; no `//nolint` bypasses.
- Keep session lifecycle and `hookTrustHash`/`CODEX_HOME` symlink canonicalization untouched.
- Strict Red → Green → Refactor: add failing tests first, then implement the minimal code.

## File-Level Work

1. `internal/appserver/protocol.go`
   - Extend `InitializeCapabilities` with `OptOutNotificationMethods`.
   - Add `TurnSteerParams`.
   - Introduce `TokenUsageBreakdown`, dual-label `TokenUsageState`, and `EffectiveLast` / `EffectiveModelContextWindow` helpers.

2. `internal/server/config.go`
   - Add `ModelContextWindow` and `ModelAutoCompactTokenLimit` to `codexConfig`.
   - Render them in `writeScalarConfig` and `overrideArgs`.
   - Add option resolution helpers for request fields and integer/numeric-string `harness_options_json` fallbacks, plus `stream_raw_reasoning_deltas` parsing.

3. `internal/serverproto/proto.go`
   - Add `Category`, `CommandPreview`, `ExitCode`, and `HasExitCode` to control-socket `Request` and `Response`.

4. `internal/bridge/hook.go`
   - Classify tool category, extract command preview from string or string-array commands, and extract exit codes from `tool_response`.
   - Send the new fields on pre/post control requests.
   - Forward non-empty `PostToolUseAck.additionalContext` as `hookSpecificOutput.additionalContext`.

5. `internal/server/server.go` and `internal/server/bridge.go`
   - Report new capabilities.
   - Store configured window/limit and native-auth mode on each session.
   - Map control category/preview/exit-code fields into harness frame requests.
   - Carry `PostToolUseAck` through `turnRouter` so synchronous hook calls return `additionalContext`.
   - Add main-thread usage handling, pressure calculation, compaction state/fence, reasoning summary/complete mapping, and initialize opt-out.

6. Tests
   - `internal/server/config_test.go`: window/limit render and override-args test plus option parsing.
   - `internal/server/server_test.go` and `internal/server/fakecodex_test.go`: pressure (camel/snake/non-main/272K), compaction fence, initialize opt-out capture.
   - `internal/bridge/bridge_test.go`: PostToolUse additional context, clean PreToolUse allow, EXEC category/command preview/exit code.

## QC Repair Round 1

1. `internal/appserver/protocol.go`
   - Decode pinned `ThreadItem.summary` and `ThreadItem.content` arrays.
   - Add `ThreadItem.ReasoningText()` with legacy `text` preserved and `content`/`summary` fallbacks for completed reasoning events.

2. `internal/appserver/client.go`
   - Add `ErrCallSuppressed` and `CallLocked`, which acquires the client writer lock before consulting an admission predicate and writing the frame, keeping the caller fence held through the write.

3. `internal/bridge/hook.go`
   - Treat JSON `null` as absent in `parseJSONInt32` for both `exit_code` and `exitCode`, while keeping explicit numeric zero.

4. `internal/server/server.go`
   - Filter `contextCompaction` notifications by main thread id while accepting an absent thread id.
   - Serialize compaction transitions with `turn/steer` dispatch using `compactionFence` and `CallLocked`.
   - Replace per-reporter PostToolUse responses with a shared, exactly-once `postToolExchange` keyed by call id, preserving the single host post and reservation-release behavior.
   - Emit completed reasoning events from `ThreadItem.ReasoningText()`.

5. Regression tests
   - `internal/appserver/client_test.go`: writer-lock admission ordering and allowed-write coverage.
   - `internal/bridge/bridge_test.go`: null exit-code spellings and numeric zero.
   - `internal/server/server_test.go`: wire-shaped reasoning, item-first/hook-first PostToolUse context sharing, overlapping compaction/steer fence, and interleaved main/child compaction notifications.

## Verification

```bash
(cd plugins/sofa-harness-codex && go test ./... -count=1)
go run ./scripts/check-go-quality.go
```
