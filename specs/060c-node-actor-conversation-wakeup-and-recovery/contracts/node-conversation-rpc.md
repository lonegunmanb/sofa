# Contract: Node Conversation RPCs

All three RPCs exist on `NodeActor`, on `ClientStub` (Dapr), on `RemoteNodeControlPlane`
(Go sentinel errors) and on `runner.LocalNodeControlPlane` (local mode parity, Principle V).
Epoch fencing is structural: a stale epoch returns a lossless `StaleEpoch` flag and performs **no**
state mutation.

## 1. `ListConversation`

Request — `ListConversationReq`

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `run_id` | string | yes | echoed for audit |
| `node_addr` | string | yes | echoed for audit |
| `after_seq` | uint64 | no | cursor; `0` returns everything |

Response — `ListConversationResp`

| Field | Type | Notes |
|-------|------|-------|
| `ok` | bool | always true on a successful read |
| `entries` | `[]session.ConversationEntry` | `TimelineSeq > after_seq`, ascending; an entry that mirrors a FIFO item carries that item's identity in `ID` (§3.2) |
| `pending_unreplied_human_count` | int | current hard-gate counter |
| `current_epoch` | uint64 | epoch-agnostic read (no fencing) |

Errors: none for content; read-only and epoch-agnostic.

## 2. `PostBoardMessage`

Request — `PostBoardMessageReq`

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `run_id` | string | yes | |
| `node_addr` | string | yes | |
| `epoch` | uint64 | yes | must equal `state.CurrentEpoch` |
| `text` | string | yes | non-blank after `TrimSpace` |

Response — `PostBoardMessageResp`

| Field | Type | Notes |
|-------|------|-------|
| `ok` | bool | false on rejection |
| `stale_epoch` | bool | true when `epoch != CurrentEpoch` |
| `current_epoch` | uint64 | authoritative epoch |
| `seq` | uint64 | `TimelineSeq` of the persisted `agent_reply` |
| `reply` | string | latest `agent_reply` text the node can source (empty before the next turn) |
| `error_code` / `error_message` | string | `invalid_input`, `invalid_state`, `stale_epoch` |

Error table

| Condition | `ok` | `error_code` | Mutation |
|-----------|------|--------------|----------|
| stale epoch | false | `stale_epoch` (+`stale_epoch:true`) | none |
| blank text | false | `invalid_input` | none |
| node `SUCCEEDED`/`FALLBACK` | false | `invalid_state` | none (checked independently of `RunPaused`/`ManualPaused`) |
| pending `trap_human`/`trap_pr_closed` card | false | `invalid_state` | none (a trap card must be settled with `SubmitDecision`) |
| otherwise | true | — | `agent_reply` appended, `PendingUnrepliedHumanCount` reset to `0` |

## 3. `BootstrapSessionContext`

Request — `BootstrapSessionContextReq`

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `run_id` | string | yes | |
| `node_addr` | string | yes | |
| `epoch` | uint64 | yes | fenced |

Response — `BootstrapSessionContextResp`

| Field | Type | Notes |
|-------|------|-------|
| `ok` | bool | |
| `stale_epoch` | bool | true when `epoch != CurrentEpoch` |
| `current_epoch` | uint64 | |
| `checkpoints` | `[]checkpoint.CheckpointRecord` | ascending by `Seq`, each with `TimelineSeq` |
| `conversation` | `[]session.ConversationEntry` | ascending by `TimelineSeq` |
| `unreplied_human_count` | int | `PendingUnrepliedHumanCount` |
| `restored_checkpoint_seq` | uint64 | latest completed checkpoint `Seq`, else `0` |
| `next_timeline_seq` | uint64 | next unused timeline position |
| `pending_interjections` | `[]session.HumanInterjection` | drained by this call |

Error table

| Condition | `ok` | `stale_epoch` | Mutation |
|-----------|------|---------------|----------|
| `epoch != state.CurrentEpoch` (including `0`) | false | true | none (queue untouched) |
| fresh epoch | true | false | pending interjection queue drained atomically |

`epoch == 0` is **not** an "unspecified epoch": this is the only RPC that both reads and drains
state, so treating `0` as a wildcard would let a caller with no epoch consume another epoch's queue.
Every mutating RPC requires an exact epoch and this one is no exception.

`LocalNodeControlPlane.BootstrapSessionContext` implements the same fence with
`checkpoint.ErrStaleEpoch` and takes its single mutex **before** reading the epoch, so the checkpoint
list, the conversation, the counters, `next_timeline_seq` and the FIFO drain are one critical
section — no torn snapshot and no second delivery under concurrent bootstraps.

**Double-delivery guarantee**: the drain and the snapshot happen under one `a.mu` acquisition, so a
second call with the same epoch observes an empty queue instead of replaying the same message.

## 3.1 `EnqueueInterjection`

`EnqueueInterjectionReq` gains `RunPaused bool` (`json:"run_paused,omitempty"`). The rejection matrix
is evaluated in this order so a rejected call never mutates the board, the FIFO or the counter:

