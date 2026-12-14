# Slice 206 Implementation Summary

## Scope Delivered

Implemented the first Stage 13 core milestone: a fully standalone `nib`
three-process checkpoint-failover and server-restart demonstration with zero
`sofa server`, zero Git, zero HCL, and zero LLM dependencies.

### Files Created / Updated

- `nib/examples/checkpoint_failover/executor.go` — `nib.demo.v1`
  pure-compute `BuiltinExecutor`: deterministic SHA-256 progress chain,
  payload validation, one durable two-phase checkpoint per step, verified
  resume from `CheckpointSeq > 0` (blob digest, total steps, completed range,
  progress digest), cooperative pause and context cancellation handling, and
  deterministic `ResultArtifact` output.
- `nib/examples/checkpoint_failover/cmd/client/main.go` — standalone Go client
  with `submit` (deterministic `model.TaskID`, `nib/client.SubmitTask`, JSON
  output, immediate exit) and `query` (terminal receipt check, presigned `GET`
  download plus size/SHA-256 verification, optional `AckTaskTerminal`,
  re-fetch confirming `Terminal.AckedAt`).
- `nib/examples/checkpoint_failover/failover_e2e_test.go` — six pure executor
  unit tests plus `TestThreeProcessCheckpointFailoverAndServerRestart`, which
  launches a real standalone Dapr `scheduler`, external `daprd` sidecars,
  `nib server`, and two separate `nib worker` OS processes (`worker-1`,
  `worker-2`) and asserts all nine blueprint steps.
- `nib/examples/checkpoint_failover/README.md` — topology, Dapr binary setup,
  one-command reproduction, nine-step script, manual client commands, and
  quality gate instructions.
- `cmd/nib/worker_cmd.go` — small `buildWorkerExecutors` helper registering
  `checkpointfailover.NewDemoExecutor()` under `nib.demo.v1` so `nib worker`
  truthfully advertises the executor through the real registry handshake.
- `tests/arch/testdata/nib_dependency_snapshot.json` — regenerated; only the
  two new `nib/examples/checkpoint_failover` packages were added, with zero
  `sofa/internal`, `golden`, `hcl`, `cty`, or Git dependencies.
- `specs/206-standalone-nib-three-process-checkpoint-failover-milestone/`
  (`spec.md`, `plan.md`, `tasks.md` with all tasks `[x]`, `summary.md`).

### Nine-Step E2E Behavior Verified

`TestThreeProcessCheckpointFailoverAndServerRestart` prints and asserts:

1. Client subprocess submits the task and exits in ~11 ms while the task is
   still queued/running.
2. `worker-1` acquires the lease (`Attempt=1`, status `RUNNING`, active slot 1;
   `worker-2` idle).
3. `worker-1` persists `CheckpointSeq=1`; the checkpoint blob is downloaded via
   presigned capability URL, SHA-256 verified, and decoded with
   `completed_steps=1`, `total_steps=6`, and the expected deterministic digest.
4. The external driver force-terminates the `worker-1` process (Unix `SIGKILL`,
   observed `signal: killed`).
5. `nib` detects `worker-1` as `DEAD`; `worker-2` takes over the same task with
   `Attempt=2` and a new `LeaseID` and `LeaseKey`.
6. `worker-2` resumes from checkpoint 1 with `resumed_from_checkpoint_seq=1`
   and `executed_steps_this_attempt=5` (zero recomputation of step 1).
7. The task reaches `SUCCEEDED` with one adopted `TerminalReceipt`, matching
   `OutcomeDigest`, and one verified artifact reference from attempt 2.
8. Public worker projections and raw persisted actor state read through the
   server sidecar's authenticated `GetActorState` confirm: registry `Leases`
   empty, `PendingQueue` empty, `ClosedClaims` contains both attempt lease
   keys, all worker slots zero, `PendingQueueDepth=0`, task `PendingReleases`
   empty, and the task-owned terminal artifact pin held.
9. The `nib server` process and its server `daprd` are gracefully stopped and
   restarted against the same persistent state/blob directories. A new client
   process reads the terminal receipt, verifies the artifact content, sends
   `AckTaskTerminal`, observes `Terminal.AckedAt`, and raw task state confirms
   the artifact pin is cleared and registry leases/closed claims remain intact.

All started processes are terminated in `t.Cleanup`; on failure, the test logs
tails of every process log.

## Verification Evidence

- `go test ./nib/examples/checkpoint_failover/... -v -count=1` — PASS
  (`ok ... 78.920s`), all 6 unit tests plus
  `TestThreeProcessCheckpointFailoverAndServerRestart` (78.92s) with `STEP 1`
  through `STEP 9` logged; not skipped.
- `go run ./cmd/nibboundary ./nib/...` — PASS (exit 0; `[NIB001]`/`[NIB002]`).
- `go test ./tests/arch -count=1` — PASS (`ok ... 24.695s`).
- `golangci-lint run ./nib/examples/checkpoint_failover/... ./cmd/nib/...` —
  PASS (`0 issues`).
- `gopls check nib/examples/checkpoint_failover/executor.go
  nib/examples/checkpoint_failover/cmd/client/main.go
  nib/examples/checkpoint_failover/failover_e2e_test.go cmd/nib/worker_cmd.go`
  — PASS (exit 0, no diagnostics).
- `go run ./scripts/check-go-quality.go` — PASS (exit 0):
  - `gofmt` repository check: PASS;
  - `go vet ./...`: PASS;
  - `nibboundary ./nib/...`: PASS;
  - `golangci-lint` (root, codex plugin module, copilot plugin module):
    `0 issues` each, with `funlen <= 80`, `gocognit <= 30`, `errorlint`,
    `nilerr`, `noctx`, `bodyclose`, `durationcheck`, and `nolintlint` active;
  - `go test ./... -count=1 -p 1`: PASS, including
    `github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover` (79.507s)
    and `github.com/lonegunmanb/sofa/tests/arch` (25.134s).

No `//nolint` directives were added, no production test backdoors were
introduced, and no changes were made to scheduler algorithms, actor generated
code, TLA models, or `sofa/internal/**`.

## Notes

- Dapr binaries were resolved from `~/.dapr/bin` (Dapr v1.19.0) in this
  sandbox. The test also checks `NIB_DAPRD_BIN`/`NIB_SCHEDULER_BIN`,
  `release-dapr/<goos>_<goarch>/`, and `PATH`. When binaries are unavailable the
  E2E test skips with fetch instructions (`go run ./scripts/fetch-dapr-bins.go
  -out release-dapr -targets <os>/<arch>`) while pure unit tests still run;
  `SOFA_REQUIRE_DAPR_E2E=1` makes missing binaries fatal.
