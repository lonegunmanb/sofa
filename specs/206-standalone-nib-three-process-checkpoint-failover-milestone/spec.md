# Feature Specification: Slice 206 — Standalone `nib` Three-Process Checkpoint Failover Milestone

## Summary

Deliver the first Stage 13 core milestone: a completely standalone `nib`
work-plane demonstration with zero `sofa server`, zero Git, zero HCL, and zero
LLM dependencies. An independent Go example client submits a pure-compute task
and exits immediately. A real three-process topology (`nib server` plus two
separate `nib worker` processes) executes the task with durable two-phase
checkpoints, survives a real `SIGKILL` of `worker-1`, resumes without
recomputing completed steps on `worker-2`, releases every lease/claim/pending
release, and preserves the terminal receipt and artifact across a real
`nib server` process restart.

## User Stories

### US1 — Pure-compute checkpointed executor (`nib.demo.v1`)

As a `nib` operator, I can register the example `BuiltinExecutor` under
`nib.demo.v1` and have it advance a deterministic computation in steps, saving
one durable checkpoint per completed step and resuming exactly from the last
accepted checkpoint after failover.

**Acceptance criteria**:
- The executor accepts a JSON payload with `total_steps > 0` and
  `step_delay_ms >= 0` and rejects invalid payloads.
- Each completed step produces a deterministic progress digest and saves a
  checkpoint blob containing `completed_steps`, `total_steps`, and
  `progress_digest`.
- When `CheckpointSeq > 0`, the executor loads and verifies the blob at
  `CheckpointBlobKey` against `CheckpointDigest`, validates the checkpoint's
  `total_steps` and deterministic progress digest, and continues from
  `completed_steps + 1` without recomputing completed steps.
- When every step is already checkpointed, the executor emits the result with
  `executed_steps_this_attempt == 0` and without sleeping.
- The final artifact is a deterministic JSON document containing `task_id`,
  `generation`, `attempt`, `total_steps`, `completed_steps`,
  `progress_digest`, `resumed_from_checkpoint_seq`, and
  `executed_steps_this_attempt`, written to the worker's artifact store and
  referenced by the terminal outcome.
- Cooperative pause interrupts the step delay and returns a non-terminal
  outcome without error; context cancellation returns the context error.

### US2 — Independent example client

As a caller, I can run a standalone Go example client to submit a `nib.demo.v1`
task and exit immediately, then rerun it later to fetch the terminal receipt,
verify every artifact through `nib/client` presigned capability URLs, and send
`AckTaskTerminal`.

**Acceptance criteria**:
- `client submit` builds a deterministic `TaskSpec` using `model.TaskID`,
  calls `nib/client.SubmitTask`, prints JSON with `task_id`, `generation`,
  `status`, and `accepted`, and exits immediately after the response.
- `client query` requires a terminal receipt, reads the task through
  `nib/client`, presigns each terminal artifact with `GET` and the expected
  digest, downloads and verifies size plus SHA-256, and includes verified
  artifact metadata and JSON content in its output.
- `client query -ack` sends `nib/client.AckTaskTerminal`, re-fetches the task,
  and confirms `Terminal.AckedAt` is populated.
- The client imports only standard library and `nib/**` packages; it never
  imports `sofa/internal/**`, `golden`, `hcl/v2`, or `go-cty`.

### US3 — Real three-process nine-step failover acceptance test

As a Stage 13 gatekeeper, I can run one automated test that launches a real
`nib server`, `worker-1`, and `worker-2` as separate OS processes backed by a
standalone Dapr scheduler, persistent SQLite state, shared SQLite name
resolution, and a shared local blob directory, then verifies all nine hard
steps:

1. The independent client process submits the task and exits immediately.
2. `worker-1` acquires the lease and executes `Attempt = 1`.
3. `worker-1` persists `CheckpointSeq = 1`, and the checkpoint blob is durable
   and verifiable.
4. The external driver sends a real `SIGKILL` to the `worker-1` OS process.
5. `nib` detects `worker-1` dead and `worker-2` automatically takes over the
   same task with `Attempt = 2` and a new `LeaseID`.
6. `worker-2` resumes from the persisted checkpoint without recomputing step 1:
   the artifact records `resumed_from_checkpoint_seq == 1` and
   `executed_steps_this_attempt == total_steps - 1`.
7. The task reaches `SUCCEEDED` with exactly one adopted `TerminalReceipt`
   whose digest and artifact reference are deterministic and complete.
8. The cluster registry shows all leases, queued claims, active slots, and
   device usage at zero; `ClosedClaims` contains both attempt lease keys; task
   `PendingReleases` is empty.
9. The `nib server` process (and its external `daprd`) is stopped and restarted
   against the same persistent state and artifact directories. A newly launched
   client process reads the full terminal receipt and artifact, verifies the
   artifact digest, sends `AckTaskTerminal`, and observes `Terminal.AckedAt`
   plus a cleared artifact pin.

**Acceptance criteria**:
- All three `nib` participants run as separate real OS processes; no
  single-process in-memory simulation is used for failover or server restart.
- The test prints `STEP 1` through `STEP 9` and asserts each step.
- Step 8 inspects both public projections (`/api/v1/workers`,
  `PendingQueueDepth`) and raw persisted actor domain state via the server
  sidecar `GetActorState` API for `ClosedClaims`, `Leases`, `PendingQueue`, and
  `PendingReleases`.
- Step 9 verifies persistence after a real `nib server` process restart.
- The test exits cleanly and terminates every process it starts.

### US4 — Minimal production wiring and documentation

As an operator following the milestone, `nib worker` can serve `nib.demo.v1`
out of the box, and the example directory documents how to fetch Dapr binaries,
run the automated acceptance test, and invoke the example client manually.

**Acceptance criteria**:
- `cmd/nib/worker_cmd.go` registers `checkpointfailover.DemoExecutorName` with
  a real `checkpointfailover.NewDemoExecutor()` instance; no fabricated
  executor names are advertised.
- `nib/examples/checkpoint_failover/README.md` documents topology, Dapr binary
  setup, one-command E2E execution, the nine-step script, manual client
  commands, and the quality gates.
- `tests/arch/testdata/nib_dependency_snapshot.json` is updated for the new
  `nib/examples/checkpoint_failover` packages.

## Non-Goals

- No `sofa server` startup, Git repository operations, HCL/DAG decoding, or
  LLM/model calls.
- No changes to scheduler algorithms, actor generated code, TLA models, or
  `sofa/internal/**`.
- No `ProcessExecutor`, UDS model proxy, or chaos test modifications.
- No production test backdoors and no `//nolint` used to bypass complexity
  gates.

## Compatibility & Constraints

- All production Go code satisfies `.golangci.yml` hard gates, including
  `funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`,
  `bodyclose`, `durationcheck`, and `nolintlint`.
- `nib/**` obeys `[NIB001]` and `[NIB002]`: zero `sofa/internal`, `golden`,
  `hcl/v2`, `go-cty`, or Git imports.
- The example directory uses only stdlib, `nib/**`, and Dapr runtime process
  binaries for its E2E harness; it never imports `sofa/internal/**`, `golden`,
  `hcl/v2`, `go-cty`, or Git packages.
- When Dapr binaries are unavailable, the E2E test skips with fetch instructions
  while pure executor unit tests still run inside the same test file.
