# Implementation Plan: Slice 206

## Constitution Check

- **Spec-first**: `spec.md`, `plan.md`, and `tasks.md` are written before
  production/example code.
- **Pure `nib` boundary**: `nib/examples/checkpoint_failover/**` and its
  `cmd/client` import only stdlib, `nib/**`, and Dapr SDK packages. No
  `sofa/internal`, `golden`, `hcl/v2`, `go-cty`, or Git imports.
- **No test backdoors**: the demo executor is registered explicitly through the
  production `BuiltinExecutor` registry in `cmd/nib/worker_cmd.go`; the E2E
  uses real Dapr binaries, real OS processes, real `SIGKILL`, and real server
  restart.
- **Quality gates**: every production function is kept below `funlen <= 80`
  and `gocognit <= 30`; no complexity `//nolint`.
- **Single-slice isolation**: no scheduler, actor generated code, TLA, or
  `sofa/internal` changes.

## Architecture

1. **Example executor (`nib/examples/checkpoint_failover/executor.go`)**
   - Define `DemoExecutorName = "nib.demo.v1"`, `Payload`, `CheckpointState`,
     and `ResultArtifact`.
   - Implement deterministic `ProgressDigest`/`nextProgressDigest` SHA-256
     chains independent of worker identity and wall-clock time.
   - `DemoExecutor.Execute` decodes and validates the payload, resumes from
     `AssignedTask.CheckpointSeq` by reading the checkpoint blob with
     `CheckpointDigest` verification, runs remaining steps with cancellation and
     pause awareness, writes one checkpoint per completed step (leaving
     `executor.Checkpoint.OutcomeDigest` empty so the worker derives the blob
     digest from `Data`), writes the deterministic JSON artifact, and returns a
     terminal `Outcome{Status: SUCCEEDED, OutcomeDigest: finalProgressDigest,
     ArtifactRefs: [resultRef]}`.
   - Split decoding, resume, step loop, checkpoint saving, and result writing
     into small helpers to keep every function within complexity gates.

2. **Worker registration (`cmd/nib/worker_cmd.go`)**
   - Add a small `buildWorkerExecutors` helper that creates a
     `BuiltinExecutor`, registers `checkpointfailover.NewDemoExecutor()` under
     `checkpointfailover.DemoExecutorName`, and returns any registration error.
   - Pass that registry to `worker.NewTaskWorker` so `nib worker` truthfully
     advertises `nib.demo.v1`.

3. **Example client (`nib/examples/checkpoint_failover/cmd/client/main.go`)**
   - `submit` subcommand: parse flags, build deterministic `model.TaskSpec`
     (`OwnerRef{Namespace:"nib", Kind:"demo", ID:ownerID}`, `TaskID =
     model.TaskID(owner, generation)`, `Executor = nib.demo.v1`, valid payload,
     small CPU/memory request), call `nib/client.SubmitTask`, emit JSON, exit.
   - `query` subcommand: call `nib/client.GetTask`, require a terminal receipt,
     presign and download every artifact ref with `GET` + expected digest,
     verify size and SHA-256, decode JSON content, optionally call
     `nib/client.AckTaskTerminal`, re-fetch, and emit JSON including
     `Terminal.AckedAt`.
   - Keep output JSON parseable and return non-zero on any verification failure.

