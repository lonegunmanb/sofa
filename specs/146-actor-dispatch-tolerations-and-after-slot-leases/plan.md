# Implementation Plan: Slice 146 — Dispatch Tolerations and `after` Slot Leases

Blueprint: `docs/stage9/146-actor-dispatch-tolerations-and-after-slot-leases.md`
Spec: `spec.md`

## 1. Architecture

```
internal/actor/node/actor.go            ClaimSlotReq gains Tolerations + TaskKind "worker"
internal/actor/merge/types.go           CandidateTicket/EnqueueCandidateReq gain Tolerations
internal/actor/gen/merge/*              ticket build/clone/domain clone + effects ClaimSlotReq
internal/actor/run/run_actor.go         Options.SlotManager, merge enqueue tolerations,
                                        tolerations_expr gate, diverge override, lease sweeps
internal/actor/run/after_chain.go       after-step tolerations, QUEUED_SLOT park/retry, lease ledger
internal/actor/run/after_chain_poll.go  trap poll tolerations
internal/actor/run/task_dispatcher.go   SlotManager wiring, claim/release for action + trap poll
internal/actor/run/types.go             AfterSlotManager, notification and record fields
internal/cli/server_cmd.go              production wiring of the Dapr slot manager
```

### 1.1 Lease ownership

| Path | Lease key | `TaskKind` | `NoQueue` | Released by |
| --- | --- | --- | --- | --- |
| worker | node-owned (registry) | `worker` | false | `NodeActor` |
| merge | ticket-owned (registry) | `merge` | false | `gen/merge` |
| `after` action | `after-action/<run>/<host>/e<epoch>/s<step>` | `action` | false | `defer` after `ExecuteAction` |
| trap poll | `after-trap/<run>/<host>/e<epoch>/s<step>/t<nano>` | `trap_poll` | true | `defer` after `PollTrap` |

### 1.2 The after-step lease ledger

`persistedRunState.AfterSlotLeases` records **only refused** claims. A granted lease lives no longer
than the call that holds it (`defer ReleaseSlot`), so it never needs durable bookkeeping.

- A `SlotQueued` notice parks the step and appends its key to the ledger (deduplicated).
- Settling a step untracks the key and clears `step.SlotLeaseKey`.
- `reconcileAfterSlotLeasesLocked` keeps a key only while its step is still `QUEUED_SLOT` **and**
  the run is `RUNNING`; everything else is released and dropped from the ledger.
- It runs from two places because a paused/terminal pass never plans:
  - `releaseStaleAfterSlotLeases` at the very top of `Reconcile` (before the paused/terminal early
    return);
  - `reconcileAfterSlotLeasesLocked` right after `planAfterStepDispatchesLocked` in a normal pass.

That single sweep is what covers `PauseRun(immediate)`, `DeleteRun`, `RerunNode` and rework resets
(which nil out `rec.AfterSteps`) without touching any of those call sites.

### 1.3 `QUEUED_SLOT` anti-spin

`OnAfterStepResult`'s `SlotQueued` branch:

1. sets `Status = QUEUED_SLOT`, clears `DispatchInFlight`/`DispatchStartedAt`;
2. sets `NextSlotRetryAt = now + clampAfterSlotRetry(RetryAfter)` (clamped by
   `registry.DefaultClaimRetryInterval`);
3. tracks the lease key, persists, mirrors the host after steps, publishes the run projection, and
   publishes the node state transition **only** on the transition into `QUEUED_SLOT`;
4. returns without `wakeReconcileAsync` and without re-entering `Reconcile`.

`planAfterStepsForHostLocked` handles `node.StatusQueuedSlot` by requiring
`!afterDispatchStillInFlight(step, now)` (with a 30-minute `DispatchStartedAt` self-heal) **and**
`!now.Before(step.NextSlotRetryAt)`, then re-dispatches with `retry = true` so the status is not
flipped back to `RUNNING`.

`dispatchAfterStep` accepts both `RUNNING` and `QUEUED_SLOT`, otherwise a retry dispatch is silently
dropped.

### 1.4 Three-state sandbox demand (`claimAfterTaskSlot`)

| `Sandbox.Runtime` | `RequireHostSandbox` | `RequiredArch` | Resources |
| --- | --- | --- | --- |
| `""` (`git_push`/`github_pr`, synthetic steps) | false | `""` | scheduler floor |
| `host` | true | `""` | `SchedulerDemandFor` |
| container | false | `""` (`action`/`trap` have no `required_arch`) | `SchedulerDemandFor` |

### 1.5 Fallback safety

`RunActorOptions.SlotManager` and `TaskDispatcherOptions.SlotManager` are optional. `nil` keeps the
legacy `ProcessLister.ListProcesses` + `corespec.ToleratesAll` selection, so every pre-existing
`RunActor` test compiles and passes unchanged. `NewRunActor` falls back to a Dapr-backed
`daprAfterSlotManager` exactly like the other controller defaults.

### 1.6 Blueprint conflict resolution

§1 of the blueprint lists `internal/cli/*` among the forbidden paths while §2 explicitly lists
`internal/cli/server_cmd.go` as a modified file. §2 wins: without the wiring, production
`RunActor`/`TaskDispatcher` would run with `SlotManager == nil` and the whole slice would be dead
code in production. No other CLI behaviour was touched (one field on an existing composite
literal).

## 2. Files

| Op | Path |
| --- | --- |
| M | `internal/actor/node/actor.go` (`ClaimSlotReq` tolerations/`TaskKind`, `isZeroWorkerConfig`) |
| A | `internal/actor/node/tolerations_test.go` |
| M | `internal/actor/merge/types.go` |
| M | `internal/actor/gen/merge/actor.go`, `effects.go`, `domain/state.go` |
| A | `internal/actor/gen/merge/tolerations_test.go` |
| M | `internal/actor/run/types.go`, `run_actor.go`, `after_chain.go`, `after_chain_poll.go`, `task_dispatcher.go` |
| A | `internal/actor/run/after_slot_manager.go` |
| A | `internal/actor/run/after_taints_test.go`, `internal/actor/run/merge_tolerations_test.go` |
| M | `internal/actor/run/run_test.go`, `run_actor_test.go` (harness `tune` hooks + `slotMgr`) |
| M | `internal/cli/server_cmd.go` |

## 3. Verification

```bash
gofmt -s -w internal/actor/node internal/actor/merge internal/actor/run internal/actor/gen/merge internal/cli
go vet ./...
go test ./... -count=1
go run ./scripts/check-go-quality.go
```