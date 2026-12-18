# Data Model: Plugin Error Classification (Issues #100/#101)

## Classification Result

| Field | Type | Truncation value | Transient disconnect value |
| --- | --- | --- | --- |
| Category | `ERROR_CATEGORY_INTERNAL` / `ERROR_CATEGORY_TRANSIENT` | `ERROR_CATEGORY_INTERNAL` | `ERROR_CATEGORY_TRANSIENT` |
| HTTP status | int32 | Explicit `0` | Default `503` |
| Message | string | Original provider/plugin message preserved (sanitized UTF-8, bounded in Codex) | Original message preserved |

## Matching Rules (`isOutputTruncatedMessage(lower)`)

- **Exclusions (return false)**: `unsupported`, `invalid value`, `must be`, `unknown parameter`, `unrecognized`.
- **Positive matches**:
  - `max_output_tokens` (or `max output tokens` / `maximum output tokens`) plus truncation context (`truncat`, `exceed`, `limit`, `reached`, `hit`, `incomplete`, `cut off`, `stopped`, `length`).
  - `output token limit` / `output tokens limit`.
  - `finish_reason` / `stop_reason` / `reason` with `max_tokens` or `length` (separator `:` or `=`, optional whitespace/quotes).
  - `finish_reason_max_tokens` / `stop_reason_max_tokens`.

## Transient Mid-Stream Disconnect Patterns

- `stream disconnected`, `upstream request failed`, `connection closed`, `broken pipe`, `bad gateway`, `service unavailable` (plus existing timeout/reset/EOF patterns), except output truncation or permanent 4xx client/auth/config errors.