4. **Three-process E2E harness (`nib/examples/checkpoint_failover/failover_e2e_test.go`)**
   - Include pure executor unit tests (no Dapr) in the same file:
     deterministic digests, fresh execution, checkpoint resume without
     recomputation, fully checkpointed resume, pause, and invalid checkpoint.
   - E2E harness:
     - Resolve `daprd` and `scheduler` from optional `NIB_DAPRD_BIN` /
       `NIB_SCHEDULER_BIN`, repo `release-dapr/<os>_<arch>/`, `~/.dapr/bin/`,
       and `PATH`; skip with fetch instructions if unavailable.
     - Build real `nib` and `checkpoint-client` binaries into `t.TempDir()`.
     - Launch a standalone Dapr `scheduler` (embedded etcd, loopback ports,
       healthz wait).
     - Set `DAPR_HOST_IP=127.0.0.1` and fast liveness env
       (`NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms`,
       `NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms`,
       `NIB_REGISTRY_PROBE_INTERVAL=400ms`,
       `NIB_REGISTRY_DEAD_THRESHOLD=2`, `NIB_OUTBOX_RETRY_BASE=200ms`).
     - Launch an external `daprd` for the server using `daprhost.EnsureMasterKey`,
       `WriteComponents`, and `WriteNameResolutionConfig` under
       `<root>/server/dapr`, with a reserved loopback port set, fixed app/API
       tokens, and `--app-port` pointing at the server's internal callback.
       Start `nib server` in external-Dapr mode (`--dapr-grpc-port`,
       `--dapr-api-token`, `--app-api-token`), share `<root>/blobs` and
       `<root>/nr.db`, and wait for public `/healthz` plus Dapr actor runtime
       readiness.
     - Launch one external `daprd` per worker (`--app-id
       nib-worker-worker-1/2`, `--app-port` = worker callback port), then launch
       `nib worker --id worker-1|worker-2` in external-Dapr mode with
       `--max-concurrency=1`, shared `--blob-dir`, and `--state-dir` per worker.
     - Poll `/api/v1/workers` until both are `HEALTHY` with
       `supported_executors == ["nib.demo.v1"]`.
     - Execute and log `STEP 1` through `STEP 9`:
       - Step 1: run the client binary subprocess `submit`; require immediate
         exit 0 and parse the task ID/generation.
       - Step 2: poll `GetTask` until `Attempt == 1`, `Status == RUNNING`, and
         capture `lease1ID`/`lease1Key`; assert `worker-1` has 1 active slot and
         `worker-2` has 0.
       - Step 3: poll until `CheckpointSeq == 1`, verify the checkpoint blob via
         presigned GET and decode `CheckpointState` (`completed_steps == 1`).
       - Step 4: `SIGKILL` the `worker-1` OS process and wait for exit.
       - Step 5: poll until `Attempt == 2`, `LeaseID != lease1ID`,
         `LeaseKey != lease1Key`, `Status == RUNNING`, and `worker-2` has an
         active slot; verify `worker-1` is DEAD or no longer healthy.
       - Step 6: poll until `SUCCEEDED`; decode the terminal artifact and assert
         `attempt == 2`, `resumed_from_checkpoint_seq == 1`,
         `executed_steps_this_attempt == totalSteps - 1`,
         `completed_steps == totalSteps`, and `progress_digest ==
         ProgressDigest(totalSteps)`.
       - Step 7: assert exactly one `TerminalReceipt`, status `SUCCEEDED`,
         digest == `ProgressDigest(totalSteps)`, exactly one artifact ref, and
         artifact digest/size match the downloaded bytes.
       - Step 8: poll until worker active slots and `PendingQueueDepth` are 0;
         read `ProcessRegistryActor/global` and `TaskActor/<taskID>` envelopes
         through the server sidecar's authenticated `GetActorState`; assert
         registry `Leases` empty, `PendingQueue` empty, `ClosedClaims` contains
         both `lease1Key` and `lease2Key`, and task `PendingReleases` empty.
       - Step 9: gracefully stop the old `nib server` process and old server
         `daprd`, wait for both to exit, start a fresh server `daprd` against the
         same `<root>/server/dapr` state dir and a fresh `nib server` process on
         a newly reserved public port, wait for `/healthz` and actor readiness,
         then run the client binary `query -verify-artifacts -ack`. Assert the
         full terminal receipt and verified artifact survive restart, `AckedAt`
         is set, and raw task state shows `ArtifactPin.Holder == ""`; re-check
         registry leases/claims remain zero.
     - Clean up every started process and temp state in `t.Cleanup`.

5. **Documentation and dependency snapshot**
   - Write `nib/examples/checkpoint_failover/README.md` with topology,
     binary fetch/install commands, one-command E2E reproduction, nine-step
     script, manual client examples, and quality gate command.
   - Regenerate `tests/arch/testdata/nib_dependency_snapshot.json` via
     `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` and
     review that only the new example packages were added.

## Complexity Tracking

No violations expected. Helpers keep `DemoExecutor.Execute`, resume/step logic,
and `cmd/nib` worker construction comfortably below `funlen <= 80` and
`gocognit <= 30`.
