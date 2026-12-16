# Standalone `nib` Three-Process Checkpoint Failover Milestone

This example is the Stage 13 core milestone: a completely standalone `nib`
work-plane demonstration with **zero `sofa server`, zero Git, zero HCL, and
zero LLM dependencies**.

A pure-compute built-in executor (`nib.demo.v1`) advances a deterministic
computation in steps and saves one durable checkpoint per step. An independent
Go example client submits the task and exits immediately. A real three-process
topology (`nib server` plus two separate `nib worker` processes) survives a
real `SIGKILL` of the worker holding the lease, resumes on the second worker
from the last durable checkpoint without recomputing completed steps, releases
every registry resource, and preserves the terminal receipt and artifact
across a real `nib server` restart.

## Components

| Path | Purpose |
| :--- | :--- |
| `executor.go` | `nib.demo.v1` `BuiltinExecutor`: deterministic progress digest, per-step two-phase checkpoint, verified resume from `CheckpointSeq > 0`, pause/cancel handling, and deterministic result artifact. |
| `cmd/client/main.go` | Standalone example Go client: `submit` calls `nib/client.SubmitTask` and exits immediately; `query` reads the terminal receipt, verifies every artifact through a presigned `GET`, and optionally sends `AckTaskTerminal`. |
| `failover_e2e_test.go` | Pure executor unit tests plus the real three-process, nine-step failover and server-restart acceptance test. |
| `cmd/nib/worker_cmd.go` | Registers `nib.demo.v1` in the production worker executor registry so every `nib worker` truthfully advertises it. |

The example directory imports only the standard library, `nib/**`, Dapr SDK
packages, and test dependencies. It never imports `sofa/internal/**`, `golden`,
`hcl/v2`, `go-cty`, or Git packages.

## Real Three-Process Topology

The E2E test launches every participant as a separate OS process backed by an
external Dapr v1.19 runtime:

1. Standalone Dapr `scheduler` with embedded etcd and actor placement enabled.
2. One `daprd` sidecar + `nib server` process (external-Dapr mode, persistent
   SQLite actor state under `<root>/server/dapr`, shared local blob directory,
   shared SQLite name-resolution database).
3. One `daprd` sidecar + `nib worker --id worker-1` process.
4. One `daprd` sidecar + `nib worker --id worker-2` process.

Both workers use `--max-concurrency=1` and advertise `nib.demo.v1` from the
real executor registry handshake. Fast bounded liveness overrides
(`NIB_REGISTRY_HEARTBEAT_INTERVAL=300ms`, `NIB_REGISTRY_SUSPECT_TIMEOUT=900ms`,
`NIB_REGISTRY_PROBE_INTERVAL=300ms`, `NIB_REGISTRY_DEAD_THRESHOLD=2`,
`NIB_OUTBOX_RETRY_BASE=150ms`) keep the failover test quick without changing
production defaults.

## Dapr Binaries

The E2E test resolves `daprd` and `scheduler` from the first available location:

1. `NIB_DAPRD_BIN` / `NIB_SCHEDULER_BIN` environment variables.
2. `release-dapr/<goos>_<goarch>/` in the repository.
3. `~/.dapr/bin/`.
4. `PATH`.

Fetch pinned Dapr v1.19.0 binaries into the repository (for example on
Linux/amd64):

```bash
go run ./scripts/fetch-dapr-bins.go -out release-dapr -targets linux/amd64
```

Or point at an existing installation:

```bash
export NIB_DAPRD_BIN=/path/to/daprd
export NIB_SCHEDULER_BIN=/path/to/scheduler
```

If the binaries are unavailable, the E2E test skips with these instructions
while the pure executor unit tests still run. Set `SOFA_REQUIRE_DAPR_E2E=1`
to fail instead of skipping.

## One-Command Acceptance Reproduction

```bash
go test ./nib/examples/checkpoint_failover/... -v -count=1
```

The test prints and asserts `STEP 1` through `STEP 9`:

1. The independent client process submits a `nib.demo.v1` task and exits
   immediately after acceptance.
2. `worker-1` acquires the lease and executes `Attempt = 1`.
3. `worker-1` persists `CheckpointSeq = 1`; the checkpoint blob is downloaded
   through a presigned URL and verified (`completed_steps == 1`).
4. The external driver force-terminates the `worker-1` OS process
   (`SIGKILL` / platform equivalent).
5. `nib` detects `worker-1` as `DEAD`; `worker-2` takes over the same task with
   `Attempt = 2` and a new `LeaseID`/`LeaseKey`.
6. `worker-2` resumes from checkpoint 1 without recomputing it: the result
   artifact records `resumed_from_checkpoint_seq == 1` and
   `executed_steps_this_attempt == total_steps - 1`.
7. The task reaches `SUCCEEDED` with exactly one adopted `TerminalReceipt`,
   deterministic `OutcomeDigest`, and one verified artifact reference.
