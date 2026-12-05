# Contract: Merge candidate notification delivery

**Boundary**: `MERGE_TO_RUN` (`protocol.BoundaryMergeToRun`), outbox state `PENDING_ACK`.

## Producer obligations (`MergeActor`)

1. Persist the notification into `PendingAcks` in the same `saveStateLocked` transaction that
   finalises the ticket.
2. Before invoking `RunMergeNotifier.OnMergeCandidateResult`, under `a.mu`:
   - take `notice := state.PendingAcks[0]`;
   - `outgoing := notice`;
   - if `notice.Result.Status == runner.MergeStatusSucceeded` and
     `strings.TrimSpace(state.LatestTargetSHA) != ""`, set
     `outgoing.Result.LatestTargetSHA = state.LatestTargetSHA`;
   - release `a.mu` and call the notifier with `outgoing`.
3. Never mutate the durable `PendingAcks` row while stamping.
4. Clear the row keyed by `notice.RequestID` only, using
   `protocol.LookupOutboxTransition(BoundaryMergeToRun, OutboxPendingAck, verdict)`; on an empty
   outbox unregister `DefaultAckRetryReminderName`.
5. `ReportCandidateResult`, `failHeadTicket`, and dispatcher-failure rows all reach the notifier
   through `flushPendingAcks`, so the stamping point above covers every delivery path.

## Consumer obligations (`RunActor`)

1. `OnMergeCandidateResult` MUST NOT call any `MergeActor` method.
2. Success tip precedence, evaluated locally:
   1. `notice.Result.LatestTargetSHA` (first non-blank value, bytes preserved verbatim);
   2. `notice.Result.MergedCommitSHA` (first non-blank value);
   3. existing `rec.LatestTargetSHA` (applied inside `applyMergeCompletedLocked`).
3. Non-success statuses keep their frozen behavior:
   - `REWORK_REQUIRED`: `applyMergeReworkLocked`, rework counts, `REWORK_ADVANCING`, and tip rules
     unchanged;
   - stale epoch / duplicate: `IgnoredStale` / `Duplicate` verdicts unchanged;
   - `FAILED`: `applyMergeFailedLocked` unchanged.
4. Epoch fencing, `IgnoredStale`, and `Duplicate` detection MUST NOT be weakened.

## Acknowledgement mapping (frozen)

| Consumer result | Verdict | Outbox effect |
|-----------------|---------|---------------|
| `accepted=true, duplicate=false` | `AckAccepted` | cleared |
| `accepted=true, duplicate=true` | `AckDuplicateNoOp` | cleared |
| `ignored_stale` / `NOT_FOUND` / `DELETED` | `AckStaleOrDeleted` | cleared |
| error / not accepted | `AckRetryableError` | retained + `merge-ack-retry` timer |

## Example

```
merge state: latest_target_sha = "shaNew"
pending ack: { request_id: "req-1", result: { status: "SUCCEEDED", latest_target_sha: "" } }

delivered notice: { request_id: "req-1", result: { status: "SUCCEEDED", latest_target_sha: "shaNew" } }
run actor: ok -> Accepted=true -> pending ack cleared by "req-1", reminder unregistered
run merge record: latest_target_sha = "shaNew"
```
