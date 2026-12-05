# Quickstart: 111-run-actor-async-git-and-task-executor

## What this slice changes

`RunActor` no longer performs four slow external effects inside the actor turn lock when a
`TaskDispatcher` is configured:

| Effect | Legacy (no dispatcher) | Async (`TaskDispatcher != nil`) |
|---|---|---|
| Remote branch/base SHA resolution | `resolveBranchBaseSHA` inline | `GitOpResolveRef` / `GitOpResolveInitialRef` dispatch, node stays `PENDING` |
| `sofa/base` anti-GC anchor push | `publishBaseAnchors` inline | `GitOpPublishAnchor` dispatch, `BaseAnchorPublished` latched by callback |
| `after` step `action` execution | inline `executeAction` | `DispatchAfterStep`, callback persists + wakes |
| polling `trap` attempt | inline `PollTrap` | `DispatchTrapPoll`, callback persists + wakes |
| `mirrorAfterSteps` (`RecordAfterSteps`) | inline **under `a.mu`** | **always outside `a.mu`** in both modes |

Everything is gated on `a.opts.TaskDispatcher != nil`; with a nil dispatcher the synchronous
behaviour is byte-for-byte the pre-slice behaviour, which is why the pre-existing `internal/actor/run`
suite stays green without edits.

## Wire it up (test or embedding code)

```go
invoker := &run.LocalRunCallbackInvoker{}
disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
    GitAdapter:       gitAdapter,       // internal/git
    ConfigManager:    configActorClient, // decrypts credentials out-of-band
    ActionDispatcher: actionDispatcher, // worker after-step / trap-poll RPCs
    ProcessLister:    processLister,
    Callbacks:        invoker,
    Clock:            time.Now,
})
actor := run.NewRunActor(run.RunOptions{ /* existing options */ TaskDispatcher: disp })
invoker.Actor = actor
defer disp.Wait() // join in-flight work on shutdown
```

`NewDefaultTaskDispatcher` is intentionally unused by production wiring in this slice: the
`internal/server` wiring is out of scope, so the constructor is exercised by the tests only.

## Verification (executed, in this order)

```console
$ gofmt -l .
(no output)

$ go vet ./...
(no output, exit 0)

$ go test ./internal/actor/run/ -count=1
ok      github.com/lonegunmanb/sofa/internal/actor/run   5.316s

$ go test ./... -count=1
(all packages PASS, no FAIL lines)
```

## Focused runs

```console
$ go test ./internal/actor/run/ -count=1 -run 'TestDefaultTaskDispatcher_|TestRunActor_GitTaskResult|TestRunActor_ResetHelpersClearPendingGitOp|TestRunActor_PendingGitOpLeaseIsReusedWithinGrace|TestRunActor_OnAfterStepResultUnlocksBeforeMirroringToNodeActor|TestRunActor_OnTrapPollResultTransportFailureClearsInFlight'
$ go test ./internal/actor/run/ -count=1 -run 'TestRunActor_(AsyncPendingGitOp|ZeroCandidateMergeWaitsForAsyncAnchor|SerializedWorkerResolvesInitialBaseSHAAsync|ConcurrentDispatches|AsyncTrapPollPersistsReplyAndWakes|AsyncTrapAnswerPersistsFallbackAdvancing)'
```

## RED evidence

See the mutation table in `tasks.md`. Reverting any of the four guards (mirror under lock,
stale-token fence, monotonic write-back, 0-candidate anchor gate) makes exactly the intended test
fail, and restoring it makes the suite green again.

## Gotchas discovered while implementing

- Anchor branches are sanitized (`sofa/base/<run>/worker_slow_<hash>`), so fixtures must match the
  sanitized node key, not the dotted canonical address.
- A `worker`/`dynamic_worker`/`merge` plan needs a `sandbox` block (plus `harness`) or planning fails
  before any run state exists.
- `dynamic_expanded:false` is dropped by `omitempty`; assert `NotEqual(true, …)` instead of
  `Equal(false, …)`.
- `OnTrapPollResult` returns `Accepted: true` even when the reply is fenced out; assert on persisted
  step state, not on `Accepted`. The daemon-side fence requires the dispatcher to stamp the selected
  worker `ProcessID` on the request, which `DefaultTaskDispatcher` does.
