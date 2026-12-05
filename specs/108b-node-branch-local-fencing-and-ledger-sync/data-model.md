# Data Model: 108b — local branch fencing and ledger sync

All new fields are additive and `omitempty`, so pre-108b persisted state (NodeActor and RunActor)
remains readable.

## 1. `node.DispatchSpec` / `node.StartOrResumeReq`

| Field | Type | JSON | Purpose |
| --- | --- | --- | --- |
| `ProtectedSources` | `[]git.SourceRef` | `protected_sources,omitempty` | The Run ledger's canonicalized protected source refs, handed to the node so it can fence branch registrations locally without calling the RunActor. |

`git.SourceRef{ URL string; Branch string }`.

Propagation rules:

- `RunActor.prepareWorkerDispatchLocked` sets it from the restored `st.Ledger` snapshot
  (`slices.Clone`), so the node sees exactly the ledger's notion of a protected source.
- `node.mergeDispatchSpec` copies it **only when `req.ProtectedSources != nil`** (matches the
  existing field-merge style: a nil slice never erases a previously persisted set).
- `node.cloneDispatchSpec` deep-copies it with `slices.Clone`.

## 2. `node.NodeEventNotification.RegisteredBranches`, `PauseNodeResp.RegisteredBranches`, `GetNodeStateResp.RegisteredBranches`

| Field | Type | JSON | Purpose |
| --- | --- | --- | --- |
| `RegisteredBranches` | `[]git.BranchEntry` | `registered_branches,omitempty` | Full snapshot of the node's registered work/checkpoint branches, piggybacked on every state event and every read that the RunActor uses during `DeleteRun`. |

`git.BranchEntry{ RepoURL, Branch, BaseSHA string; Kind BranchKind; OwnerNode string; Epoch uint64;
Registered bool }`.

Snapshot construction — `collectRegisteredBranchesLocked(state *persistedNodeState)`:

1. iterate `RegisteredWorkBranches` → `Kind: git.KindWorkBranch`;
2. iterate `RegisteredCheckpointBranches` → `Kind: git.KindCheckpointBranch`;
3. `OwnerNode = state.NodeAddr`, `Registered = true`;
4. stable sort by `(RepoURL, Branch, Epoch)` — deterministic, so the RunActor merge is order
   independent and tests can assert exact slices.

The snapshot is stamped inside `upsertPendingEventAck` (all ten `NodeEventNotification`
construction sites route through it) and explicitly on `PauseNodeResp` / `GetNodeStateResp`.

## 3. `node.persistedNodeState.PendingBranchRegs`

| Field | Type | JSON | Purpose |
| --- | --- | --- | --- |
| `PendingBranchRegs` | `[]RegisterManagedBranchReq` | `pending_branch_regs,omitempty` | Durable FIFO of branch registrations not yet acknowledged by the RunActor. Deep-cloned with `slices.Clone` in `clone()`; `saveStateLocked` before the async publish, so a crash loses nothing. |

`RegisterManagedBranchReq{ RunID, NodeAddr string; Epoch uint64; RepoURL, Branch, BaseSHA string;
Kind git.BranchKind }`.

Queue discipline:

- **dedupe key** `BranchOutboxMessageID(req)`; an already-queued registration (same fields) is not
  appended twice;
- **FIFO** head is `PendingBranchRegs[0]`; a registration is removed only by the ack path;
- **head-of-line priority** over `PendingEventAcks` (the RunActor must know the branch before it
  reduces the event that references it).

## 4. `node.BranchOutboxMessageID`

```
BRANCH|<run_id>|<node_addr>|<epoch>|<kind>|<branch>
```

- Exactly `fmt.Sprintf("BRANCH|%s|%s|%d|%s|%s", req.RunID, req.NodeAddr, req.Epoch, req.Kind, req.Branch)`.
- Disjoint from slice 108's `STATE|...` and `TRAP|...` `NodeOutboxMessageID` values, so
  `AckOutbox` can address rows in either queue by `MessageID` alone.
- Deterministic: a re-delivery of the same registration produces the same ID, which is what makes
  `RelayBus` settlement idempotent.

## 5. `mergeBranchEntriesIntoLedgerLocked` semantics

Signature: `func (a *RunActor) mergeBranchEntriesIntoLedgerLocked(st *persistedRunState, entries []git.BranchEntry) bool`

| Step | Condition | Effect |
| --- | --- | --- |
| 0 | `len(entries) == 0` | return `false` (no ledger write, no snapshot churn) |
| 1 | always | `restoreLedger(st.Ledger)`; on error return `false` (never destroy a corrupt snapshot) |
| 2 | `Lookup(entry.RepoURL, entry.Branch)` miss | `Register(...)` and mark changed on success |
| 3 | hit, `entry.Epoch < existing.Epoch` | `continue` — stale snapshot, monotonicity (I5) |
| 4 | hit, `entry.Epoch == existing.Epoch && entry.BaseSHA == existing.BaseSHA` | `continue` — byte-identical, nothing to do |
| 5 | hit, otherwise | `Register(...)` (same epoch/new base or newer epoch) and mark changed on success |
| 6 | `Register` error | `continue` — an ownership conflict from a foreign node must never abort the merge of the remaining entries |
| 7 | `changed` | `st.Ledger = ledger.Snapshot()`; return `true` |

Call sites:

- `OnNodeEvent` — under the reduction lock, before status reduction; on `true` the existing
  `saveStateLocked` persists it transactionally.
- `DeleteRun` — phase 3, immediately before `PlanCleanup`.

## 6. `RunActor.RegisterManagedBranch` replay table

| Existing ledger entry | Request | Result |
| --- | --- | --- |
| none | any valid | `Register` → `OK: true` |
| `existing.Epoch > req.Epoch` | replay of an older registration | `OK: true` (idempotent settle, no mutation) |
| identical `Epoch`, `BaseSHA`, `Kind`, `OwnerNode`/`NodeAddr` | byte-identical replay | `OK: true` (idempotent settle) |
| otherwise | conflicting | `Register` error → mapped `ErrorCode` (`BRANCH_OWNERSHIP_CONFLICT`, `STALE_EPOCH`, `PROTECTED_SOURCE_BRANCH`, `INVALID_BASE_SHA`, `CONFLICT`) |
