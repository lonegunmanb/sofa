# Contract: `sofa_post_message` board reply tool

## Name & Arguments

- Tool name: `sofa_post_message` (`session.ToolSofaPostMessage`)
- Kind: `HostToolBoardReply`
- Quota key: `""` (business progress activity, never reserves a custom business-tool quota)
- JSON schema:

```json
{
  "type": "object",
  "properties": { "message": { "type": "string" } },
  "required": ["message"],
  "additionalProperties": false
}
```

`message` is trimmed and must be non-blank; Markdown is allowed and preserved verbatim apart
from surrounding whitespace.

## Behavior

1. Invalid JSON, missing/blank `message` → `modelProtocolRejection` (no hook call, counter
   unchanged, turn continues).
2. Hook failure → `HostToolResultFailure` with `HandlerError`; counter unchanged.
3. Hook success → `BoardMessageHooks.PostBoardMessage(ctx, trimmed)` is called, the unreplied
   human counter is cleared atomically, and `EventBoardMessage{Text: trimmed}` is emitted through
   the gate controller's `OnEvent`.
4. Success output is `{"accepted":true,"message":"<trimmed>"}` with `HostToolResultSuccess`.
   `roundComplete` MUST stay false: the tool never ends the turn.
5. Available while `mustPauseForHuman == true` (so the Agent can answer before pausing), but Gate
   2 (checkpoint pending) and Gate 3 (round complete) still apply in order.

## Hook resolution

`GateControllerConfig.BoardHooks` when non-nil; otherwise `cfg.Hooks` is type-asserted to
`BoardMessageHooks`; otherwise `NoopControlHooks{}` (returns nil).
