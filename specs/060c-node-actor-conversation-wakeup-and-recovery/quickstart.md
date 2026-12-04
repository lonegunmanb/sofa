# Quickstart: 060c

## Run only this slice's tests

```bash
# Checkpoint model
go test ./internal/checkpoint/... -count=1 -run 'TimelineSeq'

# NodeActor conversation, wake matrix, bootstrap, rerun
go test ./internal/actor/node/... -count=1 -run 'Conversation|TimelineSeq|Wake|Interjection|Bootstrap|PostBoardMessage|ResetForRerun'

# RunActor targeted rerun + failed-node wake
go test ./internal/actor/run/... -count=1 -run 'Rerun|WakeFailed|NotifyNodeEvent'

# Runner timeline replay, diary fallback, board prompt context, recovery, redaction
go test ./internal/worker/runner/... -count=1 -run 'Timeline|Bootstrap|Unreplied|BoardDecision|WaitingHuman|Watermark|QCExhaustion|ScrubsAutoPause'

# Daemon redaction of board text and DecisionRequest
go test ./internal/worker/daemon/... -count=1 -run 'Redact|Scrub|BoardMessage|DecisionRequest|SecretRedactor'

# QC recovery scenarios end to end (cross-crash replay, QC exhaustion, board-message wake)
go test ./internal/actor/node/... -count=1 -run 'CrossCrash'
go test ./internal/actor/run/... -count=1 -run 'WakeFailed|BoardMessageNotification'
```

## Full slice gate

```bash
gofmt -l .
go vet ./...
go test ./internal/checkpoint/... ./internal/actor/node/... ./internal/actor/run/... \
        ./internal/worker/runner/... ./internal/worker/daemon/... -count=1 -race
go test ./... -count=1
```

All Tier 1: no Dapr sidecar, no container runtime, no network.

## Manual sanity walk-through

1. `EnqueueInterjection` on a `FAILED` node → response status `QUEUED_SLOT`, `GetState` shows
   `CurrentEpoch` incremented, `QCLedgerSnapshot` still populated, one `human_message` in
   `Conversation`.
2. `EnqueueInterjection` (a human board message) on a `WAITING_HUMAN` node with a `request_decision`
   card → the node resumes in a new epoch and the card becomes `ANSWERED` with the chat text as its
   `AnswerText`, so `SubmitDecision` can no longer accept it; the trap variant returns
   `ErrInvalidDecision`, bumps no epoch and records nothing. `PostBoardMessage` is the *agent's*
   `sofa_post_message` reply: it appends `agent_reply`, zeroes `PendingUnrepliedHumanCount` and
   rejects a stale epoch, blank text or a terminal node.
3. `BootstrapSessionContext` twice with the same epoch → the second call returns no pending
   interjections (no double delivery). With epoch `0` or a stale epoch it returns the fence error and
   drains nothing.
4. `ResetForRerun{ClearConversation:true, Reason:"retry"}` → every earlier entry `Archived`, the
   counter reset, and `"retry"` appended as the first counted `human_message` of the new
   conversation. Without the flag the history survives behind a `rerun_divider` and `"retry"` is
   appended as a counted `human_message`.

5. `WakeFailedNode` → the node takes a new epoch through `EnqueueInterjection` (ledger and checkpoints
   intact), the run turns `RUNNING` only after the node accepts, and `ManualPaused` or
   `ClearConversation` is rejected without touching the run.
6. A board message posted on the real `NodeActor` for one of two `FAILED` siblings → only that node is
   woken; the sibling stays `FAILED` (no explicit `WakeFailedNode` needed).
