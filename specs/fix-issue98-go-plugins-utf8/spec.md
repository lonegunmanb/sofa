# Feature Specification: Go Plugin Source-Level UTF-8 Hardening (Issue #98 Step 2)

**Feature Directory**: `specs/fix-issue98-go-plugins-utf8/`

**Issue**: GitHub Issue #98 — Go plugin source-level UTF-8 hardening for
`plugins/sofa-harness-codex` and `plugins/sofa-harness-copilot`.

## Problem

The Codex and Copilot Go harness plugins forward provider, SDK, and OS strings into
proto3 fields that gRPC marshals. Raw stderr, locale bytes, filesystem paths, or SDK
JSON payloads can contain invalid UTF-8 bytes. Protobuf rejects invalid UTF-8 when
marshaling, so these bytes can terminate `RunTurn` streams or session RPCs with
`grpc: error while marshaling: string field contains invalid UTF-8` instead of
returning a classified error.

## Scope

In scope (strict parallel-sibling isolation):

- `plugins/sofa-harness-codex/internal/server/tool_observability.go`
- `plugins/sofa-harness-codex/internal/server/errors.go`
- `plugins/sofa-harness-codex/internal/bridge/hook.go`
- `plugins/sofa-harness-codex/internal/appserver/client.go`
- `plugins/sofa-harness-copilot/internal/server/errors.go`
- `plugins/sofa-harness-copilot/internal/server/server.go`
- `plugins/sofa-harness-copilot/internal/server/sdk_iface.go`
- `plugins/sofa-harness-copilot/internal/server/telemetry.go`
- Unit tests in both plugins and Spec-First artifacts under this directory.

Out of scope:

- `pkg/**`, `nib/**`, `internal/**`, `cmd/**`, `plugins/sofa-harness-claude/**`,
  `plugins/sofa-harness-agy/**`, and any other plugin.
- Protocol schema changes and behavior changes for valid UTF-8 input.

## Requirements

- **FR-1 (Codex tool errors)** `toolErrorMessage` bounds and sanitizes every return
  path, including raw `json.RawMessage` fallbacks such as `["boom \xff\xfe"]`, via
  `truncate(..., maxToolTextBytes)` so invalid UTF-8 bytes can never reach a proto3
  string field.
- **FR-2 (Codex error details)** `errorDetail` sanitizes the formatted `Message` with
  `strings.ToValidUTF8(message, "\uFFFD")` so non-UTF-8 OS paths or `PathError` /
  `OpError` bytes cannot leak into `ErrorDetail.Message`.
- **FR-3 (Codex hook errors)** `hookErrorText` sanitizes raw fallback bytes with
  `strings.ToValidUTF8(..., "\uFFFD")`.
- **FR-4 (Codex stderr tail)** `tailBuffer.Write` remains raw-byte-only so multi-byte
  runes split across two `Write` calls are preserved. `tailBuffer.String` skips up to
  three leading UTF-8 continuation bytes when the buffer wrapped past `limit`, then
  applies `strings.ToValidUTF8(..., "\uFFFD")`.
- **FR-5 (Copilot classified errors)** `classifyError` and
  `classifySessionErrorData` sanitize `ErrorDetail.Message` with
  `strings.ToValidUTF8(..., "\uFFFD")` while preserving the classified
  `ErrorCategory`.
- **FR-6 (Copilot MCP resources)** `ReadMCPResource` sanitizes
  `MCPResourceContent.{Uri,MimeType,Text,Meta}` keys and values with
  `strings.ToValidUTF8(..., "\uFFFD")` at the SDK adapter and RPC boundary.
- **FR-7 (Copilot SDK/RPC events)** Event text and error fields derived from
  `github.com/github/copilot-sdk/go` events are sanitized with `strings.ToValidUTF8`
  before protobuf serialization. Direct `ErrorDetail.Message` values derived from SDK
  errors are also sanitized.
- **FR-8 (Copilot command preview)** `truncateCommandPreview` first sanitizes with
  `strings.ToValidUTF8(preview, "\uFFFD")`, returns the sanitized value when
  `len(clean) <= maxCommandPreviewBytes`, and otherwise backs up in O(1) using
  `!utf8.RuneStart(clean[cut])` so multi-byte runes are never split.
- **FR-9 (No valid-UTF-8 regressions)** Valid UTF-8 strings pass through unchanged,
  and existing error classification / truncation semantics are preserved.

## Success Criteria

- Codex unit tests prove invalid UTF-8 is sanitized in `toolErrorMessage`,
  `errorDetail`, and `hookErrorText`, and that `tailBuffer` handles a 64 KiB wrap
  across a multi-byte rune plus a multi-byte rune split across two `Write` calls.
- Copilot unit tests prove invalid UTF-8 is sanitized by `classifyError`,
  `classifySessionErrorData`, `ReadMCPResource` over gRPC, and
  `truncateCommandPreview` for both short invalid input and runes straddling
  `maxCommandPreviewBytes`.
- Both plugin suites pass `go test -race -count=1 ./...`.
- All changes stay inside the assigned slice directories.
