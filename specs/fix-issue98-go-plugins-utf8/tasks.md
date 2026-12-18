# Tasks: Go Plugin Source-Level UTF-8 Hardening (Issue #98 Step 2)

## Phase 1 — Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` under `specs/fix-issue98-go-plugins-utf8/`.

## Phase 2 — Red: Failing Tests

- [x] T002 Add Codex failing tests for `toolErrorMessage` raw invalid UTF-8 JSON array, `errorDetail` raw invalid bytes, and `hookErrorText` invalid bytes.
- [x] T003 Add Codex failing tests for `tailBuffer` 64 KiB wrap across a multi-byte rune and a rune split across two `Write` calls.
- [x] T004 Add Copilot failing tests for `classifyError`, `classifySessionErrorData`, gRPC `ReadMCPResource`, and `truncateCommandPreview` invalid UTF-8 plus straddling multi-byte runes.
- [x] T005 Run both plugin test suites and confirm the new tests fail for the expected reasons.

## Phase 3 — Green: Codex Plugin Fixes

- [x] T006 Sanitize and bound all `toolErrorMessage` paths in `plugins/sofa-harness-codex/internal/server/tool_observability.go`.
- [x] T007 Sanitize formatted messages in `errorDetail` in `plugins/sofa-harness-codex/internal/server/errors.go`.
- [x] T008 Sanitize raw fallback bytes in `hookErrorText` in `plugins/sofa-harness-codex/internal/bridge/hook.go`.
- [x] T009 Update `tailBuffer` in `plugins/sofa-harness-codex/internal/appserver/client.go` to track wrap, skip leading continuation bytes, and sanitize in `String`.

## Phase 4 — Green: Copilot Plugin Fixes

- [x] T010 Sanitize `ErrorDetail.Message` in `classifyError` and `classifySessionErrorData` in `plugins/sofa-harness-copilot/internal/server/errors.go`.
- [x] T011 Sanitize `MCPResourceContent` fields in `plugins/sofa-harness-copilot/internal/server/sdk_iface.go` and `server.go`.
- [x] T012 Sanitize SDK/RPC event text/error fields and direct SDK error messages in `plugins/sofa-harness-copilot/internal/server/server.go`.
- [x] T013 Rewrite `truncateCommandPreview` in `plugins/sofa-harness-copilot/internal/server/telemetry.go` to sanitize first and use O(1) `utf8.RuneStart` cut-back.

## Phase 5 — Verification & Closure

- [x] T014 Run targeted tests, then full `go test -race -count=1 ./...` in both plugins and confirm 100% pass.
- [x] T015 Run `gofmt` on changed Go files and verify `funlen <= 80`, `gocognit <= 30`, and no lint suppressions were introduced.
- [x] T016 Write `summary.md` in the artifact directory and `/.sofa/artifacts/summary.md`, mark all tasks `[x]`, and verify only assigned paths were modified.
