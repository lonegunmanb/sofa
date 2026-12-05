# Research: Async Git and Task Executor

## Findings from the existing code base

### 1. Where the actor actually blocks

- `RunActor.ensureBaseAnchorLocked` (run_actor.go) registers the `sofa/base/<run>/<node>` ref and then
  calls `resolvePubAuth()` → `resolveGitAuth` → `ConfigManager.ResolveForNode` (a Dapr actor RPC)
  while `a.mu` is held by the reconcile planning pass.
- `publishBaseAnchors` runs after the unlock but still inside the reconcile turn; each
  `AnchorBranchAtCommit` is a real `git push`.
- `resolveBranchBaseSHA` performs `GitAdapter.ResolveBranchSHA` inline during planning (step 3), and
  the serialized-worker coordinator calls it inside the locked planning pass.
- Node dispatches iterate sequentially and `break` on the first failed node; the status write-back
  unconditionally assigns `rec.Status = resp.Status`.
- `OnAfterStepResult` calls `mirrorAfterSteps` in both the failure and success branches while
  `a.mu` is held.

### 2. What async infrastructure already exists (slice 110)

- `RunActor.isAsyncMode()` = `RelayPublisher != nil || ClientProvider != nil`.
- `wakeReconcileAsync(ctx, reason)` publishes `protocol.WakeEnvelope{TargetMethod:"Reconcile"}`
  through the relay, falling back to `ReminderScheduler.EnsureReconcileReminder`.
- `publishRunProjectionEvent` is explicitly documented as "never call while `a.mu` is held".
- `Reconcile` has a `reconciling` guard plus `reconcileWake` replay flag.
- `protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)` (5s) gives a context that
  ignores parent cancellation, which is required for intra-turn fan-out.

### 3. Decisions taken after inspection

| Question | Decision | Evidence |
|----------|----------|----------|
| Reuse `relay.NewTurnLockedInvoker`? | No. The callback must re-enter the RunActor turn through `OnGitTaskResult`, and the invoker's end-of-turn semantics belong to the relay outbox, not the actor. | `internal/actor/relay` API |
| Where to store the pending Git op? | `nodeStateRecord.PendingGitOp` (persisted). The record is per node because every Git op in scope resolves a node's own baseline/anchor. | `nodeStateRecord` is already the unit of epoch fencing |
| How to keep the credential out of state? | Persist `TokenRef`/`SSHKeyRef` (config key names) only; `DefaultTaskDispatcher` calls `ConfigManager.ResolveForNode` with `RunID/Namespace/RunOverrides`. | `sourceRecord` already stores only refs |
| How to express "waiting"? | `prepareWorkerDispatchLocked` returns `(ready bool, err error)`; the caller keeps `PENDING` and skips slot accounting. | Existing status machine has no WAITING_GIT state and adding one would ripple through `node`/`server` (out of scope) |
| How to avoid duplicate dispatches? | 35s `gitOpInFlightGrace` keyed by node + kind + ref. | Reconcile can re-run before the callback lands |
| How to detect a stale callback? | `(NodeAddr, Kind, Token, NodeEpoch)` fence; `IgnoredStale=true`. | Same fencing style as `trapPollReplyMatches` |
| Merge 0-candidate gating | `if a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished { return nil }` before the SUCCEEDED branch. | The anchor is queued by `ensureBaseAnchorLocked` a few lines above |
| After-step mirror | Snapshot → save under lock → unlock → mirror with 5s ctx. | `mirrorAfterSteps` only reads `rec`/`st.RunID` |
| Concurrent dispatch error handling | errgroup func always returns nil and records per-index outcome; batch never cancels. | `errgroup.WithContext` would cancel siblings |
| Monotonic write-back | `resp.Epoch > rec.CurrentEpoch` wins; at equal epoch only `PENDING`/`QUEUED_SLOT` accept a status. | Prevents regression seen in the fast-completion race |
| Trap poll result path | Reconstruct `trapPollAction` from the exported request + decoded response so `trapPollReplyMatches` keeps every existing fence. | `applyTrapPollReply` only needs hostCanon/stepIndex/epoch/token/req |

### 4. Alternatives rejected

- **A run-level Git queue**: would need its own token/epoch fences and could not be cleared by the
  three per-node reset helpers.
- **A new `WAITING_GIT` node status**: touches `internal/actor/node` and the dashboard status set,
  both outside this slice's hard boundary.
- **Optimistic dispatch with a later anchor check**: would let a worker clone an unpublished ref,
  violating the anti-GC invariant this anchor exists for.
- **`errgroup.WithContext`**: a single transient failure would cancel the whole batch, which is
  exactly the P1-3 bug.

### 5. Test infrastructure constraints

The established harness (`run_test.go`, `package run_test`) owns rich fakes
(`fakeNodeController`, `fakeGitAdapter` with `anchorHold`, `fakeConfigManager`,
`memoryStateManager`) but is an external package, so an internal (`package run`) test cannot reuse
it. Conversely `sync.Mutex.TryLock` is only visible inside `package run`. The slice therefore ships
two new test files:

- `task_dispatcher_test.go` (`package run`): lock-release assertion, token/epoch fencing, lease
  reuse, reset-helper clearing, dispatcher credential resolution.
- `task_dispatcher_async_test.go` (`package run_test`): the four harness-driven async end-to-end
  scenarios.
