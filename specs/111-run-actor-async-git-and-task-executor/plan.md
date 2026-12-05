# Implementation Plan: RunActor Async Git and Task Executor

**Spec**: `spec.md` | **Blueprint**: `docs/stage7/111-run-actor-async-git-and-task-executor.md`

## Constitution Check

| Principle | Gate | Status |
|-----------|------|--------|
| Spec-first | Spec/plan/tasks exist before code | ✅ |
| TDD (Red → Green → Refactor) | New tests written and observed failing first | ✅ |
| No golden re-implementation | No plan/variable/meta-argument logic touched; planning stays in `golden` | ✅ |
| Pure domain packages | New dispatcher only composes existing consumer-boundary interfaces (`GitAdapter`, `ConfigManager`, `WorkerActionDispatcher`, `ProcessLister`) | ✅ |
| Runtime safety invariants | Epoch + token fencing on every Git write-back; no plaintext credential persisted; no LLM prompt relied on | ✅ |
| Dual-mode compatibility | `TaskDispatcher == nil` keeps the legacy synchronous path byte-for-byte | ✅ |
| Scoped change | Only the 5 allowed production files + 2 new test files + `specs/111-*` | ✅ |

## Files Changed (exact)

| File | Change |
|------|--------|
| `internal/actor/run/task_dispatcher.go` | **new** — `GitOpKind`, `PendingGitOpRecord`, `TaskDispatcher`, `DefaultTaskDispatcher`, `RunCallbackInvoker`, `LocalRunCallbackInvoker`, shared out-of-lock executors |
| `internal/actor/run/types.go` | `RunOptions.TaskDispatcher`, `GitTaskResultReq/Resp`, `TrapPollResultReq/Resp`, `RunClientStub` callback bindings |
| `internal/actor/run/run_actor.go` | `nodeStateRecord.PendingGitOp`, `tryResolveBranchBaseSHALocked`, `prepareWorkerDispatchLocked (ready, err)`, async-safe `ensureBaseAnchorLocked`, merge anchor gate, serialized async initial ref, monotonic concurrent dispatch, wake tail, reset helpers, exported `OnGitTaskResult` |
| `internal/actor/run/after_chain.go` | mirror outside `a.mu` + `DefaultFastActorRPCTimeout`, dispatcher-based after-step dispatch, async tail |
| `internal/actor/run/after_chain_poll.go` | exported `OnTrapPollResult`, dispatcher-based poll dispatch, async wake |
| `internal/actor/run/task_dispatcher_test.go` | **new** — internal fencing/lock/lease tests |
| `internal/actor/run/task_dispatcher_async_test.go` | **new** — async git/merge/serialized/concurrency harness tests |

## Public Types and Signatures

```go
// task_dispatcher.go
type GitOpKind string
const (
    GitOpResolveRef        GitOpKind = "RESOLVE_REF"
    GitOpResolveInitialRef GitOpKind = "RESOLVE_INITIAL_REF"
    GitOpPublishAnchor     GitOpKind = "PUBLISH_ANCHOR"
)
const gitOpInFlightGrace = 35 * time.Second

type PendingGitOpRecord struct {
    Token          string    `json:"token"`
    NodeEpoch      uint64    `json:"node_epoch"`
    RepoURL        string    `json:"repo_url"`
    Ref            string    `json:"ref"`
    BaseSHA        string    `json:"base_sha,omitempty"`
    ExpectedOldSHA string    `json:"expected_old_sha,omitempty"`
    TokenRef       *string   `json:"token_ref,omitempty"`
    SSHKeyRef      *string   `json:"ssh_key_ref,omitempty"`
    StartedAt      time.Time `json:"started_at"`
}

type GitTaskRequest struct {
    RunID        string
    Namespace    string
    RunOverrides map[string]string
    NodeAddr     string
    Kind         GitOpKind
    Token        string
    RepoURL      string
    Ref          string
    BaseSHA      string
    ExpectedOldSHA string
    TokenRef     *string
    SSHKeyRef    *string
}

type AfterStepTaskRequest struct {
    RunID        string
    HostNodeAddr string
    Epoch        uint64
    StepIndex    int
    Req          daemon.ExecuteActionRequest
}

type TrapPollTaskRequest struct {
    RunID        string
    HostNodeAddr string
    Epoch        uint64
    StepIndex    int
    Token        time.Time
    Reason       string
    Req          daemon.PollTrapRequest
}

type TaskDispatcher interface {
    DispatchGitOp(ctx context.Context, req GitTaskRequest)
    DispatchAfterStep(ctx context.Context, req AfterStepTaskRequest)
    DispatchTrapPoll(ctx context.Context, req TrapPollTaskRequest)
}

type RunCallbackInvoker interface {
    InvokeOnGitTaskResult(ctx context.Context, runID string, req *GitTaskResultReq) (*GitTaskResultResp, error)
    InvokeOnAfterStepResult(ctx context.Context, runID string, req *AfterStepResultNotification) (*OnAfterStepResultResp, error)
    InvokeOnTrapPollResult(ctx context.Context, runID string, req *TrapPollResultReq) (*TrapPollResultResp, error)
}

func NewDefaultTaskDispatcher(TaskDispatcherOptions) *DefaultTaskDispatcher
func (d *DefaultTaskDispatcher) Wait() // test/graceful-drain join
type LocalRunCallbackInvoker struct{ Actor *RunActor }

// run_actor.go
func (a *RunActor) tryResolveBranchBaseSHALocked(ctx context.Context, st *persistedRunState,
    currentPlan *plan.Plan, parentPlans []*plan.Plan, repoURL, branch string,
    rec *nodeStateRecord, kind GitOpKind, res *reconcilePlanResult) (sha string, pending bool, err error)

func (a *RunActor) prepareWorkerDispatchLocked(/* unchanged params */) (ready bool, err error)

func (a *RunActor) OnGitTaskResult(ctx context.Context, req *GitTaskResultReq) (*GitTaskResultResp, error)

// after_chain_poll.go
func (a *RunActor) OnTrapPollResult(ctx context.Context, req *TrapPollResultReq) (*TrapPollResultResp, error)
```

