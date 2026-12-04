# Data Model: 060c

## 1. `checkpoint.CheckpointRecord` (persisted, append-only)

```go
type CheckpointRecord struct {
    Seq         uint64    // per-node 1-based checkpoint ordinal (unchanged)
    TimelineSeq uint64    // NEW: node-wide monotonic timeline position, shared with conversation entries
    Epoch       uint64
    Branch      string
    InitialSHA  string
    FinalSHA    string
    ArtifactsSnapshot *blob.ObjectMeta
    Diary       session.DiaryInput
    Status      string
}
```

- `TimelineSeq` is `omitempty` and `0` for legacy records written before this slice.
- `Clone()` copies the value field; no extra work is required.
- A record is never rewritten after completion; `AppendFinalSHA`/`CompleteCheckpoint` only mutate the
  still-`PENDING` record's SHA/status.

## 2. `persistedNodeState` additions (`internal/actor/node`)

```go
NextTimelineSeq            uint64                        // next unused TimelineSeq
Conversation               []session.ConversationEntry   // append-only board conversation
PendingUnrepliedHumanCount int                           // hard-gate counter
```

`ensureDefaults` seeds `NextTimelineSeq` to `max(TimelineSeq over Checkpoints and Conversation)+1`
so a legacy state file cannot re-use a sequence number.

## 3. `TimelineSeq` allocation order

A single allocator is used inside `a.mu`:

```go
func (a *NodeActor) nextTimelineSeqLocked(state *persistedNodeState) uint64
```

Call sites, in creation order:

| # | Call site | Entry / record |
|---|-----------|----------------|
| 1 | `BeginCheckpoint` | `CheckpointRecord.TimelineSeq` (same critical section as `Seq`) |
| 2 | `EnqueueInterjection` (human branch) | `human_message` |
| 3 | `PostBoardMessage` (agent `sofa_post_message` reply) | `agent_reply` (counter reset to `0`) |
| 4 | `ReportNodeOutcome` | `decision_request` |
| 5 | `SubmitDecision` | `decision_response` (annotating the card entry) |
| 6 | `AdvanceForRework` | `rework_instruction` human message |
| 7 | `ResetForRerun` | `rerun_divider` (retained mode) plus a counted `human_message` carrying `Reason` (both modes, when non-empty) |

Invariant: no checkpoint and no conversation entry may share a `TimelineSeq`; strictly increasing in
creation order. Guarded by `TestNodeActor_TimelineSeqMonotonicAcrossCheckpointsAndConversation`.

### 3.1 Standalone (`LocalNodeControlPlane`) parity

The local control plane owns the same allocator, because it — not the Dapr actor — is what standalone
recovery replays:

| Concern | Dapr | Standalone |
|---------|------|------------|
| allocating | `nextTimelineSeqLocked` under `a.mu` (checkpoint + entries) | `allocateTimelineSeqLocked` under `c.mu` — highest of the conversation entries **and** the checkpoint→timeline map, plus one |
| persistence | checkpoint record + node state | `persistedControlPlaneState.nextTimelineSeq` + `checkpointTimelineSeqs` |
| projection | `CheckpointRecord.TimelineSeq` set directly | `BeginCheckpoint` records `checkpointTimelineSeqs[Seq] = allocate()`, and `ListCheckpoints`/the bootstrap snapshot project it onto every record whose `TimelineSeq` is still `0` |

Without the projection a locally persisted checkpoint carries `TimelineSeq == 0`, and
`session.FormatInterleavedTimeline` sorts zero-sequence checkpoints *before* every message — so a
checkpoint taken after a board message would replay ahead of it, the exact opposite of the Dapr
ordering. Guarded by `TestLocalNodeControlPlaneInterleavesCheckpointsWithBoardMessages` (message →
checkpoint → message → reload the state file → assert the rendered order).

