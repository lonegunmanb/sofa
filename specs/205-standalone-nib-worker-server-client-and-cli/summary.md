# Slice 205 Summary - Standalone `nib` Worker/Server/Client/CLI

## Delivered

- Added `nib/worker/executor` with the frozen `TaskExecutor`/`Runtime` SPI,
  `AssignedTask`, `Outcome`, checkpoint/artifact/event/decision capability
  interfaces, and `BuiltinExecutor` registration with typed-nil rejection,
  sorted truthful `SupportedExecutors()`, and executor dispatch.
- Extended the TaskActor contract with `BindLease`, `OnWorkerDead`, and
  `ConfirmRelease` requeue convergence (`RequeueAfterRelease`), regenerated
  `nib/actor/gen/task`, and updated the Task TLA model and proof ledger.
- Added lightweight `nib/worker` `TaskWorker`: real executor registration,
  heartbeat cadence from `RegisterProcessResp`, self-fence rotation preserving
  AppID/taints/capacity, authenticated Dapr control routes via
  `MuxWithAppToken`, atomic stale-process rejection, bounded process-fence-scoped
  assignment deduplication (active and completed), blob-first monotonic
  checkpoints with fail-closed `ErrNoBlobStore`, and terminal-only `CompleteTask`.
- Added `nib/server`: pure work-plane HTTP/WS routes for Tasks, Workers,
  Decisions, Blobs, WebSocket events, and `/healthz`; constant-time Bearer auth
  with explicit loopback dev mode; Origin checks; S3 or local HMAC-SHA256 blob
  presigning; bounded/topic-filtered WS fan-out; dispatcher with stable
  `ClaimKey`/`IssuedAt` across pending retries and claim-release/suspect
  compensation; and generated `TaskActor`/`ProcessRegistryActor` host wiring.
- Added strong typed `nib/client` HTTP/WebSocket SDK covering task submission
  defaults, control calls, workers/taints, decisions, blob presigning, and
  authenticated/topic-filtered event streaming with structured `*APIError`
  decoding.
- Added `cmd/nib` `server` and `worker` commands with Cobra flags/env, managed
  or external Dapr modes, persistent state directories, taints, capacity/GPU
  probing, local/S3 blob storage, and signal-aware shutdown. The worker starts
  with an empty `BuiltinExecutor` and fabricates no executors.

## QC Repair (Round 1)

- **QC-001 (`S205-START-DEDUP-AFTER-COMPLETE`)**: added
  `nib/worker/assignments.go` with a bounded (`4096` entries),
  process-fence-scoped completed-assignment ledger keyed by lease identity and
  `(task_id, generation, attempt)` fallback. `findDuplicateLocked` now checks
  active tasks and the completed ledger; `removeActive` records non-fenced
  completions under `TaskWorker.mu`; `selfFence` clears the ledger on
  `ProcessID` rotation; and `reserveTask` validates `ProcessID` under the same
  lock as dedupe and reservation. A retried `/start_task` after completion now
  returns `{accepted: true, duplicate: true}` without invoking the executor
  again.
- **QC-002 (`S205-NIL-EXECUTOR-INTERFACE`)**: `BuiltinExecutor.Register` now
  rejects typed-nil `TaskExecutor` interface values via a narrowly scoped
  nilability check before adding the executor or advertising it in
  `SupportedExecutors()`. The existing test fixture that registered
  `testExec(nil)` was replaced with a real no-op executor.
- Added regression tests covering post-completion lease dedupe, fallback attempt
  identity dedupe, execution of the next attempt, ledger bound/self-fence
  clearing, stale-process rejection after fence, and typed-nil executor
  rejection.

## Verification Evidence

- Red tests before repair:
  - `go test ./nib/worker/executor -run TestBuiltinExecutorRejectsTypedNilExecutor -count=1 -v` failed because `Register` accepted the typed-nil pointer.
  - `go test ./nib/worker -run 'TestWorkerDeduplicatesRetriedStartAfterCompletion|TestWorkerDeduplicatesCompletedAttemptAndRunsNextAttempt' -count=1 -v` failed with `Duplicate == false` and executor invocation count 2.
- `go test -race ./nib/worker ./nib/worker/executor -count=1 -v`: PASS.
- `go test ./nib/worker/... ./nib/server/... ./nib/client/... -count=1`: PASS.
- `gofmt -l nib/worker nib/worker/executor`: clean.
- `gopls check` on all modified Go files: exit 0.
- `go run ./cmd/hookspurity ./nib/...`: PASS.
- `go run ./cmd/nibboundary ./nib/...`: PASS (`[NIB001]` + `[NIB002]`).
- `go run ./cmd/sofa-spec-gen --spec contracts/actors/task_spec.go --check`:
  `Task` OK (13 actions, 11 control fields, 13 Domain methods).
- Formal-tag compilation: `go test -tags=formal -c` passed for
  `./internal/specgen`, `./verification/tla`, `./internal/actor/gen/registry`,
  and `./internal/actor/gen/merge`.
- `SOFA_TLC_RUNNER=java go test -tags=formal ./verification/tla/... -count=1`:
  PASS.
- `SOFA_TLC_RUNNER=java bash scripts/verify-tla.sh`: exit 0.
  `check-lock: 9 model(s) match`; `verify: 0 model(s) verified, 9 skipped`;
  the full formal specgen TLC suite passed (positive models and negative
  controls).
- `go run ./scripts/check-go-quality.go`: exit 0. It passed gofmt, `go vet ./...`,
  `nibboundary ./nib/...`, root and plugin `golangci-lint` (0 issues, including
  `funlen <= 80`, `gocognit <= 30`, and all configured hard gates), and full
  `go test ./... -count=1 -p 1` (including `tests/arch` and `tests/chaos`).
- `go build -o /tmp/nib-bin ./cmd/nib`: PASS. Plain repository-root
  `go build ./cmd/nib` cannot succeed because Go's default output name `nib`
  collides with the top-level `nib/` directory; use `-o <path>` or run from
  `cmd/nib`.
- `go list -deps ./cmd/nib`: no `sofa/internal`, no `sofa/tools`, no other
  `sofa/cmd` packages, and no `golden`, `hcl/v2`, `go-cty`, or Git packages.
  The only first-party match is `github.com/lonegunmanb/sofa/cmd/nib` itself.
- Updated `tests/arch/testdata/nib_dependency_snapshot.json` for the new
  `nib/client`, `nib/server`, `nib/worker`, and `nib/worker/executor` packages
  and the `nib/daprhost` import in generated TaskActor code; `tests/arch`
  passed in the full quality gate.

## Host/Container Verification Status

- TLA regeneration and verification used host OpenJDK 21 via
  `SOFA_TLC_RUNNER=java`; no containerized TLC run was required or performed.
  Formal-tag test binaries were compiled for the formal packages, and the formal
  TLA/specgen suite passed locally.
- No chaos tests were changed in this rework; `tests/chaos` passed in the full
  quality gate without external container daemons.

## Scope Discipline

- No `ProcessExecutor`, scheduler algorithm changes, UDS LLM proxy, or
  `nib/worker/daemon` changes.
- No production test backdoors and no `//nolint` used to bypass complexity
  gates.
- Generated actor and TLA artifacts were regenerated through their tooling,
  not hand edited.