8. Public worker projections and raw persisted actor state (read through the
   server sidecar's authenticated `GetActorState`) confirm leases, queue slots,
   active slots, and pending releases are empty, and `ClosedClaims` contains
   both attempt lease keys.
9. The `nib server` process and its external `daprd` are stopped and restarted
   against the same persistent directories. A newly launched client process
   reads the terminal receipt, verifies the artifact, sends
   `AckTaskTerminal`, observes `Terminal.AckedAt`, and the raw task state shows
   the artifact pin is cleared.

All processes are terminated during `t.Cleanup`, including on failure. When a
step fails, the test logs tails of every process log to aid diagnosis.

## Payload and Artifact Contract

`nib.demo.v1` accepts this JSON payload:

```json
{"total_steps": 6, "step_delay_ms": 2000}
```

Each completed step saves a checkpoint blob containing `completed_steps`,
`total_steps`, and a deterministic SHA-256 `progress_digest`. Resume loads the
blob at `CheckpointBlobKey` using the expected `CheckpointDigest` and rejects
tampered checkpoints. The terminal artifact is deterministic JSON containing
`task_id`, `generation`, `attempt`, `total_steps`, `completed_steps`,
`progress_digest`, `resumed_from_checkpoint_seq`, and
`executed_steps_this_attempt`.

## Manual Client Usage

Build the binaries (or use an existing `nib` binary and Dapr installation):

```bash
go build -o /tmp/nib ./cmd/nib
go build -o /tmp/checkpoint-client ./nib/examples/checkpoint_failover/cmd/client
```

Start `nib server` in external-Dapr mode (after starting an external `daprd`
with `daprhost` components and a standalone `scheduler`), then run:

```bash
# Submit the task; the client exits as soon as the task is accepted.
/tmp/checkpoint-client submit \
  -server http://127.0.0.1:8080 \
  -owner-id my-demo \
  -generation 1 \
  -total-steps 8 \
  -step-delay-ms 500

# Later: read the terminal receipt, verify artifacts via presigned GET, and ACK.
/tmp/checkpoint-client query \
  -server http://127.0.0.1:8080 \
  -task-id <task_id> \
  -generation 1 \
  -verify-artifacts=true \
  -ack
```

`submit` prints JSON `{accepted, task_id, generation, status}` and exits.
`query` prints JSON `{found, task_id, generation, status, attempt,
checkpoint_seq, terminal, acked_at, artifacts}` and returns non-zero on any
missing receipt, download failure, size mismatch, or SHA-256 mismatch.

To run the three-process topology manually, start the standalone scheduler
and one external `daprd` per participant (each with its own persistent state
directory under `<root>/<name>/dapr` prepared by `daprhost.EnsureMasterKey`,
`daprhost.WriteComponents`, and `daprhost.WriteNameResolutionConfig`), then
launch:

```bash
# Server (external Dapr mode; --dev allows loopback tokenless API calls)
/tmp/nib server --dev \
  --listen=127.0.0.1:<server-public-port> \
  --internal-listen=127.0.0.1:<server-app-port> \
  --state-dir=<root>/server --app-id=nib-server \
  --app-api-token=<app-token> --dapr-api-token=<dapr-token> \
  --dapr-grpc-port=<server-dapr-grpc-port> \
  --external-scheduler=<scheduler-addr> \
  --name-resolution-db=<root>/nr.db \
  --blob-dir=<root>/blobs \
  --dispatcher-interval=100ms

# Each worker
/tmp/nib worker --id=worker-1 --app-id=nib-worker-worker-1 \
  --listen=127.0.0.1:<worker-1-app-port> \
  --state-dir=<root>/worker-1 \
  --app-api-token=<app-token-1> --dapr-api-token=<dapr-token-1> \
  --dapr-grpc-port=<worker-1-dapr-grpc-port> \
  --external-scheduler=<scheduler-addr> \
  --name-resolution-db=<root>/nr.db \
  --blob-dir=<root>/blobs \
  --max-concurrency=1 --cpu-reserve=0
```

The automated test is the canonical reference for exact `daprd` arguments,
port allocation, readiness checks, and cleanup.

## Quality Gates

```bash
gofmt -l nib/examples/checkpoint_failover cmd/nib/worker_cmd.go
gopls check nib/examples/checkpoint_failover/executor.go \
  nib/examples/checkpoint_failover/cmd/client/main.go \
  nib/examples/checkpoint_failover/failover_e2e_test.go \
  cmd/nib/worker_cmd.go
go test ./nib/examples/checkpoint_failover/... -v -count=1
go run ./cmd/nibboundary ./nib/...
go run ./scripts/check-go-quality.go
```

`check-go-quality.go` runs the repository `gofmt` check, `go vet ./...`,
`nibboundary ./nib/...` (`[NIB001]`/`[NIB002]`), `golangci-lint` with the
`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`,
`durationcheck`, and `nolintlint` gates, and `go test ./... -count=1 -p 1`.
