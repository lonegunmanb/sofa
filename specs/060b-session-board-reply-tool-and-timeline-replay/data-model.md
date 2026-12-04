# Data Model: 060b

## 1. Board Conversation Domain (internal/session/diary.go)

### ConversationKind

| Value | Meaning |
|---|---|
| `human_message` | Free-form operator instruction or question written to the board |
| `agent_reply` | Agent answer produced by `sofa_post_message` |
| `decision_request` | Structured question asked via `sofa_request_decision` |
| `decision_response` | Human selection answering a decision card |
| `rerun_divider` | Boundary record inserted when the workspace is reset for a rerun |

### ConversationEntry

| Field | JSON | Type | Notes |
|---|---|---|---|
| `ID` | `id` | `string` | Host-assigned stable identity |
| `TimelineSeq` | `timeline_seq` | `uint64` | Node-global strictly increasing order (`060c` allocates) |
| `Epoch` | `epoch` | `uint64` | Execution epoch that produced the entry |
| `CheckpointSeq` | `checkpoint_seq,omitempty` | `uint64` | Latest completed checkpoint at creation time |
| `Kind` | `kind` | `ConversationKind` | See table above |
| `Text` | `text,omitempty` | `string` | Free-form Markdown body |
| `WaitForConfirmation` | `wait_for_confirmation,omitempty` | `bool` | Human demands a pause before mutation |
| `CardID` | `card_id,omitempty` | `string` | Decision card identity |
| `DecisionKind` | `decision_kind,omitempty` | `string` | Decision card class |
| `Question` | `question,omitempty` | `string` | Decision question |
| `Context` | `context,omitempty` | `string` | Decision context |
| `Options` | `options,omitempty` | `[]string` | Offered choices |
| `Recommended` | `recommended,omitempty` | `string` | Recommended choice |
| `SelectedOption` | `selected_option,omitempty` | `string` | Human's selected choice |
| `Archived` | `archived,omitempty` | `bool` | Excluded from replay |
| `CreatedAt` | `created_at` | `time.Time` | Creation timestamp |

`Archived == true` entries are never rendered by `FormatInterleavedTimeline`.

### TimelineCheckpoint

| Field | Type | Notes |
|---|---|---|
| `Seq` | `uint64` | Checkpoint sequence number |
| `TimelineSeq` | `uint64` | 0 for legacy checkpoints |
| `Epoch` | `uint64` | Epoch that created the checkpoint |
| `FinalSHA` | `string` | Committed SHA of the checkpoint |
| `Diary` | `DiaryInput` | Structured diary to render |

Deliberately a projection: `internal/session` must not import `internal/checkpoint`.

## 2. Timeline Ordering

Deterministic merge order:

1. Legacy checkpoints (`TimelineSeq == 0`), ascending by `Seq`.
2. Every other item, ascending by `TimelineSeq`, stable by input order for ties.

`Archived` conversation entries are dropped before sorting. No map iteration is used.

## 3. Gate State Machine: `unrepliedHumanMessages`

```
                    drain interjection (n items)
   [0] ────────────────────────────────────────────► [n]
    ▲                                                  │
    │ sofa_post_message accepted                       │
    │ sofa_request_decision accepted                   │
    │ sofa_pause_for_human accepted                    │
    └──────────────────────────────────────────────────┘

   [n > 0] --sofa_complete_work / custom terminate--> REJECT
             (recordRejectedHandoff, protocol rejection text)
```

- Seed: `InitialUnrepliedHumanCount` (populated by `060c` on epoch recovery).
- Increment: exactly once per drained `HumanInterjection`, in every drain funnel
  (`DrainTurnInterjections`, `PreToolUse`, `WrapHostTool`).
- Clear: accepted `sofa_post_message`, `sofa_request_decision`, `sofa_pause_for_human`.
- Orthogonal: `mustPauseForHuman` (Gate 1) is still set by `WaitForConfirmation` and is not
  cleared by `sofa_post_message`.

## 4. Event Model

| Kind | Label | Emitted by | Payload |
|---|---|---|---|
| `EventHumanInterjection` | `human_interjection` | `GateController` (single emitter) | `Text` = interjection message |
| `EventBoardMessage` | `board_message` | `sofa_post_message` handler via `GateController.OnEvent` | `Text` = trimmed reply |

Both flow through `WorkerDaemon.nodeLogPipeline.Emit`, which applies
`Redactor.Scrub(ev.Text)` before publishing/archiving (slice 068).
