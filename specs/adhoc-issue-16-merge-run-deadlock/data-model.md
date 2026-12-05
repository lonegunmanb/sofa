# Data Model: merge notification tip ownership

## `merge.MergeCandidateNotification` (producer: `MergeActor`, consumer: `RunActor`)

| Field | Type | Owner (writes) | Notes |
|-------|------|----------------|-------|
| `request_id` | string | MergeActor ticket | Outbox clearing key; never rewritten at delivery. |
| `run_id` | string | MergeActor ticket | Run routing. |
| `merge_node_addr` | string | MergeActor ticket | Merge record lookup key. |
| `merge_epoch` | uint64 | MergeActor ticket | Epoch fencing; consumer rejects `mRec.MergeEpoch > notice.MergeEpoch`. |
| `source_node_addr` | string | MergeActor ticket | Merge track key. |
| `source_epoch` | uint64 | MergeActor ticket | Stale-source fencing. |
| `candidate_branch` | string | MergeActor ticket | Informational. |
| `target_branch` | string | MergeActor ticket | Fallback branch when `Result.TargetBranch` is blank. |
| `result.status` | `runner.MergeStatus` | Worker / MergeActor report | Drives the merge track event. |
| `result.latest_target_sha` | string | **MergeActor** (stamped at delivery) | Authoritative tip; refreshed from `state.LatestTargetSHA` for `SUCCEEDED` immediately before the notifier call. |
| `result.merged_commit_sha` | string | Worker / MergeActor report | Secondary tip precedence in the consumer. |
| `result.target_branch` | string | Worker / MergeActor report | Wins verbatim over `notification.target_branch`. |
| `result.failure_report` | string | Worker / MergeActor report | Rework/failure reason. |
| `error_message` | string | MergeActor | Fallback failure reason. |
| `occurred_at` | time | MergeActor | Audit only. |

Invariant: the delivered copy is the only value `RunActor` sees. `MergeActor` never rewrites the
durable `PendingAcks` row while stamping, so retries stay idempotent.

## `merge.MergeAckResult` (producer: `RunActor`, consumer: `MergeActor`)

| Field | Type | Meaning |
|-------|------|---------|
| `accepted` | bool | `true` clears the outbox row via `AckAccepted`/`AckDuplicateNoOp`. |
| `duplicate` | bool | `AckDuplicateNoOp`. |
| `ignored_stale` | bool | `AckStaleOrDeleted` (row cleared, no retry). |
| `run_status` | string | `DELETED` also maps to `AckStaleOrDeleted`. |
| `error_code` | string | `NOT_FOUND` maps to `AckStaleOrDeleted`. |

## `run.persistedRunState` merge record (`nodeStateRecord`)

| Field | Owner | Notes |
|-------|-------|-------|
| `latest_target_sha` | `applyMergeCompletedLocked` | Written from the locally derived tip: `notice.Result.LatestTargetSHA` → `merged_commit_sha` → existing record tip. Only when `AdvanceTargetTipSHA` is true. |
| `commit_sha` | `applyMergeCompletedLocked` | Mirrors `latest_target_sha`. |
| `merge_candidates[source]` | `applyMergeTrackTransition` | Frozen track state machine; unchanged. |
| `rework_counts[source]` | `applyMergeReworkLocked` | Frozen; unchanged. |

## `merge.persistedMergeState`

| Field | Owner | Notes |
|-------|-------|-------|
| `latest_target_sha` | MergeActor report/cancel paths | Single source of truth stamped onto outgoing `SUCCEEDED` notices. |
| `pending_acks` | MergeActor outbox | Cleared by `request_id` only. |
