# Contract: Unreplied Human Message Gate

## State

`GateController.unrepliedHumanMessages int`, guarded by `g.mu`.

| Transition | Trigger |
|---|---|
| seed `= N` | `GateControllerConfig.InitialUnrepliedHumanCount` |
| `+= len(items)` | each drained `HumanInterjection` in `DrainTurnInterjections`, `PreToolUse`, `WrapHostTool` |
| `-= ack` (clamped at 0) | accepted `sofa_post_message`, where `ack` is the boundary snapshot taken **before** persistence |
| `= 0` | `OutcomeWaitingHuman` round completion (`sofa_request_decision`, `sofa_pause_for_human`) |

### Acknowledgement boundary (arrivals during persistence)

`sofa_post_message` snapshots `boardReplyBoundary() int` before calling
`BoardMessageHooks.PostBoardMessage` and, on success, acknowledges only that many pending messages
(`acceptBoardReply(ack)`). The gRPC runtime dispatches `PreToolUse` and host-tool callbacks
concurrently, so a drain can record a newer human message while the persistence call blocks; that
message was never observed by the Agent when it composed the reply and must remain pending. A
proactive reply with nothing pending acknowledges nothing (it never releases a seeded count).

Each drained interjection also emits exactly one `EventHumanInterjection{Text: item.Message}`
from `GateController` (single emitter; `runner.go` must not emit).

## Enforcement

Inside `WrapHostTool`, for `kind == HostToolCompleteWork || kind == HostToolCustomTerminate`:

- if `unrepliedHumanMessages > 0`:
  - increment `turnRejectedHandoffs` (`recordRejectedHandoff` semantics),
  - return `modelProtocolRejection("unanswered human board message(s) pending: call sofa_post_message to reply to the human operator on the node board before completing work")`,
  - do not invoke the wrapped handler.

Gate order is unchanged and this check runs after Gate 1, so a `WaitForConfirmation`
interjection independently blocks completion with the human-confirmation denial text.

## Allow-list during human pause

`isAllowedDuringHumanPause` returns true for `HostToolBoardReply` and `ToolSofaPostMessage`
(in addition to checkpoint / read-only / `sofa_pause_for_human` / `sofa_read_mcp_resource`).

`isHandoffKind` is unchanged: board replies are not handoffs and never trip the concurrency
barrier.
