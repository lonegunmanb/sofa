# Research: 108b — local branch fencing and ledger sync

Investigated facts that drive the design. Every claim below was verified by reading the current
source, not assumed.

## R1 — `git.WorkBranchName` / `git.CheckpointBranchName` are deterministic memoized shapes

`internal/git/ledger.go`:

```go
func WorkBranchName(runID, canonicalNodeAddr string) string
func CheckpointBranchName(runID, canonicalNodeAddr string, epoch uint64) string // "sofa/ckpt/<run>/<node>/e<epoch>"
```

Both go through `sanitizeRefSegment` + `sanitizeNodeKey`, which **truncate** the node key to 64 chars
and append an 8-hex SHA-256 suffix derived from the *full* canonical address. Consequence: a
hand-built `"sofa/work/" + runID + "/" + nodeAddr` prefix comparison silently mismatches for long
node addresses (scheduler-qualified or `dynamic_worker` expanded addresses). Therefore
`validateLocalManagedBranch` MUST compare the candidate branch to the exact output of these two
functions and MUST NOT build prefixes itself.

## R2 — `git.NewLedger(...).Register` semantics

`Register(repoURL, branch, baseSHA, kind, ownerNode, epoch)` on a fresh ledger performs, in order:

1. non-empty repo URL, `NormalizeBranchName` (strips `refs/heads/`, rejects `HEAD`/`refs/tags/...`);
2. non-empty `ownerNode`;
3. `isValidBranchKind` → `work_branch | checkpoint_branch | merge_branch | base_branch`;
4. `IsValidCommitSHA` (40 lowercase hex) → `ErrInvalidBaseSHA`;
5. for every protected source (all kinds except `merge_branch`): `refMatches` on the normalized repo
   URL + canonicalized branch → `ErrProtectedSourceBranch`;
6. existing-entry checks (owner/kind mismatch → `ErrBranchOwnershipConflict`; base branch
   immutability; stale epoch; same-epoch different base SHA).

A *fresh* ledger therefore exercises steps 1–5 only, which is exactly the local fencing set: an
unreachable RunActor cannot weaken the protected-source or base-SHA guarantee.

## R3 — `restoreLedger` / `LedgerSnapshot`

`restoreLedger(snap git.LedgerSnapshot) (*git.Ledger, error)` → `git.NewLedger()` +
`l.Restore(snap)`; `Restore` rebuilds protected sources and every entry from the snapshot. Writing
back is always `st.Ledger = ledger.Snapshot()`. `Snapshot().ProtectedSources` are canonicalized, so
they are the correct value to hand to a node (they compare identically inside the node's own probe).

## R4 — `Ledger.Lookup` / `PlanCleanup`

- `Lookup(repoURL, branch) (BranchEntry, bool)` normalizes the repo URL and branch, so merge
  comparisons do not need pre-normalization.
- `PlanCleanup(sources []SourceRef, preserves []PreserveRef) []BranchTarget` returns every registered
  `work_branch` / `checkpoint_branch` / `base_branch` that is not a protected source and not
  preserved. **It can only see entries already in the ledger**, which is precisely why `DeleteRun`
  must merge node-collected entries *before* calling it.

## R5 — Existing Dapr turn-lock model

`NodeActor.registerManagedBranch` currently unlocks `a.mu` and then calls
`notifier.RegisterManagedBranch` (the last upward synchronous RPC). The actor turn is held for the
whole method regardless of `a.mu`, so a concurrent `RunActor.PauseNode → NodeActor.PauseNode`
produces a lock cycle that only the step timeout breaks. Slice 106 added `relay.Publisher` +
`relay.NewTurnLockedInvoker` and slice 108 added `PendingEventAcks` + `AckOutbox` +
`DefaultEventAckReminderName`; 108b reuses all of them instead of inventing a new transport.

## R6 — Existing test rigs (cannot be modified)

- `internal/actor/node/node_test.go` is `package node_test` and owns `testRig`, `memoryStateManager`,
  `fakeRunNotifier` (records `branches`/`events`), `recordingRelayPublisher`, `relayNodeInvoker`
  (routes `RunActor.OnNodeEvent` / `NodeActor.AckOutbox` / `TryDispatch` on `relay.InMemoryBus`),
  `waitBusIdle`, `outboxIDsOf`.
- `internal/actor/run/run_test.go` is `package run_test` and owns `runHarness`, `newRunHarness`,
  `fakeNodeController`, `fakeGitAdapter` (records `deletedBranches`), `buildAndStoreSofaPlan`,
  `h.completeNode`, `useDaprRelayMode`, `rebindGitAdapter`.

Decision: the new test files use the **same external test packages** (`node_test`, `run_test`) so the
rigs are reusable without touching existing files. Where a scenario needs a controller that reports
branches, the new file declares a thin wrapper type over `fakeNodeController` (embedding, not
modifying) and rebuilds the RunActor against the harness' state manager — the same technique
`useDaprRelayMode` already uses.

## R7 — `DeleteRun` current ordering is the dead zone

`DeleteRun` (pre-change) computed `cleanupTargets = ledger.PlanCleanup(...)` while still holding the
lock **before** pausing nodes and cancelling merges. Any branch registered on a node but not yet
delivered to the RunActor ledger was therefore invisible to cleanup → orphan remote branches.
Additionally `toPause` only covered `isNodeSlotActive` statuses, so a `FAILED`/`SUCCEEDED`-but-
unsynced worker's registrations could never be recovered via `PauseNode`.

## R8 — Decision: protected-source check order

Blueprint §3.2.1 lists ownership before protected-source. This is incompatible with the acceptance
scenario that registering branch `main` must yield `PROTECTED_SOURCE_BRANCH` (a source ref can never
match `sofa/work/...`). Resolution: the probe `Register` call is executed once, and a
protected-source / invalid-base-SHA verdict is returned before the ownership verdict; ownership
conflicts (the remaining probe error) are returned after. Both checks still run for every request,
so no guarantee is weakened — precedence simply follows invariant I4.
