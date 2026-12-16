# Slice 227 Summary

Implemented Stage 12b Slice 227 strictly within `plugins/sofa-harness-codex/**` plus this spec directory, including all Round 1 QC repairs.

## Delivered

- Context-window and auto-compact-limit propagation to generated `CODEX_HOME/config.toml` and host-mode `-c` override args, resolving request fields first and falling back to integer or numeric-string `harness_options_json` options.
- Dual camelCase/snake_case `thread/tokenUsage/updated` parsing with main-thread filtering, single-request `last` occupancy (`total` fallback to `input + output`, never cumulative `total` or extra cached tokens), `0.90` default compact limit, explicit-limit support, and third-party `272000` unknown-window protection.
- `SESSION_EVENT_KIND_CONTEXT_PRESSURE` and `SESSION_EVENT_KIND_COMPACTION_COMPLETED`, strict `item/started`/`item/completed` compaction transitions, and `turn/steer` suppression while compacting.
- `TurnSteerParams`, `OptOutNotificationMethods`, default raw `item/reasoning/textDelta` opt-out, `stream_raw_reasoning_deltas` opt-in, and `item/reasoning/summaryTextDelta` delta mapping.
- `DENY_FEEDBACK_MODE_INLINE` and `SupportsPostToolContext`, hook tool categories, command previews, exit codes, router `PostToolUseAck.additionalContext` propagation, and clean PreToolUse allows without `permissionDecision`/`updatedInput`.
- Preserved `hookTrustHash` and `CODEX_HOME` symlink canonicalization behavior; no plugin-side `thread/start` session replacement was added.

## QC Repair Round 1

- Completed reasoning items decode the pinned `summary`/`content` string arrays (with legacy `text` preserved) and emit `ASSISTANT_REASONING` from the available wire text.
- PostToolUse context is shared through a single per-call exchange so item-first and hook-first ordering deliver pending or received `additionalContext` to the matching hook exactly once without duplicate host posts or reservation leaks.
- JSON `null` exit codes are absent for both `exit_code` and `exitCode`, while explicit numeric zero still sets `HasExitCode=true`.
- `appserver.Client.CallLocked` performs the admission check under the writer lock and keeps a compaction fence through the write, serializing compaction transitions with `turn/steer` dispatch.
- `contextCompaction` notifications are filtered to the active main thread while accepting absent thread IDs, preventing child-thread completions from clearing the fence or emitting false events.

## Verification

- `(cd plugins/sofa-harness-codex && go test ./... -count=1)` passed.
- Targeted race run `go test -race ./internal/appserver ./internal/bridge ./internal/server -run 'Test(CallLocked|ExitCodeFromToolResponse|CodexServer_(ReasoningCompletedWireShape|CompactionIgnoresChildThread|PostToolContextSharedWithHookAfterItemCompletion|SteerFenceSerializesQueuedSendWithCompaction|SteerTurnSuppressedWhileCompacting))' -count=1` passed.
- `cd plugins/sofa-harness-codex && golangci-lint run -c ../../.golangci.yml ./...` reported 0 issues.
- `go run ./scripts/check-go-quality.go` passed, including formatting, vet, lint across root/plugins, nib boundary checking, and full repository tests.
