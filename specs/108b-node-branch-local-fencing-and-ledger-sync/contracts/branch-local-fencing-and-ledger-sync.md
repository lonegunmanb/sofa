# Contract: branch local fencing and ledger sync (slice 108b)

## 1. NodeActor → RunActor branch registration envelope

Published through `relay.Publisher.PublishOutbox` (or flushed through `RunNotifier` in the legacy /
reminder path). The payload is the JSON encoding of `node.RegisterManagedBranchReq`.

| Envelope field | Value |
| --- | --- |
| `MessageID` | `BranchOutboxMessageID(req)` = `BRANCH\|<run_id>\|<node_addr>\|<epoch>\|<kind>\|<branch>` |
| `Boundary` | `protocol.BoundaryNodeToRun` |
| `SenderActorType` | `node.ActorType` |
| `SenderActorID` | the NodeActor id (`effectiveActorID()`, falling back to `EncodeNodeActorID(run_id, node_addr)`) |
| `TargetActorType` | `"RunActor"` |
| `TargetActorID` | `req.RunID` |
| `TargetMethod` | `"RegisterManagedBranch"` |
| `Payload` | `json.Marshal(RegisterManagedBranchReq)` |
| `CreatedAt` | actor clock (`a.clock()`) |

Head-of-line rule: while `PendingBranchRegs` is non-empty the publisher must emit
`PendingBranchRegs[0]`; `PendingEventAcks[0]` is emitted only when the branch queue is empty.

## 2. Request / response contract

`RegisterManagedBranchReq` (unchanged wire shape):

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `run_id` | string | yes | resolved from the node's persisted state |
| `node_addr` | string | yes | canonical node address; also the ledger `OwnerNode` |
| `epoch` | uint64 | yes | must equal the node's `CurrentEpoch` at registration time |
| `repo_url` | string | yes | trimmed |
| `branch` | string | yes | `git.NormalizeBranchName` applied |
| `base_sha` | string | yes | 40-char lowercase hex |
| `kind` | string | yes | `work_branch` \| `checkpoint_branch` |

`EpochFencedResp` (NodeActor local result): `{ ok: bool, current_epoch: uint64, error_code?: string,
error_message?: string }`.

## 3. Error codes (NodeActor, local)

| Code | Trigger | Precedence |
| --- | --- | --- |
| `STALE_EPOCH` | `req.epoch != state.CurrentEpoch`, or an older-epoch re-registration of an existing key | 1 |
| `PROTECTED_SOURCE_BRANCH` | the branch matches a `Dispatch.ProtectedSources` ref | 2 |
| `INVALID_BASE_SHA` | `base_sha` is not 40 lowercase hex | 2 |
| `BRANCH_OWNERSHIP_CONFLICT` | branch name differs from `git.WorkBranchName(run, node)` / `git.CheckpointBranchName(run, node, epoch)` | 3 |
| `INVALID_INPUT` | unsupported `kind`, empty repo URL, unnormalizable branch name | 4 |
| `CONFLICT` | same epoch, different `base_sha` for an already registered key | 5 |

The `PROTECTED_SOURCE_BRANCH` verdict is deliberately evaluated before `BRANCH_OWNERSHIP_CONFLICT`
(invariant I4): a protected source ref can never legitimately be a managed branch, and the safety
verdict must not depend on the ownership classifier.

## 4. Error codes (RunActor, ledger)

| Code | Trigger |
| --- | --- |
| `PROTECTED_SOURCE_BRANCH` | `git.ErrProtectedSourceBranch` from `Ledger.Register` |
| `BRANCH_OWNERSHIP_CONFLICT` | `git.ErrBranchOwnershipConflict` |
| `STALE_EPOCH` | stale-epoch ledger error |
| `INVALID_BASE_SHA` | `git.ErrInvalidBaseSHA` |
| `CONFLICT` | same-epoch different base SHA |
| `INVALID_INPUT` | nil request, restore failure |
| `NOT_FOUND` | run missing / deleted |

Idempotent replay (older epoch, or byte-identical `Epoch` + `BaseSHA` + `Kind` + owner) returns
`{ ok: true }` **without** mutating the ledger, so `RelayBus` can settle the outbox row.

## 5. `AckOutbox` settlement contract

Input `protocol.AckOutboxReq{ MessageID, Verdict }`, boundary `BoundaryNodeToRun`, state
`OutboxPendingAck`.

| Verdict directive | Effect |
| --- | --- |
| `ClearOutboxItem == false` | nothing cleared; `Empty` reflects **both** queues |
| `ClearOutboxItem == true` | remove the row whose `BranchOutboxMessageID`/`NodeOutboxMessageID` equals `MessageID` from `PendingBranchRegs` **or** `PendingEventAcks`; persist |
| both queues empty after clear | unregister `DefaultEventAckReminderName` (when `UnregisterTimer`) |
| a queue still non-empty | publish the next head immediately |

`ReminderCall(DefaultEventAckReminderName)` uses the same publisher: `publishPendingNodeEventsAsync`
when `relayPublisher != nil`, else `flushPendingNodeEventAcks` (which drains branch rows first, then
node events).

## 6. `DeleteRun` three-phase ordering

```
Phase 1 (a.mu held)
  load st; ensureArchiveLoaded
  reload st
  toPause    = nodes with Kind=="worker" && isNodeSlotActive(status)
  toSyncState= nodes with Kind=="worker" && !isNodeSlotActive(status) && CurrentEpoch > 0
  toCancel   = merge nodes with RepoURL/TargetBranch
  evaluatePreservesRecursive
  sources, preserves, sourceAuthByRepo, runID, ns, runOverrides, extractDir
  unlock            <-- no PlanCleanup here

Phase 2 (no lock)
  for canon in toPause:   PauseNode(mode="immediate", reason="delete_run")
                          collect resp.RegisteredBranches
  for canon in toSyncState, when NodeController != nil:
                          GetNodeState -> collect resp.RegisteredBranches
  for cm in toCancel:     MergeController.CancelByRun

Phase 3 (a.mu held)
  reload st
  changed = mergeBranchEntriesIntoLedgerLocked(&st, collected)
  if changed: saveStateLocked(st)
  ledger   = restoreLedger(st.Ledger)
  targets  = ledger.PlanCleanup(sources, preserves)
  unlock

Phase 4
  DeleteRemoteBranch for each target (unchanged auth resolution)
  blobs / config scope / operator index / reminders / extract dir / bundles / DELETED status
```

Invariant: no managed branch may be deleted without first folding every node-reported registration
into the ledger (`I6`).

## 7. Compatibility contract

| Mode | Behaviour |
| --- | --- |
| `relayPublisher != nil` | local fence, durable queue, `PublishOutbox`, ack-driven advance |
| `relayPublisher == nil && clientProvider != nil` | local fence, durable queue, `DefaultEventAckReminderName` → `flushPendingNodeEventAcks` |
| both nil (unit-test/local) | historical synchronous `RunNotifier.RegisterManagedBranch` path unchanged |

Node state written before this slice has `PendingBranchRegs == nil` and behaves as an empty queue.
