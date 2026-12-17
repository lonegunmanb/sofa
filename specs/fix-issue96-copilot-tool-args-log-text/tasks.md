# Tasks: Readable Tool Argument Summaries for `tool_execution_start` Logs

## Phase 1 — Diagnosis & Safety Net

- [x] T001 Inspect Copilot `fillToolExecutionStart`, existing telemetry helpers, and Codex summary conventions.
- [x] T002 Audit all host `LogEvent` builders projecting `EventToolExecutionStart` (runner and legacy daemon paths).

## Phase 2 — TDD: Copilot Plugin

- [x] T003 Add failing table-driven tests in `plugins/sofa-harness-copilot/internal/server/tool_summary_test.go` for shell `$ <command>`, cwd rendering, generic `key=value`, non-object JSON, truncation, and UTF-8 validity; run and confirm failure.
- [x] T004 Implement the bounded, deterministic summary helper and wire it into `fillToolExecutionStart`.
- [x] T005 Run Copilot targeted tests and confirm green.

## Phase 3 — TDD: Host Projection

- [x] T006 Add failing tests in `internal/worker/runner` for empty-text fallback, non-empty text preservation, secret redaction-before-formatting, truncation/UTF-8 safety, and legacy `LogEvent` projection if applicable; run and confirm failure.
- [x] T007 Implement host fallback summary and integrate it into `harnessEventPayloadFor` and every audited `EventToolExecutionStart` log projection.
- [x] T008 Run targeted runner tests and confirm green.

## Phase 4 — Verification & Documentation

- [x] T009 Run `gofmt` on changed Go files and inspect diffs for quality-gate compliance (`funlen`, `gocognit`, no lint suppressions).
- [x] T010 Run `go run ./scripts/check-go-quality.go` and fix any issues.
- [x] T011 Run `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...` and fix any issues.
- [x] T012 Run relevant root tests (`go test ./internal/worker/runner/...`) and fix any issues.
- [x] T013 Write concise verification summary to `/.sofa/artifacts/summary.md` and mark all tasks complete.