**Write atomicity and epoch ownership.** The same allocator is only sound if a failed write cannot
half-apply: every `LocalNodeControlPlane` mutation snapshots the fields it is about to touch, persists,
and restores the snapshot on error, so `nextTimelineSeq` never leaks a position for a record that was
not committed and a retry cannot duplicate an entry. `AdvanceEpoch` takes `c.mu` — the same ownership
lock `BootstrapSessionContext` holds across its fence-and-drain — so an authoritative epoch bump can
never interleave between the comparison and the drain. See `contracts/node-conversation-rpc.md` §3.3.

## 4. `session.ConversationEntry` persisted shape (already exists, reused verbatim)

| Field | Meaning |
|-------|---------|
| `ID` | stable entry id (`conv-<timeline_seq>`), extended with `#int=<identity>` when the entry mirrors a FIFO interjection (see `contracts/node-conversation-rpc.md` §3.2) |
| `TimelineSeq` | position on the node timeline |
| `Epoch` | `state.CurrentEpoch` at creation |
| `CheckpointSeq` | latest completed checkpoint `Seq` (0 when none) |
| `Kind` | `human_message` / `agent_reply` / `decision_request` / `decision_response` / `rerun_divider` |
| `Text` | human text / agent reply / divider reason |
| `WaitForConfirmation` | `true` for `trap_*` decision requests |
| `CardID`, `DecisionKind`, `Question`, `Context`, `Options`, `Recommended` | decision request payload |
| `SelectedOption` | decision response answer |
| `Archived` | set by `ClearConversation`; filtered out of the replay |
| `CreatedAt` | `a.clock()` |

## 5. Wake-up state machine

`EnqueueInterjection` / `PostBoardMessage` evaluate in this exact order.

| # | Condition | Epoch | Node status | Conversation | Conversation card | Result |
|---|-----------|-------|-------------|--------------|-------------------|--------|
| 1 | blank message | unchanged | unchanged | none | — | `ErrInvalidInput`, nothing written |
| 2 | `SUCCEEDED` / `FALLBACK` / terminal | unchanged | unchanged | none | — | `ErrInvalidState`, nothing written — evaluated **before** the pause branches so a paused terminal node is still rejected |
| 3 | pending `trap_human`/`trap_pr_closed` card | unchanged | unchanged | none | card stays `PENDING` | `ErrInvalidDecision`, nothing written — independent of the pause state |
| 4 | `req.RunPaused` (or `ManualPaused`/`PAUSED`) | unchanged | unchanged | `human_message` + counter++ | — | accepted, no dispatch |
| 5 | `FAILED` | `++` | `QUEUED_SLOT` | `human_message` + counter++ | `QCLedgerSnapshot` retained | save, deliver events, dispatch epoch |
| 6 | `WAITING_HUMAN` + non-trap pending card (or no card) | `++` | `QUEUED_SLOT` | `human_message` + counter++ | card `ANSWERED` with `AnswerText`/`AnsweredAt` from the chat text | save, deliver events, dispatch epoch |
| 7 | `RUNNING` | unchanged | unchanged | `human_message` + counter++ | — | existing mid-flight injection (unchanged) |
| 8 | any other non-terminal status | unchanged | unchanged | `human_message` + counter++ | — | recorded only |

`PostBoardMessage` (the agent reply) evaluated in this order:

| # | Condition | Result |
|---|-----------|--------|
| 1 | stale `epoch` | `stale_epoch`, nothing written |
| 2 | blank text | `invalid_input`, nothing written |
| 3 | `SUCCEEDED` / `FALLBACK` | `invalid_state`, nothing written (independent of pause) |
| 4 | pending `trap_human`/`trap_pr_closed` card | `invalid_state` — must be settled with `SubmitDecision`; board, FIFO and counter untouched |
| 5 | otherwise | `agent_reply` appended, `PendingUnrepliedHumanCount = 0` |

