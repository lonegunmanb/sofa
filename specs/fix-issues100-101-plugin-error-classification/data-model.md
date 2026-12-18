# Data Model: Plugin Error Classification

## ErrorDetail Mapping

| Input signal | Category | HTTP status | Notes |
| --- | --- | --- | --- |
| `isOutputTruncatedMessage(lower)` | `ERROR_CATEGORY_INTERNAL` | `0` | Preserves original message; checked before context-limit/unsupported/transient mappings. |
| Mid-stream disconnect (no permanent 4xx/auth/config, no truncation) | `ERROR_CATEGORY_TRANSIENT` | `503` | Empty upstream status defaults to 503; explicit upstream transient status may be preserved where existing plugins already do so. |
| Permanent 4xx/auth/config error | Existing matching category (`AUTHENTICATION`, `AUTHORIZATION`, `UNSUPPORTED_CAPABILITY`, `INTERNAL`, ...) | Existing status | Must never be downgraded to transient. |
| Orphaned tool output | `ERROR_CATEGORY_INTERNAL` | `400` | Codex precedence preserved. |

## Output-Truncation Helper Contract

Input: lowercased message string.

1. Reject immediately if it contains any config-validation marker:
   `unsupported`, `invalid value` (or `invalid_value`), `must be` (or
   `must_be`), `unknown parameter` (or `unknown_parameter`), `unrecognized`.
2. Accept when:
   - `max_output_tokens` / `max output tokens` / `maxoutputtokens` appears with
     any truncation context: `truncat`, `limit`, `exceed`, `reached`, `hit`,
     `cut off`, `overflow`, `too long`, `stopped`, `incomplete`,
     `finish_reason`, `stop_reason`; or
   - `output token limit` or `output tokens limit` appears; or
   - `finish_reason_max_tokens` or `stop_reason_max_tokens` appears; or
   - after removing whitespace and quote characters, `reason:max_tokens` or
     `reason:length` appears (covers `reason`, `stop_reason`,
     `finish_reason`, including quoted JSON).

## Codex `TurnError` Inspection

`finishTurn` classifies a combined string built from:

1. `completed.Turn.Error.Message`
2. `completed.Turn.Error.AdditionalDetail`
3. `completed.Turn.Error.CodexErrorInfo` (non-empty and not `null`)

When all are empty and `completed.Turn.Status == "failed"`, the existing
`INTERNAL` / `500` "codex turn failed without an error message" result is
preserved.
