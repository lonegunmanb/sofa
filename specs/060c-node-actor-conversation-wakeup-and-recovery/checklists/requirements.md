# Requirements Checklist: 060c

## Scope & Governance

- [x] Slice is single-purpose and matches the blueprint `docs/stage6/060c-*.md` scope.
- [x] No REST/WebSocket handler, no `web/`, no `internal/cli/` change.
- [x] No HCL/golden re-implementation; `golden.*` untouched.
- [x] No `.git/` or `.sofa/` mutation; the host owns commits.
- [x] All edited files are inside the declared scope lock.

## Data model

- [x] `CheckpointRecord.TimelineSeq` added with `json:"timeline_seq,omitempty"` after `Seq`.
- [x] `Seq` remains the 1-based per-node checkpoint ordinal.
- [x] `Clone()` preserves `TimelineSeq` (value field).
- [x] Persisted node state gains `NextTimelineSeq`, `Conversation`, `PendingUnrepliedHumanCount`.
- [x] Read model (`GetState`) exposes the conversation and the counter.
- [x] Legacy state files cannot reuse a `TimelineSeq` (`ensureDefaults` repair).

## NodeActor behaviour

- [x] One `nextTimelineSeqLocked` allocator; no two records share a sequence.
- [x] `BeginCheckpoint` stamps `TimelineSeq` in the same critical section as `Seq`.
- [x] Every conversation producer allocates from the same helper.
- [x] Wake matrix order: blank → terminal reject (independent of pause) → trap reject (independent of
      pause) → RunPaused record-only → FAILED recover → WAITING_HUMAN resume → RUNNING inject →
      record-only.
- [x] `FAILED` wake retains `QCLedgerSnapshot`, bumps epoch, sets `QUEUED_SLOT`, dispatches.
- [x] `WAITING_HUMAN` wake invalidates the stale card; trap cards are rejected with the epoch
      unchanged.
- [x] `SUCCEEDED`/`FALLBACK` wake rejected with no state write, even when `RunPaused`/`ManualPaused`.
- [x] Trap rejection creates no `human_message` and does not increment the counter.
- [x] `PostBoardMessage` epoch-fences, rejects blank text/terminal nodes and a pending trap card.
- [x] `ListConversation` honours the `AfterSeq` cursor, ascending.
- [x] `BootstrapSessionContext` is one atomic read + drain (no double delivery) and requires an exact
      epoch (`0` included); the local control plane takes its mutex before reading the epoch.
- [x] `ResetForRerun` consumes `Reason` and honours `ClearConversation`.

## RunActor

- [x] `Reason` and `ClearConversation` are targeted at the rerun target only.
- [x] Cascaded sibling reset keeps `ClearBaseSHA`/`ClearInterjections` semantics.
- [x] `FAILED → RUNNING` recovery only when not manual-paused.
- [x] `WakeFailedNode` is non-destructive (`EnqueueInterjection`, ledger kept), rejects
      `ManualPaused`/`ClearConversation`, and mutates the run only after the node accepts.
- [x] A sibling `FAILED` node stays `FAILED` when another is woken.
- [x] Stale-epoch `NotifyNodeEvent` is idempotent.

## Runner & Daemon

- [x] `NodeControlPlane` gains the conversation surface; local mode implements it.
- [x] Turn-1 prompt carries the interleaved timeline exactly once (no duplicated diary).
- [x] `InitialUnrepliedHumanCount` propagated from the bootstrap.
- [x] Waiting-human fallback diary carries the asked question.
- [x] Board decision context injected read-only into negotiation/QC prompts, refreshed at every phase
      boundary so mid-epoch messages reach the same epoch's QC audit.
- [x] Timeline replays only `COMPLETE` records up to the aligned watermark; a drained-but-unmirrored
      interjection is delivered exactly once.
- [x] QC ledger snapshot restored on every epoch, including a node that failed before its first
      complete checkpoint.
- [x] Auto-pause diary scrubbed before `SaveCheckpoint`, not only on the returned outcome.
- [x] `PostBoardMessage.Text` scrubbed by the 068 redactor before leaving the daemon.
- [x] `DecisionRequest` question/context/options scrubbed before `ReportNodeOutcome`.

## Verification

- [x] Every story has RED tests written and run before the implementation.
- [x] `gofmt -l .` empty.
- [x] `go vet ./...` clean.
- [x] Targeted `-race` suite green.
- [x] Full `go test ./... -count=1` green.
- [x] `tasks.md` has no unchecked task.
- [x] QC-008 cross-crash replay, QC-exhaustion recovery and the board-message notification wake are
      covered end to end on the real `NodeActor`/runner transitions.
