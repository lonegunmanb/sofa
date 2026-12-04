# Contract: RunActor Node Wake-up and Targeted Rerun

## 1. `RerunNode` targeting semantics

`RerunNodeReq` gains `ClearConversation bool` (`json:"clear_conversation,omitempty"`).

Per-node `node.ResetForRerunReq` construction inside the cascade loop:

| Node | `Reason` | `ClearBaseSHA` | `ClearInterjections` | `ClearConversation` |
|------|----------|----------------|----------------------|---------------------|
| `targetAddr` | `req.Reason` | `forceClearBase[addr]` | `true` | `req.ClearConversation` |
| downstream / suffix sibling | `""` | `true` | `true` | `false` |

Rationale: before this slice every cascade sibling received the target's `Reason`, so a sibling's
`rerun_divider`/`human_message` falsely attributed an operator note that was meant for one node.
`ClearConversation` is likewise target-only — clearing a sibling's board would delete decisions the
operator never asked to discard.

Unchanged: `ClearBaseSHA`, `forceClearBase`, `ClearInterjections`, the serialized-slice suffix
cascade (`serializedSliceSuffix`), merge cancellation and the `ResetForRerun` epoch++ semantics.

## 2. `WakeFailedNode`

```
WakeFailedNode(ctx, NotifyNodeEventReq{RunID, NodeAddr, Reason, Epoch}) -> (WakeFailedNodeResp, error)
```

| Step | Behaviour |
|------|-----------|
| 1 | Look up `st.Nodes[NodeAddr]`; missing → `ErrCodeNotFound`, no mutation |
| 2 | `rec.Status != FAILED` → `ErrCodeInvalidState`, no mutation |
| 3 | `Epoch > 0 && Epoch < rec.CurrentEpoch` → `StaleEpoch: true`, no mutation (idempotent) |
| 4 | `ClearConversation` → `ErrCodeInvalidState`, no mutation (a failed-node wake is not a rerun) |
| 5 | `st.ManualPaused` → `ErrCodeInvalidState` with the operator-pause message, no node call and no mutation: a manual pause is authoritative and only the operator may clear it |
| 6 | Call `NodeController.EnqueueInterjection(<reason>, RunPaused: st.ManualPaused)` and require `OK`; a rejected node RPC or a transport error returns before any Run state is touched |
| 7 | Require `resp.Epoch > rec.CurrentEpoch` — a node that stays parked (node-level `ManualPaused`/`PAUSED`, or a record-only wake) returns its existing epoch, so the wake is reported as `ErrCodeInvalidState` with no Run mutation |
| 8 | Adopt `resp.Epoch` as `rec.CurrentEpoch`; `rec.Status = QUEUED_SLOT`; `rec.ErrorMessage = ""` |
| 9 | Publish the Run transition **only** through `OnNodeEvent(&node.NodeEventNotification{Status: QUEUED_SLOT})` — the single transition implementation that `NotifyNodeEvent` also uses, so reminder re-mount and operator sync cannot drift between the two entry points. `ManualPaused` is never written here (step 5 already rejected that case) |
| 10 | `EnsureReconcileReminder` + `Reconcile` are refreshed when the run status was already `RUNNING` and therefore unchanged by step 9 |

**Non-destructive by construction**: the wake reuses the same `EnqueueInterjection` path as a human
board message, so the node actor performs its own `CurrentEpoch++`, queue and dispatch and the run
never routes through `ResetForRerun`. `ResetForRerun` sets `PENDING` and clears both `Checkpoints`
and `QCLedgerSnapshot`; a failed-node recovery must keep the ledger (the restored `QC-001` blocker is
the whole point of the recovery), so it must never be reached from this RPC.

**Ordering**: steps 1–8 are read-only on the Run, so a rejected node wake (transport error,
`ErrCodeInvalidState`, node-level pause, stale epoch) leaves `Status`, `ManualPaused`,
`ErrorMessage`, the node epochs and the persisted run document byte-identical.

**Sibling isolation**: steps 1–9 only touch `rec` and the Run header. A sibling still `FAILED` stays
`FAILED` in the read model; `NotifyNodeEvent` never rewrites it.

### 2.3 Fallback publication guard (`nodeMirrorMovedSince`)

`NodeActor.EnqueueInterjection` dispatches synchronously: on the FAILED branch it advances the epoch,
delivers the queued node events, and can deliver an authoritative `RUNNING` — or a fresh `FAILED` from
a child turn that fails immediately — **before the RPC returns**. The synthetic `QUEUED_SLOT` of step 8
must therefore never be published unconditionally, because `OnNodeEvent` deduplicates only against the
last acknowledged epoch/status pair and would accept an equal-epoch synthetic status over the
authoritative one (the Run read model regressing `RUNNING → QUEUED_SLOT`, or silently reopening a node
that just failed again).

Rule: before the RPC, capture the run's mirrored `CurrentEpoch`/`Status` for the target node. After the
node accepts, publish the synthetic `QUEUED_SLOT` and refresh the reconcile reminder **only when the
mirror still equals those pre-wake values** (`nodeMirrorMovedSince` returns `false`). When an
authoritative notification already moved the mirror, the synthetic publication and the reminder
refresh are skipped, and the response reports the freshly loaded node/run status (so a caller sees
`RUNNING`, never the synthetic `QUEUED_SLOT`). The rejected-wake invariance of steps 1–8 is unaffected:
this guard only gates the post-acceptance fallback. Pinned by
`TestRunActor_WakeFailedNodeKeepsTheDispatchedNodeStatus`, whose rig notifies the `RunActor` from a real
`NodeActor` whose enqueue dispatches successfully before returning, and which asserts the mirrored
status is the authoritative `RUNNING`.

## 3. `NotifyNodeEvent`

```
NotifyNodeEvent(ctx, NotifyNodeEventReq{...}) -> (NotifyNodeEventResp, error)
```

Applies one `node.NodeEventNotification` with the same targeted semantics, then delegates to
`OnNodeEvent` so there is exactly one status-transition implementation.

| Condition | Result |
|-----------|--------|
| stale epoch | `Accepted: false, StaleEpoch: true`, no mutation |
| duplicate acked event | `Accepted: true, Idempotent: true`, no second epoch bump |
| node `FAILED` + `QUEUED_SLOT`/`RUNNING` event | Run `FAILED → RUNNING` (unless manual pause), `ErrorMessage` cleared |

## 4. `OnNodeEvent` recovery extension

In `case node.StatusQueuedSlot, node.StatusRunning`:

```go
rec.Status = notice.Status
if !st.ManualPaused && st.Status == RunStatusFailed {
    st.Status = RunStatusRunning
    st.ErrorMessage = ""
}
if st.Status == RunStatusWaitingHuman && !hasWaitingHuman(&st) {
    st.Status = RunStatusRunning
}
```

`case node.StatusFailed` is untouched: seeing a wake event for node A must not stop recording a
failure for node B, and must not clear B's `FAILED` record.

`shouldReconcile` is set so the reconcile reminder is re-mounted through the existing
`EnsureReconcileReminder(...)` call after the unlock.
