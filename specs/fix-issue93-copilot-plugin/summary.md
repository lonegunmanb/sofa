# Issue #93 Copilot Plugin Fix Summary

## Changes

- `plugins/sofa-harness-copilot/internal/server/server.go`: replaced the per-tool FIFO hook queue with canonical-argument start and in-flight registries; `PreToolUse` now claims the real `ToolCallID` when a matching `ToolExecutionStart` exists and otherwise falls back to `hook-tc-<uuid>`; `PostToolUse`/`PostToolUseFailure` match in-flight calls by `(toolName, canonicalArgs)` with FIFO only for arg-less fallback, forward `CommandPreview`, and report `ExitCode`/`HasExitCode`/`Succeeded`; sub-agent read-only hooks are locally allowed/skipped without forwarding, and their skipped start IDs suppress fallback `TOOL_EXECUTION_COMPLETE` events.
- `plugins/sofa-harness-copilot/internal/server/telemetry.go`: completed Issue #93 tool classification for `insert`, `str_replace`, `str_replace_editor` (`view` vs write), the new read tools, and `local_shell`; added `[]any` array and `action.command` extraction with shell-wrapper script extraction; added canonical argument serialization, exit-code parsing from `contents[*].exitCode` and `toolTelemetry.metrics.exit_code`, and sub-agent tool-event detection.
- `plugins/sofa-harness-copilot/internal/server/server_test.go`: added tests for parallel mixed `bash`/`powershell` out-of-order completion, same-tool different-arg matching, exit-code telemetry reporting, tool classification and command previews, and sub-agent read-only hook/completion isolation while write/exec gates remain enforced.

## Verification

- `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...` — PASS (`internal/server` ok; `cmd/*` and `scripts` have no tests).
- `cd plugins/sofa-harness-copilot && go vet ./...` — PASS.
- `gofmt -l plugins/sofa-harness-copilot` — no output.
- `cd plugins/sofa-harness-copilot && golangci-lint run --config /workspace/.golangci.yml ./...` — 0 issues.
- `go run ./scripts/check-go-quality.go` — 0 issues; incremental mode reported 1 direct and 1 affected package, and affected package tests passed.
