# Implementation Plan: 108b — NodeActor local zero-RPC branch fencing + monotonic ledger sync + dead-zone-free DeleteRun

## 1. Technical context

- **Language / runtime**: Go 1.24 (module `github.com/lonegunmanb/sofa`), Dapr actor runtime,
  `hashicorp/go-plugin` harness boundary (untouched).
- **Touched packages**: `internal/actor/node` (types + actor), `internal/actor/run` (run actor).
- **Reference-only**: `internal/git` (`Ledger`, `WorkBranchName`, `CheckpointBranchName`),
  `internal/protocol` (`OutboxEnvelope`, `BoundaryNodeToRun`, `LookupOutboxTransition`,
  `AckOutboxReq/Resp`), `internal/actor/relay` (`Publisher`, `InMemoryBus`,
  `NewTurnLockedInvoker`).
- **Transport model**: Dapr actor turns are non-reentrant. Unlocking `a.mu` does not release the
  turn, therefore any synchronous upward call to `RunActor` is a deadlock/blocking risk. Async
  delivery is the only correct shape.
- **Testing**: Tier 1 only in this slice (`go test`), no containers/network. The two new test files
  live in `package node_test` / `package run_test` so they can reuse the existing rigs (`testRig`,
  `relayNodeInvoker`, `newRunHarness`, `fakeNodeController`, `fakeGitAdapter`) which are themselves
  declared in `node_test` / `run_test`. This is a package-declaration choice only; all assertions go
  through exported actor APIs (`PauseNode`, `GetState`, `OnNodeEvent`, `GetRunState`, `DeleteRun`).

## 2. Design summary

### 2.1 NodeActor (local fencing + durable branch outbox)

| Concern | Design |
| --- | --- |
| Local validation | `validateLocalManagedBranch` runs epoch → protected-source/base-SHA probe → exact ownership (`git.WorkBranchName`/`git.CheckpointBranchName`) → ledger probe. Protected-source rejection is evaluated **before** the ownership classification so a source branch is always reported as `PROTECTED_SOURCE_BRANCH` (invariant I4), never masked as an ownership conflict. |
| Durable queue | `persistedNodeState.PendingBranchRegs []RegisterManagedBranchReq`, FIFO, deduped by `BranchOutboxMessageID`. Deep-cloned via `slices.Clone`. |
| Snapshot piggyback | `collectRegisteredBranchesLocked` projects both registered maps into a `(RepoURL, Branch, Epoch)`-sorted `[]git.BranchEntry`, stamped on every `NodeEventNotification` (inside `upsertPendingEventAck`, so no construction site can miss it) plus `PauseNodeResp` / `GetNodeStateResp`. |
| Head-of-line | The unified publisher prefers `PendingBranchRegs[0]` (branch registration must reach the RunActor *before* the node event that references it), otherwise `PendingEventAcks[0]`. |
| Settlement | `AckOutbox` clears the matching `MessageID` from **either** queue per `LookupOutboxTransition`, retires the reminder only when both queues are empty, else publishes the next head. |

### 2.2 RunActor (authoritative ledger)

| Concern | Design |
| --- | --- |
| Protected sources on dispatch | `prepareWorkerDispatchLocked` restores `st.Ledger` and clones `ProtectedSources` into `node.StartOrResumeReq`, which `mergeDispatchSpec` persists into `DispatchSpec`. |
| Monotonic merge | `mergeBranchEntriesIntoLedgerLocked` restores the ledger, skips entries that are older or byte-identical, registers the rest, and re-snapshots only when something changed. |
| Event piggyback | `OnNodeEvent` merges `notice.RegisteredBranches` under the reduction lock before status reduction and persists transactionally when changed. |
| Replay idempotency | `RegisterManagedBranch` returns `OK: true` for a strictly older or byte-identical replay so `RelayBus` can settle the outbox row. |
| DeleteRun | Three phases: snapshot under lock → pause/collect unlocked → re-lock, merge, persist, *then* `PlanCleanup` and delete remote branches. |

### 2.3 Dual-mode switch matrix

| `relayPublisher` | `clientProvider` | `asyncBranchOutbox()` | Registration path | Delivery |
| --- | --- | --- | --- | --- |
| set | any | true | local fence + `PendingBranchRegs` + `OK` in-turn | `PublishOutbox` (`BranchOutboxMessageID`), ack-driven `AckOutbox` |
| nil | set | true | local fence + `PendingBranchRegs` + `OK` in-turn | `DefaultEventAckReminderName` → `flushPendingNodeEventAcks` |
| nil | nil | false | historical synchronous `notifier.RegisterManagedBranch` (unchanged) | inline in `deliverPendingNodeEvents` → `flushPendingNodeEventAcks` |

`ReminderCall(DefaultEventAckReminderName)` always routes through the same unified publisher
(`publishPendingNodeEventsAsync` when a relay publisher exists, otherwise
`flushPendingNodeEventAcks`), so a stranded branch row is retried exactly like a node event.

## 3. Constitution Check

| Principle | Statement (abridged) | Verdict | Evidence |
| --- | --- | --- | --- |
| I — Spec-Driven Development | No production code without a spec/plan/tasks pair | **PASS** | `specs/108b-.../{spec,plan,research,data-model,contracts,quickstart,tasks}.md` authored before edits |
| II — Anti-Monolith & Slice Discipline | Single purpose, independently testable slice | **PASS** | Exactly one concern: remove the last upward branch-registration RPC; 3 new tests, 5 files |
| III — Pure Core / Adapter Boundaries | Domain packages free of transport coupling | **PASS** | No new transport in `internal/git`; NodeActor only appends to its existing outbox and calls the existing `relay.Publisher`/`RunNotifier` interfaces |
| IV — Runtime Safety Invariants | Permissions/gates never delegated to prompts; ownership before mutation | **PASS** | Protected-source and ownership checks are enforced in-process before any local mutation or publish (`validateLocalManagedBranch`); epoch fencing preserved |
| V — TDD (Red → Green → Refactor) | Failing tests precede implementation | **PASS** | RED evidence recorded in `tasks.md` §RED evidence for all three tests |
| VI — Gate Compliance | `gofmt`, `go vet`, full `go test`, no git commands | **PASS** | Gate outputs recorded in `tasks.md` §Verification gates |

No complexity exceptions: `Complexity Tracking` section intentionally omitted.

## 4. File change map

| File | Change |
| --- | --- |
| `internal/actor/node/types.go` | `ProtectedSources`, `RegisteredBranches` ×3, `PendingBranchRegs` + clone, `BranchOutboxMessageID` |
| `internal/actor/node/actor.go` | `asyncBranchOutbox`, `validateLocalManagedBranch`, `collectRegisteredBranchesLocked`, rewritten `registerManagedBranch`, unified head-of-line publisher/ack/reminder, snapshot stamping, `cloneDispatchSpec`/`mergeDispatchSpec` propagation |
| `internal/actor/run/run_actor.go` | `ProtectedSources` on dispatch, `mergeBranchEntriesIntoLedgerLocked`, `OnNodeEvent` merge, `RegisterManagedBranch` replay idempotency, 3-phase `DeleteRun` |
| `internal/actor/node/branch_local_fence_test.go` (new) | Scenario A |
| `internal/actor/run/branch_sync_test.go` (new) | Scenarios B and C |
