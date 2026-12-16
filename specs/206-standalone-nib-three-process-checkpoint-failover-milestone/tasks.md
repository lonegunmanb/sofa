# Tasks: Slice 206

## Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` for the standalone
  three-process checkpoint-failover milestone.

## Demo Executor

- [x] T002 Write failing unit tests for deterministic progress digests, fresh
  execution, exact checkpoint resume without recomputation, fully checkpointed
  resume, pause handling, and invalid checkpoint rejection.
- [x] T003 Implement `nib/examples/checkpoint_failover/executor.go` with the
  `nib.demo.v1` `BuiltinExecutor`, two-phase per-step checkpointing, verified
  resume, deterministic artifact output, pause/cancellation handling, and
  complexity-safe helpers.

## Worker Wiring

- [x] T004 Register `nib.demo.v1` in `cmd/nib/worker_cmd.go` via
  `checkpointfailover.NewDemoExecutor()` while preserving truthful
  `SupportedExecutors` reporting and quality gates.

## Example Client

- [x] T005 Implement `nib/examples/checkpoint_failover/cmd/client/main.go`
  with `submit` (immediate exit after `nib/client.SubmitTask`) and `query`
  (terminal receipt, presigned artifact verification, optional
  `AckTaskTerminal`, JSON output) subcommands.

## Three-Process E2E Acceptance

- [x] T006 Implement the real three-process harness in
  `nib/examples/checkpoint_failover/failover_e2e_test.go`: Dapr binary
  resolution/skip, real `nib`/client builds, standalone scheduler, external
  server/worker `daprd` processes, shared SQLite name resolution and blob
  directory, fast liveness env, and deterministic process cleanup.
- [x] T007 Implement and assert all nine hard steps: client immediate-exit
  submit, `Attempt=1` on `worker-1`, durable `CheckpointSeq=1`, real `SIGKILL`,
  `Attempt=2` failover with new `LeaseID`, exact resume with zero
  recomputation, unique `TerminalReceipt`, full resource release with
  `ClosedClaims` and empty `PendingReleases`, and real `nib server` restart
  followed by client query/artifact verification/`AckTaskTerminal`.

## Documentation and Dependency Baseline

- [x] T008 Write `nib/examples/checkpoint_failover/README.md` with topology,
  Dapr binary setup, one-command E2E reproduction, nine-step script, manual
  client commands, and quality gate instructions.
- [x] T009 Regenerate and review
  `tests/arch/testdata/nib_dependency_snapshot.json` for the new example
  packages with zero forbidden dependencies.

## Verification Gates

- [x] T010 Run `gofmt`, `gopls check`, focused unit tests, and the full
  `go test ./nib/examples/checkpoint_failover/... -v -count=1` (confirming the
  E2E executes and logs all nine steps, not skipped).
- [x] T011 Run `go run ./cmd/nibboundary ./nib/...`,
  `go run ./scripts/check-go-quality.go` (including `funlen <= 80`,
  `gocognit <= 30`, all linters, `go vet`, and `go test`), and dependency
  exclusion checks.
- [x] T012 Write the factual implementation summary to
  `specs/206-standalone-nib-three-process-checkpoint-failover-milestone/summary.md`
  and `/.sofa/artifacts/summary.md`.
