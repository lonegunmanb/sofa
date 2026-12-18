# Contract: Plugin Error Classification (Issues #100 and #101)

All four plugins (`sofa-harness-codex`, `sofa-harness-copilot`,
`sofa-harness-claude`, `sofa-harness-agy`) MUST satisfy the following contract
through their existing classification entry points:

- Codex: `classifyMessage(message string, code int64)` and
  `(*session).finishTurn(turnID, completed)`.
- Copilot: `classifyError(err)` and `classifySessionErrorData(data)`.
- Claude: `classify_exception(exc, aborted=False)`.
- AGY: `classify_exception(exc, aborted=False)`.

## Output Truncation (#100)

For any message accepted by the shared output-truncation helper:

- Category MUST be `ERROR_CATEGORY_INTERNAL`.
- HTTP status MUST be `0`.
- The original error message MUST be preserved (subject to each plugin's
  existing UTF-8 sanitization and Codex's 2000-character bound).

Negative controls containing `unsupported`, `invalid value`, `must be`,
`unknown parameter`, or `unrecognized` MUST NOT be classified as output
truncation.

## Mid-Stream Disconnect (#101)

For `"stream disconnected before completion: Upstream request failed"` and
equivalent `stream disconnected`, `upstream request failed`, `connection closed`,
`broken pipe`, `bad gateway`, and `service unavailable` messages:

- Category MUST be `ERROR_CATEGORY_TRANSIENT`.
- HTTP status MUST be `503` when no upstream status is present.
- A permanent 4xx client/auth/config error in the same message MUST take
  precedence (not transient).
- An output-truncation message MUST take precedence (not transient).

## Compatibility

Existing classifications for orphaned Codex tool output, authentication,
authorization, rate limit, quota, context limit, session not found, and generic
internal errors MUST remain unchanged.
