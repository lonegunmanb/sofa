# Research: 060b

## R1. `eventKindString` does not exist — the mapper is `eventKindLabel`

The blueprint's file list says `internal/worker/daemon/daemon.go` "仅 `eventKindString` 映射新增 2
个枚举分支". Verified ground truth:

```
$ grep -rn "eventKindLabel\|eventKindString" internal/worker/daemon/*.go
internal/worker/daemon/daemon.go:1371:		Kind:        eventKindLabel(ev.Kind),
internal/worker/daemon/daemon.go:1440:func eventKindLabel(k harnessruntime.EventKind) string {
```

Decision: add the two cases to `eventKindLabel` (~line 1440) without touching any other branch,
and keep `LogEvent.Kind` as the only wire contract. No `eventKindString` symbol is introduced.

## R2. GateController is the single interjection emitter

`DrainInterjections` is consumed by three funnels: `DrainTurnInterjections`, `PreToolUse`, and
`WrapHostTool`. The runner also used to drain in a pre-turn branch, meaning an event emitted in the
runner would be duplicated whenever `PreToolUse`/`WrapHostTool` drained the same batch. Emitting
from `GateController.noteDrainedHumanMessages` (called by all three funnels) guarantees exactly one
`EventHumanInterjection` per newly drained item and removes the runner as an emitter.

## R3. Removing the split pre-turn turn is behavior-changing for two existing tests

`TestGate1_HumanInterjections_NormalAndWaitForConfirmation/pre-turn wait_for_confirmation holds
original prompt and pauses cleanly` and
`TestPreTurnInterjection_CountsTowardCheckpointEveryRounds` asserted the old two-turn split
(Turn 1 = isolated interjection prompt, Turn 2 = original `InitialPrompt`). They are updated to the
new single-turn contract without dropping coverage:
the first prompt contains both the task and the human message, the second turn never repeats
`InitialPrompt`, and the interjection still counts toward `CheckpointEveryRounds`.

Additionally, a non-`WaitForConfirmation` pre-turn interjection now leaves
`unrepliedHumanMessages == 1`, so a session that wants to complete must call `sofa_post_message`
first. `TestGate1_HumanInterjections_NormalAndWaitForConfirmation` subtest 1 gained that reply step
before completion, mirroring the new runtime contract.

## R4. Tie-break inside one timeline step

The blueprint scenario places `decision_request` and `Checkpoint #2` at the same step. Rendering
entries before checkpoints for equal `TimelineSeq` keeps the narrative correct: the Agent asked,
then the checkpoint was taken, then the crash/restore watermark appears, then the human reply.
Implemented by appending entries before checkpoints and using `sort.SliceStable`.

## R5. RED evidence (verbatim)

Command: `go test ./internal/session/... ./internal/worker/daemon/... -count=1`

```
# github.com/lonegunmanb/sofa/internal/session_test [github.com/lonegunmanb/sofa/internal/session.test]
internal/session/board_conversation_test.go:53:27: undefined: session.TimelineCheckpoint
internal/session/board_conversation_test.go:69:23: undefined: session.ConversationEntry
internal/session/board_conversation_test.go:70:43: undefined: session.ConversationKindHumanMessage
internal/session/board_conversation_test.go:71:43: undefined: session.ConversationKindAgentReply
internal/session/board_conversation_test.go:72:43: undefined: session.ConversationKindDecisionRequest
internal/session/board_conversation_test.go:73:43: undefined: session.ConversationKindDecisionResponse
internal/session/board_conversation_test.go:74:43: undefined: session.ConversationKindHumanMessage
internal/session/board_conversation_test.go:75:50: undefined: session.ConversationKindHumanMessage
internal/session/board_conversation_test.go:78:17: undefined: session.FormatInterleavedTimeline
internal/session/board_conversation_test.go:103:31: undefined: session.FormatInterleavedTimeline
internal/session/board_conversation_test.go:103:31: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/session [build failed]
# github.com/lonegunmanb/sofa/internal/worker/daemon_test [github.com/lonegunmanb/sofa/internal/worker/daemon.test]
internal/worker/daemon/daemon_log_metadata_test.go:213:29: undefined: harnessruntime.EventHumanInterjection
internal/worker/daemon/daemon_log_metadata_test.go:218:29: undefined: harnessruntime.EventBoardMessage
FAIL	github.com/lonegunmanb/sofa/internal/worker/daemon [build failed]
FAIL
```

## R6. Rejected alternatives

| Alternative | Rejected because |
|---|---|
| Add `PostBoardMessage` to `ControlHooks` | Breaks every external implementer; blueprint requires zero breakage |
| Emit events from `runner.go` | Duplicates events whenever `PreToolUse`/`WrapTool` drains the same batch |
| Import `internal/checkpoint` in `internal/session` | Import cycle |
| Gate completion inside `completeWorkHandler` only | Custom terminate tools would bypass the gate |
