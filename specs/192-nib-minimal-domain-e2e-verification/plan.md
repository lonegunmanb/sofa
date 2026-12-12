# Implementation Plan — Slice 192

## Approach

Build the example as a small, explicitly layered assembly package rather than a single test file:

| File | Responsibility |
| :--- | :--- |
| `block.go` | `brand.Config`, custom `research` golden block, HCL decode, `.miniplan` planner |
| `hooks.go` | `run.RunHooks` implementation (eval context, ready worker, empty `after` chain, outputs) |
| `gitadapter.go` | no-op `executor.GitAdapter` + anchor/promotion methods (no repository access) |
| `executor.go` | epoch-aware `executor.NodeExecutor`: ask-human, interjection + pause, checkpoint/artifact/succeed |
| `runtime.go` | in-process assembly: actor runtime, state managers, registry, slot/worker/dispatcher adapters, RunActor, NodeActors, WorkerDaemon, local host |
| `backend.go` | `server.Backend` adapter over the local actors |
| `e2e_test.go` | full REST-driven E2E plus the zero-`internal` import boundary assertion |

## Key Design Decisions

1. **No real Dapr process.** `miniStateManager` selects `daprhost.NewActorStateManager` when a
   daprhost-managed client exists and otherwise falls back to `actorrt.MemHarness`; the E2E passes
   `nil`, so it executes the identical `actor.StateManagerContext` contract with zero external
   processes. A distributed deployment only swaps the client, not the actor wiring.
2. **No real Git.** `RunActor` needs a non-empty repo URL and may exercise anchor/promotion methods.
   `stubGitAdapter` returns deterministic 40-hex values and accepts every anchor/promotion, so no
   repository, executable or network is involved. Checkpoints and artifacts live only in blobs.
3. **Dispatch is in-process but asynchronous.** `WorkerDispatcher.StartNode` invokes the daemon's
   `start_node` handler, which registers the attempt, launches a goroutine and returns immediately;
   that goroutine runs the same `NodeExecutor` the `WorkerDaemon` was constructed with and reports
   the outcome back through `NodeActor.ReportNodeOutcome`.
4. **Pause is pull-based.** `WorkerDispatcher.PauseNode` flips the attempt's `pauseRequested` atomic;
   the executor observes it through `ExecutionEnv.PauseRequested()` and returns `StatusPaused`.
5. **Human flow is REST-only.** The test never calls `SubmitDecision`/`EnqueueInterjection` directly;
   it uses the public `nib/server` routes, proving the shell is wired to the local actors.

## Epoch Timeline

1. Epoch 1: node returns `StatusWaitingHuman` with a valid `DecisionRequest`; run becomes
   `WAITING_HUMAN`.
2. Human answers the card through REST; `NodeActor` increments to epoch 2 and re-dispatches.
3. Epoch 2: the executor drains the REST board interjection, records it, then blocks on the
   cooperative pause signal. `POST /runs/{id}/pause {grace_seconds}` sets the flag; the node reports
   `StatusPaused`, and the run becomes `PAUSED`.
4. `POST /runs/{id}/resume` rewinds the node; `NodeActor.StartOrResume` increments to epoch 3.
5. Epoch 3: executor writes a pending checkpoint diary, publishes an artifact through
   `artifact.Service`, completes the checkpoint with an artifact snapshot blob and returns
   `StatusSucceeded` with a 40-hex commit token.
6. `RunActor` evaluates plan outputs and reaches `SUCCEEDED`.

## Verification

- `go test ./nib/examples/minimal_domain/... -v -count=1`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
- `go list -deps ./nib/examples/minimal_domain | grep sofa/internal` returns nothing.

## Risks & Mitigations

- **Actor lock re-entrancy:** dispatch and pause are always asynchronous; the executor calls only
  epoch-fenced control-plane methods from the worker goroutine.
- **Promotion calls:** the stub Git adapter implements `AnchorBranchAtCommit` and
  `BranchContainsSHA` so success never fails on a missing Git boundary.
- **Race between board message and pause:** the test waits for the attempt-2 started signal, posts
  the message, waits for the executor to drain it, then requests pause.
- **Deadlock on human answer:** decisions are answered through the REST handler, which routes to the
  correct node actor using run/node identifiers supplied by the test.

## File Impact

- New: `nib/examples/minimal_domain/*.go`
- New: `nib/README.md`
- New: `specs/192-nib-minimal-domain-e2e-verification/{spec,plan,tasks}.md`
- Modify: `AGENTS.md` (Stage 12 Sources of Truth entry)
- New: `/.sofa/artifacts/summary.md`
