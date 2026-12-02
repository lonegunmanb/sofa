# Data Model: Merge Actor to Run Actor Handoff Recovery

## MergeCandidateNotification

Existing terminal notice persisted while awaiting Run acknowledgement.

**Required fields**:

- `RequestID`: stable idempotency key for the candidate delivery.
- `RunID`: target Run actor.
- `MergeNodeAddr`: Run-side merge record.
- `MergeEpoch`: merge generation.
- `SourceNodeAddr`: candidate producer.
- `SourceEpoch`: producer generation.
- `Result`: merge status and target metadata.
- `OccurredAt`: terminal outcome time.

**Validation**:

- The candidate tuple `(RunID, MergeNodeAddr, MergeEpoch, SourceNodeAddr, SourceEpoch)` identifies one logical ticket.
- Pending notices are unique by `RequestID` and preserve creation order.

## PersistedMergeState.PendingAcks

Ordered list of terminal notices not yet acknowledged by the Run.

**Rules**:

- Appended in the same atomic save as terminal ticket history.
- Removed on `AckAccepted`, `AckDuplicateNoOp`, or `AckStaleOrDeleted`.
- Retained on transport error or `AckRetryableError`.
- Empty list unregisters `merge-ack-retry`.

## MergeAckResult

Wire-neutral acknowledgement result returned by a `RunMergeNotifier`.

**Fields**:

- `Accepted`: Run committed or idempotently recognized the notice.
- `IgnoredStale`: notice belongs to a fenced or deleted Run state.
- `RunStatus`: current Run lifecycle status, if known.
- `ErrorCode`: stable Run error code, including `NOT_FOUND`.

## MergeCandidateTrack

Run-side lifecycle for one merge source.

| Field | Type | Rules |
| --- | --- | --- |
| `SourceEpoch` | `uint64` | Immutable epoch for this tracked delivery. |
| `TargetSourceEpoch` | `uint64` | Set to `SourceEpoch + 1` on first rework. |
| `RequestID` | `string` | Latest accepted enqueue/notice idempotency key. |
| `State` | `protocol.MergeTrackState` | Controlled exclusively by `LookupMergeTransition`. |
| `ReworkBaseSHA` | `string` | Base SHA locked for the target source epoch. |
| `ReworkBasedSource` | `string` | Source ref paired with `ReworkBaseSHA`. |
| `ReworkReason` | `string` | Human-readable conflict reason forwarded to the source node. |

**Validation**:

- `REWORK_ADVANCING` requires a non-zero `TargetSourceEpoch`.
- `MERGED` and `FAILED` are terminal for the same tracked source epoch.
- A duplicate rework notice may request another advancement RPC but must not increment `ReworkCounts`.
- A newer source epoch creates a new tracking generation after `SOURCE_EPOCH_ADVANCED`.

## nodeStateRecord.MergeCandidates

Map from canonical source node address to `MergeCandidateTrack`.

**Compatibility**:

- On load, missing structured entries are reconstructed from legacy `EnqueuedSources` strings.
- Every write keeps `EnqueuedSources[source]` equal to the string form of `State`; removing a track removes the mirror entry.
- Cascade reset clears both maps.

## AdvanceForReworkReq.ExpectedEpoch

Optional idempotency fence for node epoch advancement.

**Rules**:

- `0` preserves unconditional legacy advancement.
- Positive value equal to current epoch aligns only the pinned base pair and does not increment.
- Positive value below current epoch returns the current state without increment.
- Positive value above current epoch performs the legacy advancement exactly once.

## Target Tip

The commit SHA at the authoritative merge target tip.

**Rules**:

- Non-shared merge completion consults the merge actor's current tip when needed.
- A delayed old notice must not overwrite a newer accepted tip.
- Valid progress clears the merge node's `ErrorMessage`.
- Shared-target `CommitSHA` advances only from a newly completed candidate.
