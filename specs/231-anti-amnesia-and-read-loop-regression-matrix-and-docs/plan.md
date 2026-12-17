# Slice 231 — Implementation Plan

## Architecture / Approach

The regression matrix lives in one external test file (`package runner_test`) so it can only
exercise public `internal/worker/runner`, `nib/session`, `nib/harness/runtime`, and
`internal/legacy/worker/daemon` APIs. No production changes are planned; each scenario binds an
existing implementation layer:

| Scenario | Primary layers exercised |
| --- | --- |
| 1 Rotating read-only circuit breaker | `WorkerRunner` (host) + real temp Git + `GitWorkspaceProbe` + `nib/session` gates |
| 2 Post-commit stall / docs-only safety | `WorkerRunner` + real Git + `GitWorkspaceProbe` + `checkpoint_watchdog` |
| 3 Backdoor / probation / verifier refill | `GateController` + `CappedReadOnlyBucket` + real `GitWorkspaceProbe` |
| 4 Compaction race + modified-file invalidation | `GateController` + `ExecutionFactLedger` + real `GitWorkspaceProbe` |
| 5 80% handoff + 16 KiB diary + LiveSessionRegistry | `WorkerRunner` + `LiveSessionRegistry` + scripted session rotation |
| 6 20 MiB reasoning flood archive | `daemon.WorkerDaemon` + `runner.SofaNodeExecutor` + `WorkerRunner` + scripted session + `nodeLogPipeline` |
| 7 Empty worktree handoff + draining complete_work | `GateController` (or `RunWorkPhase`) + `WorkerRunner` |
| 8 Concurrent 4-tool advisory + stale generation | `GateController` with `SupportsPostToolContext=false` |
| 9 Subagent mixed usage | `GateController` + `ContextGovernor` |
| 10 BLIND 2-strike preemption | `GateController` + `RunWorkPhase` (blind deny preemption) |

## Test Harness Helpers (file-private to the new test file)

- `matrixGit` / `matrixRunGit` / `matrixInitRepo`: create and mutate a real temp Git repository
  (`os/exec` is allowed in test code, not `nib/session`).
- `matrixPrepareRepoAt` + `hostFakeGitAdapter`: materialize a real Git repo in the host workspace
  via `fakeGitAdapter.onPrepare` while commit SHA reporting stays deterministic.
- `matrixSession` / `matrixOpener`: scripted harness sessions that honor `onEvent`, invoke
  `cfg.PreToolUseHook` / `cfg.PostToolUseContextHook`, wait for controlled `Abort`, and record
  prompts/session IDs.
- `matrixNewHostRunner`: minimal host-mode `WorkerRunner` wiring (control plane, blob store,
  `hostSandboxes`, `hostHarnesses`, `mockSandboxEngine`, scripted launcher).
- `matrixRegistryStub` / `matrixPubSubStub` / `matrixNodeReporter` / `matrixServiceStub`:
  minimal `common.Service`, registry, PubSub, and node reporter stubs to drive
  `daemon.WorkerDaemon` + `SofaNodeExecutor` and read the archived JSONL.

## Files

- Create `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go`
- Modify `docs/hcl-contract.md`
- Modify `AGENTS.md`
- Create `specs/231-anti-amnesia-and-read-loop-regression-matrix-and-docs/{spec,plan,tasks,summary}.md`
- Create `/.sofa/artifacts/summary.md`

## Verification Strategy

1. Red: author the test file and helper scaffolding; run the new suite to confirm failures until
   all ten scenario assertions are satisfied.
2. Green: adjust test wiring (and, only if a genuine production defect is found, minimal
   production fixes within `funlen <= 80` / `gocognit <= 30`).
3. Refactor: extract helpers so every scenario test function stays `<= 65` lines and avoids
   duplicated setup.
4. Run:
   - `go run ./cmd/hookspurity ./nib/... ./internal/... ./cmd/... ./pkg/...`
   - `go run ./scripts/check-go-quality.go`
   - `go test ./nib/... ./internal/session/... ./internal/worker/... ./internal/legacy/worker/daemon/... -count=1`
   - the four plugin suites under `plugins/sofa-harness-{codex,copilot,claude,agy}`.

## Risks & Mitigations

- **Host workspace Git probing**: `fakeGitAdapter.PrepareWorkspace` only creates `.git`;
  materialize a real repository in `onPrepare` so `GitWorkspaceProbe` can run `git status`/`diff`.
  Keep `fakeGitAdapter` HEAD/commit responses aligned with checkpoint expectations.
- **Timing in handoff rotation**: `OnCheckpointPersisted` preempts after a short timer; scripted
  sessions must block on `Abort` and return a transient 499 `HarnessError` so `RetryExecutor`
  swallows the controlled preemption without model retries.
- **Log archive size**: 40,000 deltas are large but the `ReasoningLogGate` caps reasoning at 4 MiB;
  keep the scripted text small enough to stay fast while total raw bytes exceed 20 MiB.
- **Test line budget**: keep each scenario function `<= 65` lines by moving shared flows into
  helpers above the test functions.
