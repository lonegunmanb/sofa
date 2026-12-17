# Implementation Plan: Readable Tool Argument Summaries for `tool_execution_start` Logs

## Technical Context

- **Language(s)**: Go
- **Primary modules**:
  - `plugins/sofa-harness-copilot/internal/server` (`server.go`, `telemetry.go`)
  - `internal/worker/runner` (`sofa_worker_executor.go`)
  - Legacy host projection `internal/legacy/worker/daemon` if it directly builds `LogEvent` from `harnessruntime.Event`
- **Testing**: Go standard `testing` + `testify/assert` / `require`
- **Quality gates**: root `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`), `go run ./scripts/check-go-quality.go`, Copilot `go test -race -count=1 ./...`

## Constitution Check

- **Spec-first**: Spec and plan are authored under `specs/fix-issue96-copilot-tool-args-log-text/` before code.
- **TDD**: Tests are written first in both target packages and verified red before implementation.
- **Pure core boundaries**: Summary helpers are pure functions with no I/O; host secret scrubbing uses existing `SecretAccess`/`Redactor` interfaces.
- **Runtime enforcement**: Fallback prevents log readability from depending on plugin cooperation.
- **Surgical sizing**: Single-purpose logging fix across the Copilot plugin and host projection; no schema, API, or UI changes.

## Design

### Copilot Plugin

Add a small pure formatter near existing telemetry helpers in `telemetry.go`:

- `toolStartSummary(toolName string, args map[string]any) string`
- Detect shell tools using the same shell-family naming used by `classifyCopilotTool`.
- For shell tools, extract `command`/`cmd`/`script` from the top-level or nested `action`, handling strings and argv arrays; render `$ <command>` and append `(cwd: ...)` when available.
- For non-shell values, sort keys and render compact `key=value` where strings are quoted and nested values are compact JSON; fall back to compact JSON for non-objects and the raw text for malformed JSON.
- Enforce `maxToolStartSummaryBytes = 2048` via a UTF-8-safe truncation helper that appends `...`.

In `fillToolExecutionStart`, after marshaling `ArgumentsJson`, derive `out.Text` from
the decoded argument map (or the same encoded bytes for non-objects). Keep `ArgumentsJson`
and existing turn tracking unchanged.

### Host Projection

Add a pure summary helper in `internal/worker/runner` used by `harnessEventPayloadFor`:

- First call `scrubRawMessage(secrets, event.ArgumentsJSON)` so secrets are redacted before
  parsing and truncation.
- When `event.Kind == EventToolExecutionStart` and `strings.TrimSpace(event.Text) == ""`
  and scrubbed arguments are non-empty, generate the same shell/non-shell summary and
  re-scrub the final summary through `secrets.Scrub` before UTF-8-safe truncation.
- Preserve `Text` when already non-empty, and preserve `Arguments` as the scrubbed raw JSON.
- Keep functions small and low-complexity to satisfy `funlen` and `gocognit`; split parsing,
  shell extraction, scalar rendering, and truncation into helpers.

Audit `internal/legacy/worker/daemon/daemon.go` and any other `LogEvent` builder that maps
`EventToolExecutionStart`; if it does not delegate to the shared host projection, add the
same scrubbed fallback before encoding the `LogEvent`.

### Security and Truncation

- Secret redaction precedes summary generation and is applied again to the final summary.
- `truncateUTF8` replaces invalid UTF-8 with `\uFFFD`, reserves bytes for `...`, backs up to a
  rune boundary, and returns a valid string no longer than the byte cap.
- No new lint suppressions are introduced.

## File Changes

- `plugins/sofa-harness-copilot/internal/server/telemetry.go`
- `plugins/sofa-harness-copilot/internal/server/server.go`
- `plugins/sofa-harness-copilot/internal/server/server_test.go`
- `internal/worker/runner/sofa_worker_executor.go`
- `internal/worker/runner/sofa_worker_executor_bundle_test.go` (or adjacent focused test file)
- `internal/legacy/worker/daemon/daemon.go` and test if required by audit
- `specs/fix-issue96-copilot-tool-args-log-text/{spec.md,plan.md,tasks.md}`

## Complexity Tracking

No constitution violations or complexity exceptions.
