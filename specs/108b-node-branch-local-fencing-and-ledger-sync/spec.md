# Feature Specification: 108b — NodeActor local zero-RPC branch fencing + monotonic ledger sync + dead-zone-free DeleteRun

**Feature Branch**: `108b-node-branch-local-fencing-and-ledger-sync`
**Stage**: 7 (Track B — Control-Plane Actor Async Messaging & Lock-Free Reads)
**Status**: Implemented
**Blueprint**: `docs/stage7/108b-node-branch-local-fencing-and-ledger-sync.md` (verbatim authority)

## 1. Problem

`NodeActor.RegisterCheckpointBranch` / `RegisterWorkBranch` synchronously invoke
`RunActor.RegisterManagedBranch` over Dapr **inside the NodeActor turn**:

1. The Dapr actor turn is non-reentrant: the NodeActor holds its own turn lock while the RunActor
   holds its own. Any RunActor turn that synchronously pauses, resets, advances, or reads a
   NodeActor (`PauseNode`, `AdvanceForRework`, `GetNodeState`, `ResetForRerun`) *while* the node is
   registering a branch produces a two-actor deadlock that only the 30 s step timeout can break
   (P0-1). The failure mode is a stalled checkpoint push, i.e. a lost epoch.
2. Even without a deadlock, the node turn is blocked for the whole cross-actor round trip, so branch
   registration (which happens on **every** checkpoint push and before **every** work-branch push)
   sits on the critical path of the agent execution loop.

The Run-level `git.Ledger` must nevertheless stay the single authoritative ownership/cleanup ledger
(cross-epoch `checkpoint.Manager.Recover` `FinalSHA`, `sofa diverge` seed inheritance, no empty-epoch
pollution, no orphan branches on `DeleteRun`).

## 2. User / operator stories

- **S1 (Agent, zero-RPC)**: when an agent pushes `sofa/ckpt/<run>/<node>/e<epoch>`, the NodeActor
  validates the branch locally (epoch, exact ownership, protected source, base SHA) and returns in
  under 2 ms without a cross-actor call, then delivers the registration asynchronously through the
  108 outbox/relay.
- **S2 (Operator, no shared-ledger drift)**: every state event the NodeActor sends to the RunActor
  carries the node's full registered-branch snapshot, so the RunActor ledger converges monotonically
  without an extra RPC per branch, and a later event can never resurrect a superseded epoch.
- **S3 (Operator, no orphans)**: deleting a run collects unsynced branch registrations from every
  active and every finished-but-not-dispatched node *before* planning cleanup, so
  `DeleteRemoteBranch` sees every managed branch and no `sofa/ckpt/...` ref is orphaned.
- **S4 (Maintainer, no regression)**: the legacy synchronous `RunNotifier` path (Dapr client present
  but no relay publisher) and the pure in-process unit-test path behave exactly as before.

## 3. Acceptance scenarios

1. **Local fencing, no upward RPC.** With a relay publisher wired and
   `Dispatch.ProtectedSources = [{url: repo, branch: main}]`, a `RunNotifier` bomb that fails if
   invoked synchronously:
   - registering branch `main` returns `PROTECTED_SOURCE_BRANCH`;
   - registering another node's `sofa/work/<run>/<other>` returns `BRANCH_OWNERSHIP_CONFLICT`;
   - registering this node's own `sofa/work/<run>/<node>` and its `sofa/ckpt/<run>/<node>/e1`
     both return `OK: true` in < 5 ms, the notifier bomb never fires, both envelopes are published on
     the relay bus, the RunActor ledger contains both entries, and `PendingBranchRegs` is drained by
     the ack path.
2. **Monotonic merge across recovery.** A node registers `sofa/ckpt/<run>/<node>/e1` at `base_sha =
   shaBase`; the epoch is interrupted and recovery advances the node to `e2` where
   `checkpoint.Manager.Recover` registers `sofa/ckpt/<run>/<node>/e2` with `base_sha = shaCkpt1 !=
   shaBase`. Merging the snapshots produces **zero** conflicts in `st.Ledger`, and an epoch `e3`
   that never wrote a checkpoint never appears in the ledger.
3. **DeleteRun dead-zone free.** Node A is `RUNNING` with a locally registered `sofa/ckpt` branch
   whose relay delivery has not been delivered, node B is `FAILED` with the same condition. After
   `RunActor.DeleteRun`, both branches are passed to `GitAdapter.DeleteRemoteBranch` together with
   the other managed branches — zero orphans.

## 4. Invariants

- **I1**: `RunActor.st.Ledger` remains the only authoritative ledger. NodeActor never becomes a
  second source of truth: its local registration state is a *pending delivery cache* that is always
  folded into the RunActor ledger.
- **I2**: No `NodeActor` turn ever makes a synchronous cross-actor RPC to `RunActor` for branch
  registration when an async transport (`relayPublisher` or `clientProvider`) is available.
- **I3**: Branch ownership is validated against `git.WorkBranchName` / `git.CheckpointBranchName`
  output — never hand-built prefixes (long node keys are truncated + hashed).
- **I4**: Protected source branches are rejected **locally and first**; the safety check must not
  depend on the RunActor being reachable.
- **I5**: Ledger merges are monotonic: a lower epoch, or the identical `(epoch, base_sha)`, never
  overwrites a newer entry.
- **I6**: `DeleteRun` collects branch snapshots from `PauseNode` for active workers and from
  `GetNodeState` for finished-but-unsynced workers *before* `PlanCleanup`.
- **I7**: The legacy synchronous notifier path is byte-for-byte preserved when
  `relayPublisher == nil && clientProvider == nil`.

## 5. Out of scope

- `internal/actor/registry/` (slice 109), `MergeActor`, Git adapters, worker/daemon paths.
- Replacing `PendingEventAcks` semantics; branch registrations are a *second* outbox queue in front
  of node events (head-of-line priority), not a new transport.

## 6. Success criteria

- New tests in `internal/actor/node/branch_local_fence_test.go` and
  `internal/actor/run/branch_sync_test.go` pass.
- `gofmt -l .` prints nothing, `go vet ./...` is clean, `go test ./... -count=1` is green.
- No existing test file modified; no git commands executed.