## Async Data Flow

```
Reconcile (actor turn, a.mu held while planning)
  ├─ tryResolveBranchBaseSHALocked → local hit? return sha
  │     else TaskDispatcher != nil → rec.PendingGitOp = record(refs only)
  │                                   res.gitTasks += PUBLISH/RESOLVE request
  │     else → legacy inline GitAdapter.ResolveBranchSHA (unchanged)
  ├─ ensureBaseAnchorLocked → ledger.Register + PendingGitOp{PUBLISH_ANCHOR, TokenRef, SSHKeyRef}
  │                           (resolvePubAuth NEVER called)
  ├─ prepareWorkerDispatchLocked → ready=false while anchor unpublished
  ├─ merge 0-candidate → early return nil while !BaseAnchorPublished
  ├─ saveStateLocked (PendingGitOpRecord persisted, no plaintext)
a.mu released
  └─ TaskDispatcher.DispatchGitOp (goroutine)
        ├─ ConfigManager.ResolveForNode (plaintext only in dispatcher memory)
        ├─ GitAdapter.ResolveBranchSHA | anchorCapableGit.AnchorBranchAtCommit
        └─ RunCallbackInvoker.InvokeOnGitTaskResult
              └─ OnGitTaskResult: token+epoch fence → write result → save
                 → publishRunProjectionEvent → wakeReconcileAsync("git_task_done")
                     └─ next Reconcile dispatches the now-ready node
```

## Legacy vs Async Matrix

| Step | `TaskDispatcher == nil` (legacy) | `TaskDispatcher != nil` (async) |
|------|----------------------------------|---------------------------------|
| External base ref | inline `GitAdapter.ResolveBranchSHA` | `PendingGitOpRecord` + `GitOpResolveRef` task; node `PENDING` |
| Anchor credential | `resolvePubAuth` in the turn, plaintext in memory | `TokenRef`/`SSHKeyRef` only; decrypted in dispatcher |
| Anchor publication | `publishBaseAnchors` before dispatch (turn blocks) | `GitOpPublishAnchor` task; dispatch waits for `BaseAnchorPublished` |
| 0-candidate merge | SUCCEEDED in plan (anchor pushed before dispatch) | stays `PENDING` until `PUBLISH_ANCHOR` callback |
| serialized initial ref | inline resolve | `GitOpResolveInitialRef`; `DynamicExpanded=false` while pending |
| Node dispatch | sequential, `DefaultStepRPCTimeout`, abort batch on failure | `errgroup` limit 8, `DefaultFastActorRPCTimeout`, isolated errors |
| Write-back | unconditional status overwrite | epoch/status monotonic guard |
| Reconcile defer tail | `go a.Reconcile(...)` | `wakeReconcileAsync("reconcile_wake")` |
| After-step dispatch | `go a.dispatchAfterStep` | `TaskDispatcher.DispatchAfterStep` |
| Trap poll dispatch | `go a.dispatchTrapPoll` | `TaskDispatcher.DispatchTrapPoll` |
| `OnAfterStepResult` tail | inline `Reconcile` | projection publish + `wakeReconcileAsync("after_step")` |
| Mirror RPC | under `a.mu` (moved out in both modes) | outside `a.mu`, 5s timeout |

## Design Decisions

1. **PendingGitOpRecord per node, not a run-level queue.** The plan is per-node; a per-record lease
   keeps the token/epoch fence local and lets three reset helpers simply drop it.
2. **The token is the idempotency key.** A duplicate dispatch inside 35s reuses the token, so at
   least-once delivery cannot double-publish an anchor. A callback with an unknown token is stale.
3. **`ready=false` instead of a synthetic status.** Keeping `PENDING` means every existing
   dependency/slot accounting path treats the node as not-yet-started, so no slot leaks.
4. **`DefaultFastActorRPCTimeout` per dispatch goroutine, never a shared context.** A transient
   failure of one node is recorded on that node only; the errgroup func always returns nil.
5. **Anchor publication is still mandatory before dispatch in both modes.** Async only moves the
   push out of the turn; it never relaxes the ordering.
6. **`resolvePubAuth` stays in `ensureBaseAnchorLocked` for the legacy path only.** In async mode the
   record carries config keys and the dispatcher resolves them, which is what keeps the persisted
   JSON plaintext-free.
