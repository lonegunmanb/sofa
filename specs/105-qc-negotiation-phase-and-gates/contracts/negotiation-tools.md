# Contract: Negotiation Host Tools

## `sofa_qc_respond_review`

```json
{
  "type": "object",
  "required": ["decisions"],
  "additionalProperties": false,
  "properties": {
    "decisions": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "required": ["issue_id", "action", "rationale"],
        "additionalProperties": false,
        "properties": {
          "issue_id": {"type": "string"},
          "action": {"type": "string", "enum": ["accept", "dispute"]},
          "rationale": {"type": "string", "minLength": 1}
        }
      }
    }
  }
}
```

The handler must validate the exact current pending blocker set before appending entries.
Failure returns accepted JSON with `accepted: false` and does not complete the turn.

## `sofa_qc_resolve_disputes`

```json
{
  "type": "object",
  "required": ["rulings"],
  "additionalProperties": false,
  "properties": {
    "rulings": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "required": ["issue_id", "ruling", "rationale"],
        "additionalProperties": false,
        "properties": {
          "issue_id": {"type": "string"},
          "ruling": {"type": "string", "enum": ["withdraw", "downgrade", "uphold"]},
          "rationale": {"type": "string", "minLength": 1}
        }
      }
    }
  }
}
```

The exact disputed set is mandatory. `withdraw` resolves, `downgrade` changes severity to
suggestion, and `uphold` leaves the blocker open. All three append a positive-round QC
history entry and a successful response completes the turn.

## Gate Contract

When negotiation-only mode is active:

- Every `PreToolUse` call is denied with:
  `Denied by preToolUse hook: negotiation phase active — all workspace/shell tools are locked; call sofa_qc_respond_review to accept or dispute each open blocker.`
- Only `HostToolNegotiation` and tool name `sofa_qc_respond_review` may execute.
