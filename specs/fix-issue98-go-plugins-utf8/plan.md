# Implementation Plan: Go Plugin Source-Level UTF-8 Hardening (Issue #98 Step 2)

**Feature Directory**: `specs/fix-issue98-go-plugins-utf8/`

## Constitution Check

- **Spec-First Delivery**: Spec, plan, and task list are authored before production
  code changes.
- **Strict TDD**: Failing unit tests are added and executed before production fixes.
- **Pure Core & Real-Dependency Boundaries**: All fixes are pure string-boundary
  sanitization inside the plugin adapters; gRPC marshaling is verified through the
  existing in-memory bufconn server tests.
- **Runtime Enforcement**: UTF-8 validity is enforced deterministically at every
  outbound proto3 string boundary rather than relying on provider behavior.
- **Parity & Traceability**: Both Go plugins receive the same source-level hardening.
- **Surgical Sizing**: Scope is limited to the two named Go plugins and their tests.

## Technical Approach

### 1. Codex plugin

1. **`internal/server/tool_observability.go`**: Route all `toolErrorMessage` returns
   through `truncate(..., maxToolTextBytes)`, including `item.ErrMsg`, unmarshaled JSON
   string/object fields, and the raw `json.RawMessage` fallback. `truncate` already
   converts invalid UTF-8 to `U+FFFD` and cuts on rune boundaries.
2. **`internal/server/errors.go`**: Sanitize `fmt.Sprintf(format, args...)` with
   `strings.ToValidUTF8(..., "\uFFFD")` inside `errorDetail`.
3. **`internal/bridge/hook.go`**: Sanitize the raw fallback path in `hookErrorText`
   with `strings.ToValidUTF8(..., "\uFFFD")`.
4. **`internal/appserver/client.go`**: Add wrap tracking (`wrapped bool`) to
   `tailBuffer`; keep `Write` appending raw bytes. In `String`, when wrapped, skip up
   to three leading continuation bytes (`b&0xC0 == 0x80`) and apply
   `strings.ToValidUTF8(..., "\uFFFD")`.

### 2. Copilot plugin

1. **`internal/server/errors.go`**: Sanitize `msg` in `classifyError` and
   `data.Message` in `classifySessionErrorData` with `strings.ToValidUTF8`.
2. **`internal/server/server.go` / `sdk_iface.go`**:
   - Sanitize `MCPResourceContent.Uri`, `MimeType`, `Text`, and `Meta` keys/values in
     `officialSession.ReadMCPResource` and defensively in `Server.ReadMCPResource`.
   - Sanitize SDK event strings (`EventId`, message IDs, tool names/IDs, text,
     subagent names, warning messages, model/API call IDs, and error messages) before
     assigning them to proto3 fields.
   - Sanitize direct `ErrorDetail.Message` values constructed from SDK errors.
3. **`internal/server/telemetry.go`**: Rewrite `truncateCommandPreview` to sanitize
   first, return short sanitized previews, and cut long previews with an O(1)
   `utf8.RuneStart` boundary check.

### 3. Tests and verification

- Add Codex tests in `internal/server/errors_test.go`,
  `internal/server/tool_observability_test.go`, `internal/bridge/bridge_test.go`, and
  `internal/appserver/client_test.go`.
- Add Copilot tests in `internal/server/utf8_test.go` covering classification,
  gRPC `ReadMCPResource`, and command preview truncation.
- Run targeted package tests (Red), implement fixes (Green), then run full plugin
  suites with `-race -count=1`.
- Run `gofmt` on changed Go files and verify quality-gate constraints remain intact.

## Risks & Mitigations

- **Splitting a valid rune during tail capture**: Never sanitize in `Write`; only
  sanitize and drop partial continuation bytes in `String` when wrapped.
- **Dropping valid short strings**: Only skip leading continuation bytes when the
  buffer has actually wrapped past `limit`.
- **Changing classification**: Sanitization runs after `strings.ToLower` and
  classification decisions, preserving `ErrorCategory` selection.
