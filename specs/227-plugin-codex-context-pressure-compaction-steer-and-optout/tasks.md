# Slice 227 Tasks

## Spec & Exploration

- [x] Read Stage 12b README, anti-amnesia design, and Slice 227 blueprint.
- [x] Map Codex plugin protocol/config/hook/server touchpoints and protobuf fields.

## Tests First (Red)

- [x] Add `TestCodexConfig_ContextWindowAndAutoCompactLimitRenderAndOverrideArgs` and option-resolution coverage.
- [x] Add `TestCodexServer_ContextPressureUsesLastNotTotalAndApplies090Factor` covering camelCase, snake_case, fallback, non-main thread, and 272K guard.
- [x] Add `TestCodexServer_ContextCompactionFenceStartedVsCompleted` with fake app-server compaction gate.
- [x] Add initialize opt-out observation in fake app-server/test coverage.
- [x] Add `TestCodexHookBridge_PostToolUseAdditionalContextAndCleanPreToolAllow` covering categories, command preview, exit code, and clean allow.
- [x] Run plugin tests and confirm the new tests fail for missing functionality.

## Implementation (Green)

- [x] Implement `internal/appserver/protocol.go` types/helpers.
- [x] Implement `internal/server/config.go` window/limit render, override args, and option parsing.
- [x] Implement `internal/serverproto/proto.go` control-socket fields.
- [x] Implement `internal/bridge/hook.go` category/command/exit-code extraction and PostToolUse context output.
- [x] Implement `internal/server/bridge.go` and `internal/server/server.go` capability, pressure, compaction fence, steer guard, router context propagation, and reasoning opt-out/summary mapping.

## Refactor & Verification

- [x] Keep all production functions within `funlen <= 80` and `gocognit <= 30`.
- [x] Run `(cd plugins/sofa-harness-codex && go test ./... -count=1)`.
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Write `summary.md` and the required `/.sofa/artifacts/summary.md`.

## QC Repair Round 1

- [x] Add wire-shaped completed reasoning regression coverage and decode pinned `summary`/`content` arrays while preserving legacy `text`.
- [x] Add shared PostToolUse exchange coverage for item-first and hook-first ordering with pending/received `additionalContext` delivered exactly once.
- [x] Treat JSON `null` exit codes as absent for both `exit_code` and `exitCode` while preserving explicit numeric zero.
- [x] Add app-server `CallLocked` writer-lock admission and serialize compaction transitions with `turn/steer` dispatch, covering the delayed-send race.
- [x] Filter `contextCompaction` notifications by main thread while retaining absent-thread compatibility and covering interleaved child notifications.
- [x] Re-run targeted tests, race checks, plugin lint, full plugin tests, and `go run ./scripts/check-go-quality.go`.
