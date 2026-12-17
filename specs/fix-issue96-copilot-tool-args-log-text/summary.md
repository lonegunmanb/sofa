# Issue #96 Implementation Summary

## Changes

- Added `plugins/sofa-harness-copilot/internal/server/tool_summary.go` and wired it into `fillToolExecutionStart` in `server.go`. Copilot tool-start events now set `Text` to a concise argument summary: `$ <command>` (with optional `(cwd: ...)`) for shell tools, sorted `key=value` previews for object arguments, and compact JSON for non-object values.
- Added `nib/harness/runtime/tool_summary.go` with `SummarizeToolArguments`, which applies secret scrubbing before JSON parsing and again after formatting, and truncates to 2048 bytes at a valid UTF-8 boundary with a trailing `...`.
- Updated `internal/worker/runner/sofa_worker_executor.go` (`harnessEventPayloadFor`) to synthesize `Text` for `EventToolExecutionStart` when plugin `Text` is empty and `ArgumentsJSON` is non-empty, while preserving non-empty plugin text and the scrubbed `Arguments` payload.
- Updated `internal/legacy/worker/daemon/daemon.go` (`nodeLogPipeline.buildLogEvent`) with the same scrubbed fallback for its `LogEvent` projection.
- Added unit tests in `plugins/sofa-harness-copilot/internal/server/tool_summary_test.go`, `internal/worker/runner/sofa_worker_executor_tool_summary_test.go`, and `internal/legacy/worker/daemon/tool_summary_test.go`.

## Verification

- `go run ./scripts/check-go-quality.go` — passed (`0 issues`; all affected packages and tests passed).
- `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...` — passed.
- `go test -count=1 ./internal/worker/runner/... ./internal/legacy/worker/daemon/... ./nib/harness/runtime/...` — passed.