| Condition | Result | Mutation |
|-----------|--------|----------|
| blank message | `invalid_input` | none |
| `FAILED` + `RunPaused` | accepted, recorded only (no wake) | conversation + counter |
| `FAILED` + not paused | accepted, `prepareHumanWakeLocked` (`CurrentEpoch++`, prune, clear lease, `QUEUED_SLOT` event) | conversation + counter + queue |
| `PAUSED` / `RunPaused` | accepted, recorded only | conversation + counter |
| `SUCCEEDED` / `FALLBACK_TRIGGERED` | `invalid_state` — **regardless of pause** | none |
| pending trap card awaiting the human | `invalid_state` | none |

The terminal check must not sit inside a `!paused` branch: a paused terminal node is still terminal,
and silently incrementing `PendingUnrepliedHumanCount` on it leaves a counter that only a future
bootstrap can clear for a node that will never run again.

## 3.2 Interjection identity tagging

Every FIFO item that also produces a timeline entry is tagged with the producing identity, so the
runner can decide *by identity* whether a drained queue record is already on the timeline. The tag
lives in the entry's stable `ID` because `session.ConversationEntry` and `session.HumanInterjection`
are outside this slice's lock.

| Producer | FIFO record id | Mirroring entry identity |
|----------|----------------|--------------------------|
| `EnqueueInterjection` (chat) | the interjection's own `ID` | same `rec.ID` |
| `SubmitDecision` (card answer) | `decision:<card_id>` | same `decision:<card_id>` on the `decision_response` entry |
| `AdvanceForRework` (rework directive) | the interjection's own `ID` | same `rec.ID` (and the count is left untouched — a system directive is not an operator message) |

Encoding: `conv-<timeline_seq>` is extended to `conv-<timeline_seq>#int=<identity>`; the suffix is
never rendered in a prompt, and nothing parses `conv-` ids. `LocalNodeControlPlane` applies the same
tag in `EnqueueInterjection`/`BootstrapSessionContext`, since `internal/worker/runner` must not import
`internal/actor/node`.

Consumption rule for `mergePendingInterjections`:

| Situation | Result |
|-----------|--------|
| drained record id matches an entry identity | consumed silently — the entry already renders it |
| no identity match (pre-060c FIFO item, or a record written by a producer that never mirrors) | synthesized into the timeline exactly once |
| identical text on an unrelated entry | irrelevant — text is never compared, so the item is still delivered |

Regressions pin the tag at every producer: the node actor must tag the chat mirror, the decision
interjection **and** the rework directive, and the runner must render a mirrored card answer or rework
directive exactly once while still delivering a lookalike-text legacy item.

## 3.3 Standalone write transactions and the ownership lock

`LocalNodeControlPlane` is the authoritative implementation in standalone mode, so a write that
returns an error must be behaviourally a no-op — otherwise a retry duplicates a record and a
phase-boundary `refreshBoard` can observe a half-applied state (for example a cleared
`PendingUnrepliedHumanCount` after an agent reply that never reached disk).

| Concern | Rule |
|---------|------|
| every mutation | `snapshotLocked()` → mutate → `persistLocked` → `restoreLocked` + return the error on failure (`commitLocked`) |
| covered writers | `EnqueueInterjection`, `PostHumanBoardMessage`, `PostBoardMessage`, `SaveQCLedgerSnapshot`, `RegisterWorkBranch`, `BootstrapSessionContext` |
| ownership | `BootstrapSessionContext` and `AdvanceEpoch` share `c.mu`, so an epoch advance cannot interleave between the epoch fence and the drain; the drain additionally re-validates `CurrentEpoch` immediately before consuming the queue |
| lock order | `c.mu` → the embedded store's mutex; `c.mu` is an `RWMutex` and **not** reentrant, so bootstrap calls the store's `ListCheckpoints` directly instead of the `RLock`-taking wrapper |

Because the drain is transactional, a failed `persistLocked` restores the FIFO, the conversation, the
counter and `nextTimelineSeq`, so the undelivered items survive for a retry in the same process (the
Dapr path gets the same guarantee from the actor turn). Guarded by
`TestLocalNodeControlPlaneRollsBackFailedDrain`,
`TestLocalNodeControlPlaneRollsBackFailedBoardWrites` and
`TestLocalNodeControlPlaneSerializesBootstrapWithEpochAdvance`.

## 4. `RemoteNodeControlPlane` / `ClientStub` mapping

| RPC | Stub field | Remote wrapper |
|-----|-----------|----------------|
| `ListConversation` | `ClientStub.ListConversation` | `(entries, count, err)` |
| `PostBoardMessage` | `ClientStub.PostBoardMessage` | `(reply string, err)`; stale epoch → `checkpoint.ErrStaleEpoch` |
| `BootstrapSessionContext` | `ClientStub.BootstrapSessionContext` | `(*SessionBootstrap, error)`; stale epoch → `checkpoint.ErrStaleEpoch` |

`mapErrorCode` maps `invalid_state` to a plain error and `stale_epoch` to
`checkpoint.ErrStaleEpoch` so callers can use `errors.Is`.
