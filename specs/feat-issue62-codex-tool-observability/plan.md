# Implementation Plan — Issue #62 Codex Tool Observability

## Constitution Check

- **Spec-First**: `spec.md`, this plan, and `tasks.md` exist before production
  edits.
- **TDD**: New server tests are written and observed failing before
  implementation.
- **Pure Core & Boundaries**: Parsing/formatting stays inside the codex plugin
  server package. Host runtime/daemon schemas are untouched.
- **Runtime Enforcement**: Scrubbing happens on the plugin boundary; no prompt
  instruction is used for safety.
- **Parity/Traceability**: Existing `SessionEvent` fields are used, preserving
  standalone/distributed log projection.
- **Surgical Scope**: Only `plugins/sofa-harness-codex/internal/server` and
  `internal/appserver/protocol.go` plus new spec artifacts change. Suspended
  Stage 7 Track A IM files and actors are untouched.

## Technical Approach

1. Extend `appserver.ThreadItem` with the completion fields codex emits:
   `cwd`, `exitCode`, `aggregatedOutput`, and an error message alias. Extend the
   notification structs with a tolerant output-delta payload accepting
   `delta`/`chunk`/`text` shapes.
2. Add a local `secretScrubber` to the codex server package. It registers
   provider credentials from `ProviderConfig`, `authResolution.ExtraEnv`, and
   credential-bearing `harness_env`, then combines literal replacement with the
   same credential-shaped patterns used by the other official harness plugin.
3. Add deterministic tool-observability helpers in the server package:
   command normalization (string/array/object + cwd), shell-token quoting,
   file-change parsing, MCP argument summarization, legacy `output` exit-code /
   aggregate extraction, and bounded text rendering.
4. Wire `handleItem` so start rows carry readable scrubbed text and normalized
   arguments; completion rows carry exit/failure details and emit fallback
   aggregate output only when no delta was observed.
5. Wire `handleNotification` for `item/commandExecution/outputDelta` and
   `item/fileChange/outputDelta`, emitting scrubbed `TOOL_SHELL_OUTPUT` with the
   item's recorded tool name (method-derived fallback if start was missed).
6. Verify the host pipeline by inspecting and testing the existing runtime and
   daemon projections. No host code changes are expected because `text`,
   `tool_name`, and `tool_call_id` already flow into `LogEvent`.

## Test Strategy

- Tier 1 Go unit tests in
  `plugins/sofa-harness-codex/internal/server/tool_observability_test.go`.
- Cover command shapes, cwd, start text/arguments, delta-to-shell-output,
  completion exit codes, no-duplicate aggregate fallback, file-change summaries,
  MCP argument summaries, and literal/pattern secret scrubbing.
- Run `(cd plugins/sofa-harness-codex && go test -race -count=1 ./...)`.
- Run `go run ./scripts/check-go-quality.go` from the repo root.

## Verification Evidence

Recorded in `/.sofa/artifacts/summary.md`: commands run, pass/fail result, and
the host-pipeline gap assessment.