Epoch bump mirrors `OnWorkerDead` / the `SubmitDecision` resume branch exactly:
`CurrentEpoch++`, `prunePendingIntermediateEventsBelowEpoch`, `clearLeaseLocked`,
`Status = StatusQueuedSlot`, upsert `NodeEventNotification{Epoch: newEpoch, Status: QUEUED_SLOT}`,
`saveStateLocked`, unlock, `deliverPendingNodeEvents`, `dispatchCurrentEpoch(ctx, newEpoch, true)`.

Reason for the strict order: an operator pause must never be silently overridden by a chat message,
and a trap card must never be bypassed — the trap gate is the only path that can release a
human-merged/closed PR decision.

## 6. `PendingUnrepliedHumanCount` counting rules

| Event | Delta |
|-------|-------|
| `human_message` entry | `+1` |
| successful agent `PostBoardMessage` reply (`agent_reply`) | `0` (counter reset to `0`) |
| `decision_request` | `0` |
| `decision_response` | `0` |
| `rerun_divider` | `0` (`ClearConversation` first resets the counter to `0` for its archive boundary) |
| rejected wake (`SUCCEEDED`/`FALLBACK` at any pause state, trap card, stale epoch) | no entry, no count |
| rejected agent reply (`SUCCEEDED`/`FALLBACK`, pending trap card) | no entry, no reset |
| `trap_human`/`trap_pr_closed` rejection | no `human_message` entry, no count |
| `ResetForRerun{ClearConversation:true}` | reset to `0`, then `+1` when `Reason != ""` |

## 7. `SessionBootstrap` (runner DTO)

| Field | Source |
|-------|--------|
| `Checkpoints []checkpoint.CheckpointRecord` | `state.Checkpoints` (with `TimelineSeq`) |
| `Conversation []session.ConversationEntry` | `state.Conversation` (archived included; filtered by the renderer) |
| `UnrepliedHumanCount int` | `state.PendingUnrepliedHumanCount` |
| `RestoredCheckpointSeq uint64` | highest `Status == completed` checkpoint `Seq`, else 0 — a *watermark*, not the restoration decision: `RecoverLatestAligned` may align to an older record, and the runner trusts that result (`RecoveryResult.Record.Seq`) |
| `NextTimelineSeq uint64` | `state.NextTimelineSeq` |
| `PendingInterjections []session.HumanInterjection` | drained atomically by the same call |
| `CurrentEpoch uint64` | `state.CurrentEpoch` |

## 8. Run-level wake and epoch quota

| Transition | Trigger | Guard |
|------------|---------|-------|
| node `FAILED` → `QUEUED_SLOT`, `CurrentEpoch++` | `EnqueueInterjection` on a failed, unpaused node | non-destructive: `Checkpoints` and `QCLedgerSnapshot` are kept, so the new epoch inherits the open `QC-*` ledger |
| `Run. FAILED` → `RUNNING`, `ErrorMessage = ""` | `OnNodeEvent` receives `QUEUED_SLOT`/`RUNNING` for that node | `!ManualPaused`; sibling `FAILED` records are untouched |
| `WakeFailedNode` | explicit operator/RPC wake | rejects `ManualPaused` and `ClearConversation`; calls `NodeController.EnqueueInterjection` **before** mutating the run, and adopts the returned epoch |

The new epoch always gets a fresh `max_qc_rounds`, `max_gatekeeper_reworks` and `tool_call_quota`
because the round counters live in the runner process for that epoch only; the `QCLedgerSnapshot`
survives, which is what carries `QC-001` into the recovered audit.

### `PendingUnrepliedHumanCount` across epochs

- The startup bootstrap is the single atomic seed (`InitialUnrepliedHumanCount`).
- Every phase boundary refreshes from `ListConversation(ctx, 0)`, so a rework never re-demands an
  already-answered message and the QC audit sees the current board.
- Only an agent `sofa_post_message`, a `ClearConversation` reset, or a fresh bootstrap can clear it.
