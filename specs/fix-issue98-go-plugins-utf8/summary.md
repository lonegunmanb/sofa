# Issue #98 Step 2 — Go Plugin UTF-8 Hardening Summary

## Scope

Hardened source-level UTF-8 handling only in `plugins/sofa-harness-codex` and
`plugins/sofa-harness-copilot` plus this slice's Spec-First artifacts.

## Codex plugin changes

- `internal/server/tool_observability.go`: `toolErrorMessage` now bounds and sanitizes
  every return path via `truncate(..., maxToolTextBytes)`, including the raw
  `json.RawMessage` fallback for non-string/non-object errors such as
  `["boom \xff\xfe"]`.
- `internal/server/errors.go`: `errorDetail` sanitizes the formatted message with
  `strings.ToValidUTF8(..., "\uFFFD")`.
- `internal/bridge/hook.go`: `hookErrorText` sanitizes both the unmarshaled string and
  raw fallback bytes with `strings.ToValidUTF8`.
- `internal/appserver/client.go`: `tailBuffer.Write` remains raw-byte-only so runes
  split across writes stay intact. `tailBuffer.String` tracks wrapping and skips up to
  three leading continuation bytes after a wrap before applying `strings.ToValidUTF8`.

## Copilot plugin changes

- `internal/server/errors.go`: `classifyError` and `classifySessionErrorData` sanitize
  `ErrorDetail.Message` while preserving the derived `ErrorCategory` and HTTP status.
- `internal/server/sdk_iface.go` and `internal/server/server.go`: `ReadMCPResource`
  sanitizes `MCPResourceContent.{Uri,MimeType,Text,Meta}` keys and values at both the
  SDK adapter and server RPC boundary.
- `internal/server/server.go`: SDK/RPC event text and error fields, turn result frames,
  host-tool and hook frame strings, and direct SDK-derived `ErrorDetail.Message` values
  are sanitized before protobuf serialization.
- `internal/server/telemetry.go`: `truncateCommandPreview` sanitizes first, returns
  sanitized short previews, and cuts long previews with an O(1) `utf8.RuneStart`
  boundary check.

## Tests

- Codex: invalid UTF-8 coverage for `toolErrorMessage`, `errorDetail`,
  `hookErrorText`, and `tailBuffer` (64 KiB wrap across a multi-byte rune plus a rune
  split across two `Write` calls).
- Copilot: invalid UTF-8 coverage for `classifyError`, `classifySessionErrorData`,
  gRPC `ReadMCPResource`, `truncateCommandPreview`, and session event projection.

## Verification

- `(cd plugins/sofa-harness-codex && go test -race -count=1 ./...)`: PASS
- `(cd plugins/sofa-harness-copilot && go test -race -count=1 ./...)`: PASS
- `go vet ./...` in both plugin modules: PASS
- `golangci-lint run --config /workspace/.golangci.yml ./...` in both plugin modules:
  0 issues each
- `gofmt -l` on all changed Go files: clean
